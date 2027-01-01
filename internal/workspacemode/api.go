package workspacemode

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

// HTTP route constants matching Java's WorkspaceApi.
const (
	AgentWorktreesPath   = "/agent-worktrees"
	FilesPath            = "/files"
	ContentPath          = "/files/content"
	DetectionPath        = "/detection"
	ComponentMapPath     = "/component-map"
	YieldPath            = "/yield"
	YieldIdlePath        = "/yield-idle"
	InterruptPath        = "/interrupt"
	TurnPath             = "/turn"
	EntityPath           = "/entity"
	BlockedPath          = "/blocked"
	SessionNamePath      = "/session-name"
	ClearGoalPath        = "/clear-goal"
	CleanupCheckPath     = "/cleanup-check"
	SessionFilesPath     = "/session-files"
	ImagesPath           = "/images"
	ProjectsPath         = "/projects"
	CommandsPath         = "/commands"
	AgentsAvailablePath  = "/agents/available"
	AgentsSignInPath     = "/agents/sign-in"
	AgentSessionsPath    = "/agent-sessions"
	AgentPluginsPath     = "/agent-plugins"
	PromptRefinementsPth = "/prompt-refinements"
	MemoryFilesPath      = "/memory-files"

	reportedByName = "qits-workspace-daemon"
)

type agentFilesBundle struct {
	root         string // a standing agent's can be another after a start
	browser      *files.Browser
	detection    *detection.DetectionService
	componentMap *detection.ComponentMapService
}

// WorkspaceAPI serves all REST and WebSocket routes of the workspace-mode daemon
// with byte-for-byte parity to Java's WorkspaceApi and docs/openapi.yml.
type WorkspaceAPI struct {
	logger *slog.Logger

	mu                 sync.RWMutex
	worktrees          *AgentWorktrees
	declaredFrameworks func() []detection.DeclaredFramework
	agentFiles         map[string]*agentFilesBundle

	commands         *commands.CommandService
	registry         *commands.CommandRegistry
	workspaceContext *DaemonWorkspaceContext
	sockets          *commands.CommandSockets

	agents              *AgentRuntime
	agentLaunch         *codingagents.AgentLaunchService
	agentSessions       *codingagents.AgentSessionQueryService
	agentPlugins        *codingagents.AgentPluginService
	promptRefinement    *codingagents.PromptRefinementService
	agentDefaults       codingagents.AgentDefaults
	imageVersion        string
	harnessCapabilities func() []codingagents.HarnessCapabilities

	memory *MemoryFiles

	operations httpapi.Operations
}

