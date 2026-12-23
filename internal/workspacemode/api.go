package workspacemode

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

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
	InterruptPath        = "/interrupt"
	TurnPath             = "/turn"
	EntityPath           = "/entity"
	BlockedPath          = "/blocked"
	SessionNamePath      = "/session-name"
	CleanupCheckPath     = "/cleanup-check"
	SessionFilesPath     = "/session-files"
	ImagesPath           = "/images"
	CommandsPath         = "/commands"
	AgentsAvailablePath  = "/agents/available"
	AgentsSignInPath     = "/agents/sign-in"
	AgentSessionsPath    = "/agent-sessions"
	AgentPluginsPath     = "/agent-plugins"
	PromptRefinementsPth = "/prompt-refinements"

	reportedByName = "qits-workspace-daemon"
)

type agentFilesBundle struct {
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
}

// NewWorkspaceAPI creates an unwired WorkspaceAPI handler.
// Unwired surfaces answer 503 (retryable), matching Java's WorkspaceApi.
func NewWorkspaceAPI(logger *slog.Logger) *WorkspaceAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &WorkspaceAPI{
		logger:              logger,
		declaredFrameworks:  func() []detection.DeclaredFramework { return nil },
		agentFiles:          make(map[string]*agentFilesBundle),
		harnessCapabilities: func() []codingagents.HarnessCapabilities { return []codingagents.HarnessCapabilities{} },
	}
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
	httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
}

// --- /commands ---

