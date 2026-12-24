package projectmode

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

// Route constants matching qits-projects-daemon ProjectsApi.java.
const (
	CommandsPath               = "/commands"
	CommandActionsPath         = "/commands/actions"
	AgentsPath                 = "/agents"
	AgentsAvailablePath        = "/agents/available"
	AgentsSignInPath           = "/agents/sign-in"
	AgentSessionsPath          = "/agent-sessions"
	FrontDeskPromptPath        = "/front-desk/prompt"
	FrontDeskLastAnswerPath    = "/front-desk/last-answer"
	FrontDeskTurnPath          = "/front-desk/turn"
	FrontDeskSubmitPath        = "/front-desk/submit"
	NamedAgentsPath            = "/named-agents"
	NamedAgentPromptSuffix     = "/prompt"
	NamedAgentLastAnswerSuffix = "/last-answer"

	// SessionCredentialsRetryAfterSeconds is the Retry-After value returned when a launch
	// is deferred inside the sessionCredentials grace window.
	SessionCredentialsRetryAfterSeconds = 5

	// WaitingForSessionCredentialsMessage matches the golden-master 503 message verbatim.
	WaitingForSessionCredentialsMessage = "Waiting for session credentials from qits; retry in a few seconds."
)

// ProjectContext supplies project identity and current checkout coordinates.
type ProjectContext interface {
	ProjectID() string
	RepoName() string
	Branch() string
	CommitHash() string
}

// ProjectsAPI serves all qits-projects-daemon HTTP and WebSocket routes.
// It expects BasePath (if any) to already be stripped by httpapi.NewAPIServer,
// and also handles prefix-free direct calls identically.
//
// 1:1 port of qits-projects-daemon ProjectsApi.java + CommandJson/AgentJson/FrontDeskJson/ProjectsJson.
type ProjectsAPI struct {
	logger *slog.Logger

	mu                 sync.RWMutex
	commands           *commands.CommandService
	registry           *commands.CommandRegistry
	sockets            *commands.CommandSockets
	projectContext     ProjectContext
	agentLaunch        *codingagents.AgentLaunchService
	agentSessions      *codingagents.AgentSessionQueryService
	agentDefaults      codingagents.AgentDefaults
	agentCapabilities  []codingagents.HarnessCapabilities
	imageVersion       string
	reportedBy         string
	sessionCredentials *SessionCredentialStore
	sessionKeys        func(commandID string) string
	frontDeskInbox     *FrontDeskInbox
	namedAgents        *NamedAgentHost

	operations httpapi.Operations
}

// NewProjectsAPI constructs an initially unwired ProjectsAPI (returning 503 until wired).
func NewProjectsAPI(logger *slog.Logger) *ProjectsAPI {
	if logger == nil {
		logger = slog.Default()
	}
	a := &ProjectsAPI{
		logger:             logger,
		agentCapabilities:  []codingagents.HarnessCapabilities{},
		sessionCredentials: NewSessionCredentialStore(nil, nil, nil),
		sessionKeys:        func(string) string { return "" },
		operations:         httpapi.Operations{},
	}
	apigen.RegisterProjectCommands(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterProjectCodingAgents(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterFrontDesk(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	apigen.RegisterNamedAgents(a.operations, a, apicall.Open, a.failed, httpapi.Wire)
	return a
}

// WireCommands wires the commands service, registry, sockets, and project context.
func (a *ProjectsAPI) WireCommands(cmdService *commands.CommandService, registry *commands.CommandRegistry, ctx ProjectContext) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.commands = cmdService
	a.registry = registry
	a.projectContext = ctx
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
	}
}

// WireAgents wires the coding-agent surface and boot-time capability report.
func (a *ProjectsAPI) WireAgents(
	launch *codingagents.AgentLaunchService,
	sessions *codingagents.AgentSessionQueryService,
	defaults codingagents.AgentDefaults,
	capabilities []codingagents.HarnessCapabilities,
	imageVersion, reportedBy string,
) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.agentLaunch = launch
	a.agentSessions = sessions
	a.agentDefaults = defaults
	if capabilities == nil {
		a.agentCapabilities = []codingagents.HarnessCapabilities{}
	} else {
		a.agentCapabilities = append([]codingagents.HarnessCapabilities(nil), capabilities...)
	}
	a.imageVersion = imageVersion
	a.reportedBy = reportedBy
}