// NewWorkspaceAPI creates an unwired WorkspaceAPI handler.
// Unwired surfaces answer 503 (retryable), matching Java's WorkspaceApi.
func NewWorkspaceAPI(logger *slog.Logger) *WorkspaceAPI {
	if logger == nil {
		logger = slog.Default()
	}
	a := &WorkspaceAPI{
		logger:              logger,
		declaredFrameworks:  func() []detection.DeclaredFramework { return nil },
		agentFiles:          make(map[string]*agentFilesBundle),
		harnessCapabilities: func() []codingagents.HarnessCapabilities { return []codingagents.HarnessCapabilities{} },
		memory:              NewMemoryFiles("", logger),
		operations:          httpapi.Operations{},
	}
	apigen.RegisterCommands(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterCodingAgents(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterAgentWorktrees(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterFiles(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterMemoryFiles(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	return a
}

// WireWorktrees wires the base clone and agent worktrees for file/detection routes.
func (a *WorkspaceAPI) WireWorktrees(worktrees *AgentWorktrees, declared func() []detection.DeclaredFramework) {
	a.mu.Lock()
	a.worktrees = worktrees
	if declared != nil {
		a.declaredFrameworks = declared
	} else {
		a.declaredFrameworks = func() []detection.DeclaredFramework { return nil }
	}
	a.mu.Unlock()
}

// WireCommands wires the commands REST surface and WebSocket sockets.
func (a *WorkspaceAPI) WireCommands(
	cmdService *commands.CommandService,
	registry *commands.CommandRegistry,
	ctx *DaemonWorkspaceContext,
) {
	a.mu.Lock()
	a.commands = cmdService
	a.registry = registry
	a.workspaceContext = ctx
	if registry != nil {
		a.sockets = commands.NewCommandSockets(registry, func(commandID string) bool {
			if cmdService == nil {
				return true
			}
			cmd, err := cmdService.Get(commandID)
			if err != nil {
				return true
			}
			return !cmd.IsRunning()
		})
	} else {
		a.sockets = nil
	}
	a.mu.Unlock()
}

// WireAgents wires the agent runtime and coding-agent REST surface.
func (a *WorkspaceAPI) WireAgents(
	agents *AgentRuntime,
	agentLaunch *codingagents.AgentLaunchService,
	agentSessions *codingagents.AgentSessionQueryService,
	agentPlugins *codingagents.AgentPluginService,
	promptRefinement *codingagents.PromptRefinementService,
	agentDefaults codingagents.AgentDefaults,
	imageVersion string,
	harnessCapabilities func() []codingagents.HarnessCapabilities,
) {
	a.mu.Lock()
	a.agents = agents
	a.agentLaunch = agentLaunch
	a.agentSessions = agentSessions
	a.agentPlugins = agentPlugins
	a.promptRefinement = promptRefinement
	a.agentDefaults = agentDefaults
	a.imageVersion = imageVersion
	if harnessCapabilities != nil {
		a.harnessCapabilities = harnessCapabilities
	} else {
		a.harnessCapabilities = func() []codingagents.HarnessCapabilities { return []codingagents.HarnessCapabilities{} }
	}
	a.mu.Unlock()
}

// WireMemoryFiles wires the doors to the memory files. They need no agent and no checkout.
func (a *WorkspaceAPI) WireMemoryFiles(memory *MemoryFiles) {
	a.mu.Lock()
	a.memory = memory
	a.mu.Unlock()
}

// CommandsChanged notifies attached WebSocket clients when commands finish.
func (a *WorkspaceAPI) CommandsChanged() {
	a.mu.RLock()
	sockets := a.sockets
	a.mu.RUnlock()
	if sockets != nil {
		sockets.CommandsChanged()
	}
}

// Sockets returns the CommandSockets handler (nil until WireCommands is called).
func (a *WorkspaceAPI) Sockets() *commands.CommandSockets {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.sockets
}

// ServeHTTP dispatches all REST and WebSocket routes.
func (a *WorkspaceAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	if commands.IsCommandSocket(path) {
		a.mu.RLock()
		sockets := a.sockets
		a.mu.RUnlock()
		if sockets == nil {
			httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
			return
		}
		sockets.ServeHTTP(w, r)
		return
	}

	if strings.HasPrefix(path, AudioBridgePathPrefix) {
		a.handleAudioSocket(w, r, path)
		return
	}

	if path == CommandsPath || strings.HasPrefix(path, CommandsPath+"/") {
		a.handleCommand(w, r, path)
		return
	}
	if path == AgentWorktreesPath || strings.HasPrefix(path, AgentWorktreesPath+"/") {
		a.handleWorktree(w, r, path)
		return
	}
	if isAgentPath(path) {
		a.handleAgent(w, r, path)
		return
	}
	if ops, known := memoryOperations[path]; known {
		op, allowed := ops[r.Method]
		if !allowed {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		a.operations.Serve(w, r, op)
		return
	}
	httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
}

// --- /audio/agent-worktrees/{agentId} ---

func (a *WorkspaceAPI) handleAudioSocket(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	agents := a.agents
	a.mu.RUnlock()
	if agents == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Agents are not available yet")
		return
	}
	agentID := strings.TrimPrefix(path, AudioBridgePathPrefix)
	if agentID == "" || strings.Contains(agentID, "/") || !agents.HasAgent(agentID) {
		httpapi.WriteErrorCode(w, http.StatusNotFound, CodeNoSuchAgent, "No such agent")
		return
	}
	agents.Audio().ServeWebSocket(w, r, agentID)
}

// --- /commands ---

func (a *WorkspaceAPI) handleCommand(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	wired := a.commands != nil
	a.mu.RUnlock()
	if !wired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	rest := strings.TrimPrefix(path, CommandsPath)
	commandID, verb, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	op, method := apigen.OpGetCommand, http.MethodGet
	switch {
	case rest == "" || rest == "/":
		op = apigen.OpListCommands
	case verb == "":
	case verb == "log":
		op = apigen.OpGetCommandLog
	case verb == "terminate":
		op, method = apigen.OpTerminateCommand, http.MethodPost
	case r.Method != http.MethodGet && r.Method != http.MethodPost:
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
		return
	}
	if r.Method != method {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	a.operations.Serve(w, r, op, "commandId", commandID)
}

// --- /agent-worktrees ---

func (a *WorkspaceAPI) handleWorktree(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	worktrees := a.worktrees
	agents := a.agents
	a.mu.RUnlock()
	if worktrees == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Agents are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodDelete && r.Method != http.MethodPut {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	rest := strings.TrimPrefix(path, AgentWorktreesPath)
	isFiles := strings.HasSuffix(rest, FilesPath) ||
		strings.HasSuffix(rest, ContentPath) ||
		strings.HasSuffix(rest, DetectionPath) ||
		strings.HasSuffix(rest, ComponentMapPath)
	if agents == nil && !isFiles {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Agents are not available yet")
		return
	}

	agentID, verb := "", "list"
	if rest != "" && rest != "/" {
		var below bool
		if agentID, verb, below = strings.Cut(strings.TrimPrefix(rest, "/"), "/"); below {
			verb = "/" + verb
		}
		if !ValidAgentID(agentID) {
			httpapi.WriteErrorCode(w, http.StatusNotFound, CodeNoSuchAgent, "No such agent")
			return
		}
	}
	if afterImages, ok := strings.CutPrefix(verb, ImagesPath+"/"); ok {
		a.handleAgentImagePath(w, r, agentID, afterImages)
		return
	}
	ops, known := worktreeOperations[verb]
	if !known {
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
		return
	}
	op, allowed := ops[r.Method]
	if !allowed {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	a.operations.Serve(w, r, op, "agentId", agentID)
}

func (a *WorkspaceAPI) handleAgentImagePath(w http.ResponseWriter, r *http.Request, agentID, afterImages string) {
	if afterImages == "" {
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
		return
	}
	parts := strings.Split(afterImages, "/")
	imageID := parts[0]
	if imageID == "" {
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
		return
	}
	switch len(parts) {
	case 1:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		a.operations.Serve(w, r, apigen.OpGetAgentImage, "agentId", agentID, "imageId", imageID)
	case 2:
		switch parts[1] {
		case "html":
			switch r.Method {
			case http.MethodGet:
				a.operations.Serve(w, r, apigen.OpGetAgentImageHtml, "agentId", agentID, "imageId", imageID)
			case http.MethodPut:
				a.operations.Serve(w, r, apigen.OpPutAgentImageHtml, "agentId", agentID, "imageId", imageID)
			default:
				httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			}
		case "pitches":
			if r.Method != http.MethodPost {
				httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
				return
			}
			a.operations.Serve(w, r, apigen.OpCreateAgentImagePitch, "agentId", agentID, "imageId", imageID)
		default:
			httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
		}
	case 4:
		if parts[1] != "pitches" || parts[2] == "" {
			httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
			return
		}
		version := parts[2]
		switch parts[3] {
		case "image":
			if r.Method != http.MethodGet {
				httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
				return
			}
			a.operations.Serve(w, r, apigen.OpGetAgentImagePitchImage, "agentId", agentID, "imageId", imageID, "version", version)
		case "html":
			if r.Method != http.MethodGet {
				httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
				return
			}
			a.operations.Serve(w, r, apigen.OpGetAgentImagePitchHtml, "agentId", agentID, "imageId", imageID, "version", version)
		default:
			httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
		}
	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
	}
}

// worktreeOperations are the operations below /agent-worktrees, by what comes
// after the agent's id and by method; "list" is /agent-worktrees itself.
var worktreeOperations = map[string]map[string]apicall.Operation{
	"list":           {http.MethodGet: apigen.OpListAgentWorktrees, http.MethodPost: apigen.OpStartAgentWorktree},
	"":               {http.MethodGet: apigen.OpGetAgentWorktree, http.MethodDelete: apigen.OpRemoveAgentWorktree},
	YieldPath:        {http.MethodPost: apigen.OpYieldAgent},
	YieldIdlePath:    {http.MethodPost: apigen.OpYieldIdleAgent},
	InterruptPath:    {http.MethodPost: apigen.OpInterruptAgent},
	TurnPath:         {http.MethodPost: apigen.OpDeliverAgentTurn},
	EntityPath:       {http.MethodPost: apigen.OpSetAgentEntity},
	BlockedPath:      {http.MethodPost: apigen.OpSetAgentBlocked},
	SessionNamePath:  {http.MethodPost: apigen.OpSetAgentSessionName},
	ClearGoalPath:    {http.MethodPost: apigen.OpClearAgentGoal},
	CleanupCheckPath: {http.MethodGet: apigen.OpAgentCleanupCheck},
	SessionFilesPath: {http.MethodPost: apigen.OpRestoreAgentSessionFile},
	ImagesPath:       {http.MethodGet: apigen.OpListAgentImages, http.MethodPost: apigen.OpUploadAgentImage},
	ProjectsPath:     {http.MethodPut: apigen.OpSetAgentProjects},
	FilesPath:        {http.MethodGet: apigen.OpListFiles},
	ContentPath:      {http.MethodGet: apigen.OpReadFile},
	DetectionPath:    {http.MethodGet: apigen.OpDetect},
	ComponentMapPath: {http.MethodGet: apigen.OpComponentMap},
}

// memoryOperations are the operations of /memory-files, by path and by method.
var memoryOperations = map[string]map[string]apicall.Operation{
	MemoryFilesPath: {http.MethodGet: apigen.OpListMemoryFiles},
	MemoryFilesPath + "/content": {http.MethodGet: apigen.OpReadMemoryFile, http.MethodPut: apigen.OpWriteMemoryFile,
		http.MethodDelete: apigen.OpDeleteMemoryFile},
}

// --- /agents*, /agent-sessions, /agent-plugins*, /prompt-refinements ---

func isAgentPath(path string) bool {
	return path == AgentsAvailablePath ||
		path == AgentsSignInPath ||
		path == AgentSessionsPath ||
		path == AgentPluginsPath ||
		strings.HasPrefix(path, AgentPluginsPath+"/") ||
		path == PromptRefinementsPth
}

func (a *WorkspaceAPI) handleAgent(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	wired := a.agentLaunch != nil
	a.mu.RUnlock()
	if !wired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Coding agents are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if rest, below := strings.CutPrefix(path, AgentPluginsPath+"/"); below {
		pluginID, install := strings.CutSuffix(rest, "/install")
		if !install || r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
			return
		}
		a.operations.Serve(w, r, apigen.OpInstallPlugin, "pluginId", pluginID)
		return
	}
	op, method := apigen.OpAvailableAgents, http.MethodGet
	switch path {
	case AgentsSignInPath:
		op, method = apigen.OpOpenSignInTerminal, http.MethodPost
	case AgentSessionsPath:
		op = apigen.OpAgentSessions
	case AgentPluginsPath:
		op = apigen.OpListPlugins
	case PromptRefinementsPth:
		op, method = apigen.OpRefinePrompt, http.MethodPost
	}
	if r.Method != method {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	a.operations.Serve(w, r, op)
}

// --- Error mapping ---

// --- JSON DTOs matching golden masters ---

// The shapes of the API, as docs/openapi.yml has them.
type (
	agentWorktreeStartedJSON = apigen.AgentWorktreeStarted
	agentBranchJSON          = apigen.AgentBranch
	agentWorktreeJSON        = apigen.AgentWorktree
	cleanupCheckJSON         = apigen.CleanupCheck
	interruptErrorJSON       = apigen.InterruptRefused
)

func toAgentWorktreeJSON(v AgentView) agentWorktreeJSON {
	branches := []agentBranchJSON{}
	dirty := false
	unpushed := false
	for _, st := range v.Repositories {
		if st.Dirty {
			dirty = true
		}
		if st.UnpushedCommits > 0 {
			unpushed = true
		}
		if st.Branch != nil {
			branches = append(branches, agentBranchJSON{
				Repository:  st.Repository,
				Path:        st.Path,
				Branch:      *st.Branch,
				Head:        st.Head,
				Pushed:      st.Pushed,
				ProjectSlug: st.ProjectSlug,
			})
		}
	}
	out := agentWorktreeJSON{
		AgentID:         v.AgentID,
		WorkQualifiedID: v.WorkQualifiedID,
		WrapperBranch:   v.WrapperBranch,
		Path:            v.Path,
		HarnessRunning:  v.HarnessRunning,
		CommandID:       v.CommandID,
		SessionID:       v.SessionID,
		Branches:        branches,
		Dirty:           dirty,
		Unpushed:        unpushed,
	}
	if v.Adhoc {
		out.Adhoc = &v.Adhoc
	}
	return out
}

func toCleanupCheckJSON(c CleanupCheck) cleanupCheckJSON {
	dirty := c.Dirty
	if dirty == nil {
		dirty = []string{}
	}
	unpushed := c.Unpushed
	if unpushed == nil {
		unpushed = []Leftover{}
	}
	inRelease := c.InRelease
	if inRelease == nil {
		inRelease = []Leftover{}
	}
	var whole *bool
	if c.Whole {
		whole = &c.Whole
	}
	return cleanupCheckJSON{
		Whole:     whole,
		Clean:     c.Clean(),
		Delivered: c.Delivered(),
		Dirty:     dirty,
		Unpushed:  unpushed,
		InRelease: inRelease,
		Busy:      c.Busy,
	}
}

// --- Request parsing helpers ---

func parseStartRequest(obj map[string]json.RawMessage) (AgentStartRequest, error) {
	agentID, _ := objString(obj, "agentId")
	if isJavaBlank(agentID) {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("agentId is required")
	}
	standing, ok := objOptionalBool(obj, "standing")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("standing must be a boolean")
	}
	adhoc, ok := objOptionalBool(obj, "adhoc")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("adhoc must be a boolean")
	}
	wrapperBranch, _ := objString(obj, "wrapperBranch")
	if !standing && isJavaBlank(wrapperBranch) {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("wrapperBranch is required")
	}
	env := map[string]string{}
	if rawEnv, has := obj["env"]; has && !isRawNull(rawEnv) {
		var envObj map[string]json.RawMessage
		if err := json.Unmarshal(rawEnv, &envObj); err != nil || envObj == nil {
			return AgentStartRequest{}, commands.NewInvalidCommandRequestError("env must be an object of strings")
		}
		for k, v := range envObj {
			var s string
			if err := json.Unmarshal(v, &s); err != nil || isRawNull(v) {
				return AgentStartRequest{}, commands.NewInvalidCommandRequestError("env must be an object of strings")
			}
			env[k] = s
		}
	}
	var harness apigen.AgentType
	if raw, has := objString(obj, "harness"); has && !isJavaBlank(raw) {
		parsed, valid := codingagents.ParseAgentType(raw)
		if !valid {
			return AgentStartRequest{}, commands.NewInvalidCommandRequestError("Invalid harness: " + raw)
		}
		harness = parsed
	}
	var surface apigen.AgentSurface
	if raw, has := objString(obj, "surface"); has && !isJavaBlank(raw) {
		parsed, err := codingagents.AgentSurfaceOf(raw)
		if err != nil {
			return AgentStartRequest{}, err
		}
		surface = parsed
	}
	var mode apigen.AgentLaunchMode
	if raw, has := objString(obj, "mode"); has && !isJavaBlank(raw) {
		switch strings.ToUpper(strings.TrimSpace(raw)) {
		case apigen.AgentLaunchModeChat.String():
			mode = apigen.AgentLaunchModeChat
		case apigen.AgentLaunchModeInteractive.String():
			mode = apigen.AgentLaunchModeInteractive
		default:
			return AgentStartRequest{}, commands.NewInvalidCommandRequestError("Invalid mode: " + raw)
		}
	}
	entity, err := parseStartEntityFacts(obj)
	if err != nil {
		return AgentStartRequest{}, err
	}
	restorable, ok := objOptionalBool(obj, "restorable")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("restorable must be a boolean")
	}
	newSession, ok := objOptionalBool(obj, "newSession")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("newSession must be a boolean")
	}
	agyTermsAccepted, ok := objOptionalBool(obj, "agyTermsAccepted")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("agyTermsAccepted must be a boolean")
	}
	projects, ok := objStrings(obj, "projects")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("projects must be a list of strings")
	}
	project, ok := objNullableString(obj, "project")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("project must be a string")
	}
	workID, _ := objString(obj, "workId")
	entityID, _ := objString(obj, "entityId")
	sessionID, _ := objString(obj, "sessionId")
	instruction, _ := objString(obj, "instruction")
	sessionName, ok := objNullableString(obj, "sessionName")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("sessionName must be a string")
	}
	instructionID, ok := objNullableString(obj, "instructionId")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("instructionId must be a string")
	}
	model, ok := objNullableString(obj, "model")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("model must be a string")
	}
	effort, ok := objNullableString(obj, "effort")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("effort must be a string")
	}

	return AgentStartRequest{
		AgentID:       agentID,
		WorkID:        workID,
		EntityID:      entityID,
		WrapperBranch: wrapperBranch,
		Harness:       harness,
		Model:         strings.TrimSpace(V(model)),
		Effort:        strings.TrimSpace(V(effort)),
		SessionID:     sessionID,
		NewSession:    newSession,
		Env:           env,
		Instruction:   instruction,
		Surface:       surface,
		Mode:          mode,
		Entity:        entity,
		Restorable:    restorable,
		Standing:      standing,
		Adhoc:         adhoc,
		InstructionID: V(instructionID),
		SessionName:   V(sessionName),
		Projects:      projects,
		Project:       V(project),

		AgyTermsAccepted: agyTermsAccepted,
	}, nil
}