func (a *WorkspaceAPI) handleCommand(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	cmdSvc := a.commands
	wsCtx := a.workspaceContext
	a.mu.RUnlock()
	if cmdSvc == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	workspaceID := ""
	if wsCtx != nil {
		workspaceID = wsCtx.WorkspaceID()
	}

	rest := strings.TrimPrefix(path, CommandsPath)
	if rest == "" || rest == "/" {
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		var status commands.CommandStatus
		if raw := r.URL.Query().Get("status"); !isJavaBlank(raw) {
			parsed, err := commands.ParseCommandStatus(raw)
			if err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			status = parsed
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, commands.ToListCommandsResponse(cmdSvc.List(status), workspaceID))
		return
	}

	segments := strings.SplitN(strings.TrimPrefix(rest, "/"), "/", 2)
	commandID := segments[0]
	verb := ""
	if len(segments) > 1 {
		verb = segments[1]
	}

	switch verb {
	case "":
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		cmd, err := cmdSvc.Get(commandID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, cmd.ToJSON(workspaceID))
	case "log":
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		var sev commands.LogSeverity
		if raw := r.URL.Query().Get("severity"); !isJavaBlank(raw) {
			parsed, err := commands.ParseLogSeverity(raw)
			if err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			sev = parsed
		}
		var ch commands.LogChannel
		if raw := r.URL.Query().Get("channel"); !isJavaBlank(raw) {
			parsed, err := commands.ParseLogChannel(raw)
			if err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			ch = parsed
		}
		lines, err := cmdSvc.Log(commandID, sev, ch)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, commands.ToCommandLogResponse(lines))
	case "terminate":
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		cmd, err := cmdSvc.Terminate(commandID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, cmd.ToJSON(workspaceID))
	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
	}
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
	if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodDelete {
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

	if rest == "" || rest == "/" {
		switch r.Method {
		case http.MethodGet:
			views := agents.List()
			out := make([]agentWorktreeJSON, len(views))
			for i, v := range views {
				out[i] = toAgentWorktreeJSON(v)
			}
			_ = httpapi.WriteJSON(w, http.StatusOK, out)
		case http.MethodPost:
			body, err := readBodyString(r)
			if err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
				return
			}
			req, err := parseStartRequest(body)
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			started, err := agents.Start(req)
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			_ = httpapi.WriteJSON(w, http.StatusOK, agentWorktreeStartedJSON{
				AgentID:   started.AgentID,
				Path:      started.Path,
				CommandID: started.CommandID,
				Launched:  started.Launched,
				Resumed:   started.Resumed,
				SessionID: started.SessionID,

				InstructionState: started.InstructionState,
			})
		default:
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}

	segments := strings.SplitN(strings.TrimPrefix(rest, "/"), "/", 2)
	agentID := segments[0]
	verb := ""
	if len(segments) > 1 {
		verb = "/" + segments[1]
	}
	if !ValidAgentID(agentID) {
		httpapi.WriteErrorCode(w, http.StatusNotFound, CodeNoSuchAgent, "No such agent")
		return
	}

	switch verb {
	case "":
		switch r.Method {
		case http.MethodGet:
			v, err := agents.View(agentID)
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			_ = httpapi.WriteJSON(w, http.StatusOK, toAgentWorktreeJSON(v))
		case http.MethodDelete:
			force := strings.EqualFold(r.URL.Query().Get("force"), "true")
			refused, err := agents.Remove(agentID, force)
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			if refused != nil {
				_ = httpapi.WriteJSON(w, http.StatusConflict, toCleanupCheckJSON(*refused))
				return
			}
			a.mu.Lock()
			delete(a.agentFiles, agentID)
			a.mu.Unlock()
			_ = httpapi.WriteJSON(w, http.StatusOK, struct {
				AgentID string `json:"agentId"`
				Removed bool   `json:"removed"`
			}{AgentID: agentID, Removed: true})
		default:
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
	case YieldPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		yielded, err := agents.Yield(agentID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, struct {
			AgentID string `json:"agentId"`
			Yielded bool   `json:"yielded"`
		}{AgentID: agentID, Yielded: yielded})
	case InterruptPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		outcome, err := agents.Interrupt(agentID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		switch outcome {
		case InterruptOutcomeInterrupted:
			_ = httpapi.WriteJSON(w, http.StatusOK, struct {
				AgentID     string `json:"agentId"`
				Interrupted bool   `json:"interrupted"`
			}{AgentID: agentID, Interrupted: true})
		case InterruptOutcomeNoHarness:
			_ = httpapi.WriteJSON(w, http.StatusConflict, interruptErrorJSON{Error: "The agent has no running harness."})
		case InterruptOutcomeNotTerminal:
			_ = httpapi.WriteJSON(w, http.StatusConflict, interruptErrorJSON{Error: "This harness cannot be interrupted."})
		case InterruptOutcomeNotStarted:
			_ = httpapi.WriteJSON(w, http.StatusConflict, interruptErrorJSON{Error: "The harness has not started yet."})
		}
	case TurnPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		obj, err := parseJSONObject(body)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		text, _ := objString(obj, "text")
		if isJavaBlank(text) {
			httpapi.WriteError(w, http.StatusBadRequest, "text is required")
			return
		}
		messageID, ok := objNullableString(obj, "messageId")
		if !ok {
			httpapi.WriteError(w, http.StatusBadRequest, "messageId must be a string")
			return
		}
		var res AgentTurnResult
		if id := V(messageID); isJavaBlank(id) {
			res, err = agents.Turn(agentID, text)
		} else {
			res, err = agents.Say(agentID, id, text)
		}
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, struct {
			Delivered bool   `json:"delivered"`
			Restarted bool   `json:"restarted"`
			CommandID string `json:"commandId,omitempty"`
			Kind      string `json:"kind,omitempty"`
			Held      bool   `json:"held,omitempty"`
			State     string `json:"state,omitempty"`
			TakenAt   string `json:"takenAt,omitempty"`
			Reason    string `json:"reason,omitempty"`
		}{
			Delivered: res.Delivered,
			Restarted: res.Restarted,
			CommandID: res.CommandID,
			Kind:      res.Kind,
			Held:      res.Held,
			State:     res.State,
			TakenAt:   res.TakenAt,
			Reason:    res.Reason,
		})
	case EntityPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		a.handleSetEntity(w, path, agents, agentID, body)
	case BlockedPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		a.handleSetBlocked(w, path, agents, agentID, body)
	case SessionNamePath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		a.handleSetSessionName(w, path, agents, agentID, body)
	case CleanupCheckPath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		check, err := agents.CleanupCheck(agentID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, toCleanupCheckJSON(check))
	case SessionFilesPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		a.handleRestoreSessionFile(w, path, agents, agentID, body)
	case ImagesPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		a.handleAddImage(w, r, path, agents, agentID)
	case FilesPath, ContentPath, DetectionPath, ComponentMapPath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		a.handleFiles(w, path, agentID, verb, r.URL.Query().Get("path"))
	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
	}
}

func (a *WorkspaceAPI) handleSetEntity(w http.ResponseWriter, path string, agents *AgentRuntime, agentID, body string) {
	obj, err := parseJSONObject(body)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	blocked, ok := objRequiredBool(obj, "blocked")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "blocked is required and must be a boolean")
		return
	}
	title, ok := objNullableString(obj, "title")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "title must be a string or null")
		return
	}
	status, ok := objNullableString(obj, "status")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "status must be a string or null")
		return
	}
	blockSource, ok := objNullableString(obj, "blockSource")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "blockSource must be a string or null")
		return
	}
	facts := codingagents.EntityFacts{
		Title:       V(title),
		Status:      V(status),
		Blocked:     blocked,
		BlockSource: V(blockSource),
	}
	renamed, err := agents.SetEntity(agentID, facts)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusOK, struct {
		Title       *string `json:"title"`
		Status      *string `json:"status"`
		Blocked     bool    `json:"blocked"`
		BlockSource *string `json:"blockSource"`
		Renamed     int     `json:"renamed"`
	}{
		Title:       title,
		Status:      status,
		Blocked:     blocked,
		BlockSource: blockSource,
		Renamed:     renamed,
	})
}