// WireSessions wires the per-session credential store used by POST /agents.
func (a *ProjectsAPI) WireSessions(store *SessionCredentialStore) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if store == nil {
		a.sessionCredentials = NewSessionCredentialStore(nil, nil, nil)
		return
	}
	a.sessionCredentials = store
}

// WireSessionKeys wires the commandID -> sessionKey lookup used in /commands and /agent-sessions.
func (a *ProjectsAPI) WireSessionKeys(fn func(commandID string) string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if fn == nil {
		a.sessionKeys = func(string) string { return "" }
		return
	}
	a.sessionKeys = fn
}

// WireFrontDesk wires the front desk inbox for /front-desk/* routes.
func (a *ProjectsAPI) WireFrontDesk(inbox *FrontDeskInbox) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.frontDeskInbox = inbox
}

// WireNamedAgents wires the named agent host for /named-agents/* routes.
func (a *ProjectsAPI) WireNamedAgents(host *NamedAgentHost) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.namedAgents = host
}

// CommandsChanged notifies attached command WebSockets to close cleanly for finished commands.
func (a *ProjectsAPI) CommandsChanged() {
	a.mu.RLock()
	sockets := a.sockets
	a.mu.RUnlock()
	if sockets != nil {
		sockets.CommandsChanged()
	}
}

// ServeHTTP dispatches all HTTP and WebSocket routes.
func (a *ProjectsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		a.dispatchCommand(w, r, path)
		return
	}
	if isAgentPath(path) {
		a.dispatchAgent(w, r, path)
		return
	}
	if isFrontDeskPath(path) {
		a.dispatchFrontDesk(w, r, path)
		return
	}
	if isNamedAgentPath(path) {
		a.dispatchNamedAgent(w, r, path)
		return
	}
	httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
}

// --- /commands ---