func parseStartEntityFacts(obj map[string]json.RawMessage) (*codingagents.EntityFacts, error) {
	title, okT := objNullableString(obj, "entityTitle")
	status, okS := objNullableString(obj, "entityStatus")
	blocked, okB := objOptionalBool(obj, "entityBlocked")
	blockSource, okBS := objNullableString(obj, "blockSource")
	if !okT || !okS || !okB || !okBS {
		return nil, commands.NewInvalidCommandRequestError(
			"entityTitle, entityStatus and blockSource must be strings, entityBlocked a boolean")
	}
	if title == nil && status == nil && !hasNonNull(obj, "entityBlocked") && blockSource == nil {
		return nil, nil
	}
	return &codingagents.EntityFacts{
		Title:       V(title),
		Status:      V(status),
		Blocked:     blocked,
		BlockSource: V(blockSource),
	}, nil
}

func isRawNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

func hasNonNull(obj map[string]json.RawMessage, key string) bool {
	raw, ok := obj[key]
	return ok && !isRawNull(raw)
}

func objString(obj map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func objRequiredString(obj map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func objNullableString(obj map[string]json.RawMessage, key string) (*string, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return nil, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, false
	}
	return &s, true
}

// objStrings reads an optional list of strings. ok is false for anything else.
func objStrings(obj map[string]json.RawMessage, key string) (list []string, ok bool) {
	if !hasNonNull(obj, key) {
		return nil, true
	}
	var given []*string
	if err := json.Unmarshal(obj[key], &given); err != nil || slices.Contains(given, nil) {
		return nil, false
	}
	list = make([]string, len(given))
	for i, text := range given {
		list[i] = *text
	}
	return list, true
}

func objRequiredBool(obj map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

func objOptionalBool(obj map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return false, true
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

func objRequiredInt64(obj map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f), true
	}
	return 0, false
}