func (a *WorkspaceAPI) handleSetBlocked(w http.ResponseWriter, path string, agents *AgentRuntime, agentID, body string) {
	obj, err := parseJSONObject(body)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	blocked, ok := objRequiredBool(obj, "blocked")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "blocked is required and must be a boolean")
		return
	}
	blockSource, ok := objNullableString(obj, "blockSource")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "blockSource must be a string or null")
		return
	}
	renamed, err := agents.SetBlocked(agentID, blocked, V(blockSource))
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusOK, struct {
		Blocked bool `json:"blocked"`
		Renamed int  `json:"renamed"`
	}{Blocked: blocked, Renamed: renamed})
}

func (a *WorkspaceAPI) handleSetSessionName(w http.ResponseWriter, path string, agents *AgentRuntime, agentID, body string) {
	obj, err := parseJSONObject(body)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	name, ok := objRequiredString(obj, "name")
	if !ok {
		httpapi.WriteError(w, http.StatusBadRequest, "name is required and must be a string")
		return
	}
	kept, err := agents.SetSessionName(agentID, name)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusOK, struct {
		Name string `json:"name"`
	}{Name: kept})
}

func (a *WorkspaceAPI) handleRestoreSessionFile(w http.ResponseWriter, path string, agents *AgentRuntime, agentID, body string) {
	obj, err := parseJSONObject(body)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	sessionID, okS := objRequiredString(obj, "sessionId")
	file, okF := objRequiredString(obj, "file")
	offset, okO := objRequiredInt64(obj, "offset")
	data, okD := objRequiredString(obj, "data")
	last, okL := objOptionalBool(obj, "last")
	if !okS || !okF || !okO || !okD || !okL {
		httpapi.WriteError(w, http.StatusBadRequest,
			"sessionId, file and data must be strings, offset a number and last a boolean")
		return
	}
	written, err := agents.RestoreSessionFile(agentID, sessionID, file, offset, data, last)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusOK, struct {
		AgentID   string `json:"agentId"`
		SessionID string `json:"sessionId"`
		File      string `json:"file"`
		Size      int64  `json:"size"`
		Restored  bool   `json:"restored"`
	}{
		AgentID:   agentID,
		SessionID: sessionID,
		File:      file,
		Size:      written.Size,
		Restored:  written.Restored,
	})
}