func (a *ProjectsAPI) dispatchCommand(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	wired := a.commands != nil && a.projectContext != nil
	a.mu.RUnlock()
	if !wired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	rest := strings.TrimPrefix(path, CommandsPath)
	if rest == "" || rest == "/" {
		op := apigen.OpProjectListCommands
		if r.Method == http.MethodPost {
			op = apigen.OpLaunchCommand
		}
		a.operations.Serve(w, r, op)
		return
	}
	commandID, verb, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	op, method := apigen.OpProjectGetCommand, http.MethodGet
	switch {
	case path == CommandActionsPath:
		op = apigen.OpListCommandActions
	case verb == "":
	case verb == "log":
		op = apigen.OpProjectGetCommandLog
	case verb == "terminate":
		op, method = apigen.OpProjectTerminateCommand, http.MethodPost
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

// --- /agents & /agent-sessions ---

func isAgentPath(path string) bool {
	return path == AgentsPath ||
		path == AgentsAvailablePath ||
		path == AgentsSignInPath ||
		path == AgentSessionsPath
}

func (a *ProjectsAPI) dispatchAgent(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	commandsWired, agentsWired := a.commands != nil, a.agentLaunch != nil
	a.mu.RUnlock()
	if !commandsWired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	if !agentsWired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Coding agents are not available yet")
		return
	}
	op, method := apigen.OpListAvailableAgents, http.MethodGet
	switch path {
	case AgentsPath:
		op, method = apigen.OpLaunchAgent, http.MethodPost
	case AgentsSignInPath:
		op, method = apigen.OpOpenAgentSignIn, http.MethodPost
	case AgentSessionsPath:
		op = apigen.OpListAgentSessions
	}
	if r.Method != method {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	a.operations.Serve(w, r, op)
}

// --- /front-desk/* ---

func isFrontDeskPath(path string) bool {
	return path == FrontDeskPromptPath ||
		path == FrontDeskLastAnswerPath ||
		path == FrontDeskTurnPath ||
		path == FrontDeskSubmitPath
}

func (a *ProjectsAPI) dispatchFrontDesk(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	commandsWired, deskWired := a.commands != nil, a.frontDeskInbox != nil
	a.mu.RUnlock()
	if !deskWired {
		writeRefused(w, http.StatusServiceUnavailable, "The front desk is not available yet")
		return
	}
	if !commandsWired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	op, method := apigen.OpGetFrontDeskLastAnswer, http.MethodGet
	switch path {
	case FrontDeskSubmitPath:
		op, method = apigen.OpSubmitFrontDesk, http.MethodPost
	case FrontDeskTurnPath:
		op, method = apigen.OpGetFrontDeskTurn, http.MethodPost
	case FrontDeskPromptPath:
		op, method = apigen.OpPromptFrontDesk, http.MethodPost
	}
	if r.Method != method {
		writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	a.operations.Serve(w, r, op)
}

// --- /named-agents/* ---

func isNamedAgentPath(path string) bool {
	if path == NamedAgentsPath {
		return true
	}
	_, rest, ok := parseNamedAgentPath(path)
	return ok && (rest == NamedAgentPromptSuffix || rest == NamedAgentLastAnswerSuffix)
}

func parseNamedAgentPath(path string) (name, rest string, ok bool) {
	tail, hasPrefix := strings.CutPrefix(path, NamedAgentsPath+"/")
	if !hasPrefix {
		return "", "", false
	}
	slash := strings.IndexByte(tail, '/')
	if slash <= 0 {
		return "", "", false
	}
	return tail[:slash], tail[slash:], true
}

func (a *ProjectsAPI) dispatchNamedAgent(w http.ResponseWriter, r *http.Request, path string) {
	a.mu.RLock()
	commandsWired, hostWired := a.commands != nil, a.namedAgents != nil
	a.mu.RUnlock()
	if !hostWired {
		writeRefused(w, http.StatusServiceUnavailable, "Named agents are not available yet")
		return
	}
	if !commandsWired {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	op, method := apigen.OpListNamedAgents, http.MethodGet
	name, rest, below := parseNamedAgentPath(path)
	switch {
	case below && rest == NamedAgentPromptSuffix:
		op, method = apigen.OpPromptNamedAgent, http.MethodPost
	case below:
		op = apigen.OpGetNamedAgentLastAnswer
	}
	if r.Method != method {
		writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	a.operations.Serve(w, r, op, "name", name)
}

// --- JSON wire shapes matching golden masters byte-for-byte ---

// The shapes of the API, as docs/openapi.yml has them.
type (
	projectCommandJSON               = apigen.ProjectCommand
	projectCommandEnvelope           = apigen.ProjectCommandEnvelope
	projectListCommandsResponse      = apigen.ProjectCommandList
	projectActionJSON                = apigen.ProjectAction
	projectListActionsResponse       = apigen.ProjectActionList
	projectAgentSessionNodeJSON      = apigen.ProjectAgentSessionNode
	projectListAgentSessionsResponse = apigen.ProjectAgentSessionTree
	promptedJSON                     = apigen.DeskPrompted
	frontDeskAnswerJSON              = apigen.DeskAnswer
	turnJSON                         = apigen.DeskTurn
	submitJSON                       = apigen.DeskSubmitted
	namedAgentJSON                   = apigen.NamedAgent
	namedAgentsResponseJSON          = apigen.NamedAgentList
)

func toProjectCommandJSON(cmd commands.Command, projectID, repoName string, sessionKeys func(string) string) projectCommandJSON {
	sessions := make([]commands.AgentSessionRefJSON, len(cmd.AgentSessions))
	for i, s := range cmd.AgentSessions {
		sessions[i] = commands.AgentSessionRefJSON{
			SessionID:           s.SessionID,
			Source:              enum.Of(apigen.ParseAgentSessionSource, s.Source),
			RecordedAt:          s.RecordedAt.UTC(),
			ForkedFromSessionID: s.ForkedFromSessionID,
			TranscriptPath:      s.TranscriptPath,
		}
	}
	sk := ""
	if sessionKeys != nil {
		sk = sessionKeys(cmd.ID)
	}
	out := projectCommandJSON{
		ID:              cmd.ID,
		ProjectID:       projectID,
		RepoName:        repoName,
		Branch:          cmd.Branch,
		ActionName:      cmd.ActionName,
		Status:          enum.Of(apigen.ParseCommandStatus, cmd.Status),
		Interactive:     cmd.Interactive,
		Kind:            enum.Of(apigen.ParseCommandKind, cmd.Kind),
		LaunchedAt:      cmd.LaunchedAt.UTC(),
		AgentSessions:   sessions,
		AgentSurface:    enum.Of(apigen.ParseAgentSurface, cmd.AgentSurface),
		SessionKey:      sk,
		CommitHash:      cmd.CommitHash,
		ShortCommitHash: commands.ShortCommitHash(cmd.CommitHash),
		ActionID:        cmd.ActionID,
		ExitCode:        commands.Int64Of(cmd.ExitCode),
	}
	if cmd.FinishedAt != nil {
		at := cmd.FinishedAt.UTC()
		out.FinishedAt = &at
	}
	if rec := strings.TrimSpace(cmd.AgentLaunchRecord); rec != "" {
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(rec), &obj) == nil && obj != nil {
			out.AgentLaunchRecord = json.RawMessage(rec)
		}
	}
	return out
}

func toProjectAgentSessionNode(n codingagents.AgentSessionNodeDTO, sessionKeys func(string) string) projectAgentSessionNodeJSON {
	subs := n.Subagents
	if subs == nil {
		subs = []codingagents.AgentSubagentDTO{}
	}
	children := make([]projectAgentSessionNodeJSON, len(n.Children))
	for i, c := range n.Children {
		children[i] = toProjectAgentSessionNode(c, sessionKeys)
	}
	sk := ""
	if sessionKeys != nil && n.NewestCommandID != "" {
		sk = sessionKeys(n.NewestCommandID)
	}
	first := n.FirstRecordedAt
	if string(first) == `""` {
		first = nil // the project half leaves it out
	}
	return projectAgentSessionNodeJSON{
		SessionID:           n.SessionID,
		FirstRecordedAt:     first,
		ForkedFromSessionID: n.ForkedFromSessionID,
		MessageCount:        n.MessageCount,
		NewestCommandID:     n.NewestCommandID,
		SessionKey:          sk,
		Subagents:           subs,
		Children:            children,
	}
}

func writeRefused(w http.ResponseWriter, status int, reason string) {
	_ = httpapi.WriteJSON(w, status, apigen.DeskRefusal{Message: reason, Reason: reason})
}

// --- Request parsing helpers ---

func parseAgentLaunchRequest(body map[string]json.RawMessage) (codingagents.AgentLaunchRequest, error) {
	var scope codingagents.AgentMcpScope
	if raw := text(body, "scope"); strings.TrimSpace(raw) != "" {
		switch codingagents.AgentMcpScope(strings.ToUpper(strings.TrimSpace(raw))) {
		case codingagents.AgentMcpScopeActions:
			scope = codingagents.AgentMcpScopeActions
		case codingagents.AgentMcpScopeRepository:
			scope = codingagents.AgentMcpScopeRepository
		case codingagents.AgentMcpScopeProject:
			scope = codingagents.AgentMcpScopeProject
		default:
			return codingagents.AgentLaunchRequest{}, commands.NewInvalidCommandRequestError("Invalid scope: " + raw)
		}
	}
	var surface codingagents.AgentSurface
	if raw := text(body, "surface"); strings.TrimSpace(raw) != "" {
		s, err := codingagents.AgentSurfaceOf(raw)
		if err != nil {
			return codingagents.AgentLaunchRequest{}, err
		}
		surface = s
	}
	var mode codingagents.AgentLaunchMode
	if raw := text(body, "mode"); strings.TrimSpace(raw) != "" {
		switch codingagents.AgentLaunchMode(strings.ToUpper(strings.TrimSpace(raw))) {
		case codingagents.AgentLaunchModeChat:
			mode = codingagents.AgentLaunchModeChat
		case codingagents.AgentLaunchModeInteractive:
			mode = codingagents.AgentLaunchModeInteractive
		default:
			return codingagents.AgentLaunchRequest{}, commands.NewInvalidCommandRequestError("Invalid mode: " + raw)
		}
	}
	var agentType codingagents.AgentType
	if raw := text(body, "agentType"); strings.TrimSpace(raw) != "" {
		t, ok := codingagents.ParseAgentType(raw)
		if !ok {
			return codingagents.AgentLaunchRequest{}, commands.NewInvalidCommandRequestError("Invalid agentType: " + raw)
		}
		agentType = t
	}
	initialContext := text(body, "initialContext")
	resumeSessionID := text(body, "resumeSessionId")
	fork := yes(body, "fork")
	deliverTaskPrompt := yes(body, "deliverTaskPrompt")

	return codingagents.AgentLaunchRequest{
		Scope:             scope,
		Surface:           surface,
		Mode:              mode,
		InitialContext:    initialContext,
		ResumeSessionID:   resumeSessionID,
		Fork:              fork,
		DeliverTaskPrompt: deliverTaskPrompt,
		AgentType:         agentType,
	}, nil
}