func (a *WorkspaceAPI) handleAddImage(w http.ResponseWriter, r *http.Request, path string, agents *AgentRuntime, agentID string) {
	if err := agents.Known(agentID); err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxAgentImageBytes+1))
	if err != nil {
		httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
		return
	}
	if len(data) > MaxAgentImageBytes {
		// A caller still sending may miss the answer: the tunnel closes under it. Read on, up to a bound.
		_, _ = io.CopyN(io.Discard, r.Body, MaxAgentImageBytes)
		httpapi.WriteError(w, http.StatusRequestEntityTooLarge, "The image is larger than 20 MB")
		return
	}
	stored, err := agents.AddImage(agentID, data)
	if err != nil {
		a.writeDomainError(w, path, err)
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusCreated, struct {
		Path string `json:"path"`
	}{Path: stored})
}

func (a *WorkspaceAPI) handleFiles(w http.ResponseWriter, path, agentID, verb, pathParam string) {
	a.mu.RLock()
	worktrees := a.worktrees
	agents := a.agents
	declaredFn := a.declaredFrameworks
	a.mu.RUnlock()

	standing := agents != nil && agents.IsStanding(agentID)
	if !standing && !worktrees.Exists(agentID) {
		httpapi.WriteErrorCode(w, http.StatusNotFound, CodeNoSuchAgent, "No such agent")
		return
	}
	var root string
	if standing {
		root = worktrees.Base()
	} else {
		root, _ = worktrees.WrapperDir(agentID)
	}

	a.mu.Lock()
	bundle := a.agentFiles[agentID]
	if bundle == nil {
		local := files.NewLocalWorkspaceFiles(root)
		bundle = &agentFilesBundle{
			browser:      files.NewBrowser(local),
			detection:    detection.NewDetectionServiceWithDeclared(local, declaredFn),
			componentMap: detection.NewComponentMapService(local),
		}
		a.agentFiles[agentID] = bundle
	}
	a.mu.Unlock()

	switch verb {
	case FilesPath:
		listing, err := bundle.browser.ListFiles(pathParam)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		if listing.Paths == nil {
			listing.Paths = []string{}
		}
		if listing.LazyDirs == nil {
			listing.LazyDirs = []files.LazyDir{}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, listing)
	case ContentPath:
		content, err := bundle.browser.ReadFile(pathParam)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, content)
	case DetectionPath:
		det, err := bundle.detection.Detect(worktrees.MarkerFor(root))
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		if det.Projects == nil {
			det.Projects = []detection.DetectionProject{}
		}
		if det.Frameworks == nil {
			det.Frameworks = []detection.FrameworkMembership{}
		}
		if det.Links == nil {
			det.Links = []detection.FileLink{}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, det)
	case ComponentMapPath:
		cm := bundle.componentMap.ComponentMap(worktrees.MarkerFor(root))
		if cm.Components == nil {
			cm.Components = []detection.ComponentMapEntry{}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, cm)
	}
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
	launch := a.agentLaunch
	agents := a.agents
	sessions := a.agentSessions
	plugins := a.agentPlugins
	refinement := a.promptRefinement
	defaults := a.agentDefaults
	imageVersion := a.imageVersion
	capsFn := a.harnessCapabilities
	wsCtx := a.workspaceContext
	a.mu.RUnlock()

	if launch == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Coding agents are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	workspaceID := ""
	if wsCtx != nil {
		workspaceID = wsCtx.WorkspaceID()
	}
	agentID := r.URL.Query().Get("agentId")

	switch {
	case path == AgentsAvailablePath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		caps := capsFn()
		if caps == nil {
			caps = []codingagents.HarnessCapabilities{}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, codingagents.AvailableAgentsResponse{
			Agents:       codingagents.AllAgentTypes(),
			DefaultAgent: defaults.DefaultAgentType(),
			ImageVersion: imageVersion,
			ReportedBy:   reportedByName,
			Capabilities: caps,
		})
	case path == AgentsSignInPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		obj, err := parseJSONObject(body)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		var requested codingagents.AgentType
		if raw, ok := objString(obj, "agentType"); ok && !isJavaBlank(raw) {
			parsed, valid := codingagents.ParseAgentType(raw)
			if !valid {
				httpapi.WriteError(w, http.StatusBadRequest, "Invalid agentType: "+raw)
				return
			}
			requested = parsed
		}
		cmd, err := launch.LaunchLogin(defaults.Resolve(requested))
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, commands.ToCommandResponse(cmd, workspaceID))
	case path == AgentSessionsPath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		tree := sessions.SessionTree()
		if tree == nil {
			tree = []codingagents.AgentSessionNodeDTO{}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, codingagents.ListAgentSessionsResponse{Sessions: tree})
	case path == AgentPluginsPath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if agentID == "" {
			list, err := plugins.ListInstalled()
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			writePluginsJSON(w, list)
			return
		}
		tree, ok := configTreeFor(agents, agentID)
		if !ok {
			httpapi.WriteError(w, http.StatusNotFound, "Agent "+agentID+" has no agent config checkout here")
			return
		}
		list, err := plugins.ListFor(tree)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		writePluginsJSON(w, list)
	case strings.HasPrefix(path, AgentPluginsPath+"/"):
		rest := strings.TrimPrefix(path, AgentPluginsPath+"/")
		if !strings.HasSuffix(rest, "/install") || r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
			return
		}
		pluginID := strings.TrimSuffix(rest, "/install")
		if agentID == "" {
			list, err := plugins.Install(pluginID)
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			writePluginsJSON(w, list)
			return
		}
		tree, ok := configTreeFor(agents, agentID)
		if !ok {
			httpapi.WriteError(w, http.StatusNotFound, "Agent "+agentID+" has no agent config checkout here")
			return
		}
		list, err := plugins.EnableFor(tree, pluginID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		agents.SyncConfigLater(agentID)
		writePluginsJSON(w, list)
	case path == PromptRefinementsPth:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readBodyString(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, "Could not read the request body")
			return
		}
		obj, err := parseJSONObject(body)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		transcript, _ := objString(obj, "transcript")
		preamble, _ := objString(obj, "preamble")
		prompt, err := refinement.Refine(transcript, preamble)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, codingagents.RefinePromptResponse{Prompt: prompt})
	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
	}
}

func configTreeFor(agents *AgentRuntime, agentID string) (string, bool) {
	if agents == nil || !ValidAgentID(agentID) {
		return "", false
	}
	return agents.ConfigTree(agentID)
}

func writePluginsJSON(w http.ResponseWriter, list []codingagents.InstalledPluginDTO) {
	if list == nil {
		list = []codingagents.InstalledPluginDTO{}
	}
	_ = httpapi.WriteJSON(w, http.StatusOK, codingagents.ListPluginsResponse{Installed: list})
}

// --- Error mapping ---

func (a *WorkspaceAPI) writeDomainError(w http.ResponseWriter, path string, err error) {
	var wtErr *AgentWorktreeError
	if errors.As(err, &wtErr) {
		httpapi.WriteError(w, wtErr.Status, wtErr.Message)
		return
	}
	var unknownErr *UnknownAgentError
	if errors.As(err, &unknownErr) {
		httpapi.WriteErrorCode(w, http.StatusNotFound, unknownErr.Code(), unknownErr.Error())
		return
	}
	var fileErr *files.Error
	if errors.As(err, &fileErr) {
		httpapi.WriteError(w, fileErr.Status(), fileErr.Error())
		return
	}
	if errors.Is(err, commands.ErrCommandNotFound) {
		httpapi.WriteError(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, commands.ErrInvalidCommandRequest) {
		httpapi.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	var notSignedIn *codingagents.AgentNotSignedInError
	if errors.As(err, &notSignedIn) {
		var agentType *string
		if notSignedIn.Harness != "" {
			agentType = S(string(notSignedIn.Harness))
		}
		_ = httpapi.WriteJSON(w, http.StatusConflict, struct {
			Error     string  `json:"error"`
			AgentType *string `json:"agentType"`
			Message   string  `json:"message"`
		}{
			Error:     "not-signed-in",
			AgentType: agentType,
			Message:   notSignedIn.Error(),
		})
		return
	}
	var sessMissing *SessionMissingError
	if errors.As(err, &sessMissing) {
		_ = httpapi.WriteJSON(w, http.StatusConflict, struct {
			Error     string `json:"error"`
			SessionID string `json:"sessionId"`
			Message   string `json:"message"`
		}{
			Error:     "session-missing",
			SessionID: sessMissing.SessionID,
			Message:   sessMissing.Error(),
		})
		return
	}
	var offsetMismatch *OffsetMismatchError
	if errors.As(err, &offsetMismatch) {
		_ = httpapi.WriteJSON(w, http.StatusConflict, struct {
			Error   string `json:"error"`
			Size    int64  `json:"size"`
			Message string `json:"message"`
		}{
			Error:   "offset-mismatch",
			Size:    offsetMismatch.Size,
			Message: offsetMismatch.Error(),
		})
		return
	}
	a.logger.Error("workspace-daemon API failed", "path", path, "err", err)
	httpapi.WriteError(w, http.StatusInternalServerError, "Internal error")
}

// --- JSON DTOs matching golden masters ---

type agentWorktreeStartedJSON struct {
	AgentID   string  `json:"agentId"`
	Path      string  `json:"path"`
	CommandID string  `json:"commandId"`
	Launched  bool    `json:"launched"`
	Resumed   bool    `json:"resumed"`
	SessionID *string `json:"sessionId"`

	InstructionState string `json:"instructionState,omitempty"`
}

type agentBranchJSON struct {
	Repository string `json:"repository"`
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	Head       string `json:"head"`
	Pushed     bool   `json:"pushed"`
}

type agentWorktreeJSON struct {
	AgentID        string            `json:"agentId"`
	WorkID         *string           `json:"workId"`
	WrapperBranch  *string           `json:"wrapperBranch"`
	Path           string            `json:"path"`
	HarnessRunning bool              `json:"harnessRunning"`
	CommandID      *string           `json:"commandId"`
	SessionID      *string           `json:"sessionId"`
	Branches       []agentBranchJSON `json:"branches"`
	Dirty          bool              `json:"dirty"`
	Unpushed       bool              `json:"unpushed"`
	Adhoc          bool              `json:"adhoc,omitempty"`
}

type cleanupCheckJSON struct {
	Clean     bool       `json:"clean"`
	Delivered bool       `json:"delivered"`
	Dirty     []string   `json:"dirty"`
	Unpushed  []Leftover `json:"unpushed"`
	InRelease []Leftover `json:"inRelease"`
	Busy      bool       `json:"busy"`
}

type interruptErrorJSON struct {
	Error string `json:"error"`
}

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
				Repository: st.Repository,
				Path:       st.Path,
				Branch:     *st.Branch,
				Head:       st.Head,
				Pushed:     st.Pushed,
			})
		}
	}
	return agentWorktreeJSON{
		AgentID:        v.AgentID,
		WorkID:         v.WorkID,
		WrapperBranch:  v.WrapperBranch,
		Path:           v.Path,
		HarnessRunning: v.HarnessRunning,
		CommandID:      v.CommandID,
		SessionID:      v.SessionID,
		Branches:       branches,
		Dirty:          dirty,
		Unpushed:       unpushed,
		Adhoc:          v.Adhoc,
	}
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
	return cleanupCheckJSON{
		Clean:     c.Clean(),
		Delivered: c.Delivered(),
		Dirty:     dirty,
		Unpushed:  unpushed,
		InRelease: inRelease,
		Busy:      c.Busy,
	}
}

// --- Request parsing helpers ---

func readBodyString(r *http.Request) (string, error) {
	if r.Body == nil {
		return "", nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, httpapi.DefaultMaxBodyBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > httpapi.DefaultMaxBodyBytes {
		return "", commands.NewInvalidCommandRequestError("Request body too large")
	}
	return string(data), nil
}

func parseJSONObject(body string) (map[string]json.RawMessage, error) {
	if isJavaBlank(body) {
		return map[string]json.RawMessage{}, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &obj); err != nil || obj == nil {
		return nil, commands.NewInvalidCommandRequestError("Expected a JSON body")
	}
	return obj, nil
}

func parseStartRequest(body string) (AgentStartRequest, error) {
	obj, err := parseJSONObject(body)
	if err != nil {
		return AgentStartRequest{}, err
	}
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
	var harness codingagents.AgentType
	if raw, has := objString(obj, "harness"); has && !isJavaBlank(raw) {
		parsed, valid := codingagents.ParseAgentType(raw)
		if !valid {
			return AgentStartRequest{}, commands.NewInvalidCommandRequestError("Invalid harness: " + raw)
		}
		harness = parsed
	}
	var surface codingagents.AgentSurface
	if raw, has := objString(obj, "surface"); has && !isJavaBlank(raw) {
		parsed, err := codingagents.AgentSurfaceOf(raw)
		if err != nil {
			return AgentStartRequest{}, err
		}
		surface = parsed
	}
	var mode codingagents.AgentLaunchMode
	if raw, has := objString(obj, "mode"); has && !isJavaBlank(raw) {
		switch codingagents.AgentLaunchMode(strings.ToUpper(strings.TrimSpace(raw))) {
		case codingagents.AgentLaunchModeChat:
			mode = codingagents.AgentLaunchModeChat
		case codingagents.AgentLaunchModeInteractive:
			mode = codingagents.AgentLaunchModeInteractive
		default:
			return AgentStartRequest{}, commands.NewInvalidCommandRequestError("Invalid mode: " + raw)
		}
	}
	entity, err := parseStartEntityFacts(obj)
	if err != nil {
		return AgentStartRequest{}, err
	}
	cfg, err := parseAgentConfig(obj)
	if err != nil {
		return AgentStartRequest{}, err
	}
	restorable, ok := objOptionalBool(obj, "restorable")
	if !ok {
		return AgentStartRequest{}, commands.NewInvalidCommandRequestError("restorable must be a boolean")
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

	return AgentStartRequest{
		AgentID:       agentID,
		WorkID:        workID,
		EntityID:      entityID,
		WrapperBranch: wrapperBranch,
		Harness:       harness,
		SessionID:     sessionID,
		Env:           env,
		Instruction:   instruction,
		Surface:       surface,
		Mode:          mode,
		Entity:        entity,
		AgentConfig:   cfg,
		Restorable:    restorable,
		Standing:      standing,
		Adhoc:         adhoc,
		InstructionID: V(instructionID),
		SessionName:   V(sessionName),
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

func parseAgentConfig(obj map[string]json.RawMessage) (*AgentConfig, error) {
	raw, has := obj["agentConfig"]
	if !has || isRawNull(raw) {
		return nil, nil
	}
	var cfgObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cfgObj); err != nil || cfgObj == nil {
		return nil, commands.NewInvalidCommandRequestError(
			"agentConfig must carry a repositoryId and a repositoryPath")
	}
	repoID, okID := objRequiredString(cfgObj, "repositoryId")
	repoPath, okPath := objRequiredString(cfgObj, "repositoryPath")
	if !okID || !okPath || isJavaBlank(repoID) || isJavaBlank(repoPath) {
		return nil, commands.NewInvalidCommandRequestError(
			"agentConfig must carry a repositoryId and a repositoryPath")
	}
	if !ValidRepositoryPath(repoPath) {
		return nil, commands.NewInvalidCommandRequestError(
			"agentConfig.repositoryPath must be <projectId>/<repoName>")
	}
	return &AgentConfig{RepositoryID: repoID, RepositoryPath: repoPath}, nil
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
