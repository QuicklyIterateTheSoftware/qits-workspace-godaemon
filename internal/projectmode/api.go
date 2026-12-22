package projectmode

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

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
}

// NewProjectsAPI constructs an initially unwired ProjectsAPI (returning 503 until wired).
func NewProjectsAPI(logger *slog.Logger) *ProjectsAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &ProjectsAPI{
		logger:             logger,
		agentCapabilities:  []codingagents.HarnessCapabilities{},
		sessionCredentials: NewSessionCredentialStore(nil, nil, nil),
		sessionKeys:        func(string) string { return "" },
	}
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
	cmdService := a.commands
	projCtx := a.projectContext
	sessionKeys := a.sessionKeys
	a.mu.RUnlock()

	if cmdService == nil || projCtx == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	projectID := projCtx.ProjectID()
	repoName := projCtx.RepoName()
	rest := strings.TrimPrefix(path, CommandsPath)

	if rest == "" || rest == "/" {
		if r.Method == http.MethodPost {
			body, err := readJSONObject(r)
			if err != nil {
				httpapi.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			actionID, _ := body["actionId"].(string)
			if strings.TrimSpace(actionID) == "" {
				httpapi.WriteError(w, http.StatusBadRequest, "actionId is required")
				return
			}
			cmd, err := cmdService.Launch(actionID)
			if err != nil {
				a.writeDomainError(w, path, err)
				return
			}
			_ = httpapi.WriteJSON(w, http.StatusOK, projectCommandEnvelope{
				Command: toProjectCommandJSON(cmd, projectID, repoName, nil),
			})
			return
		}
		status, err := parseOptionalStatus(r.URL.Query().Get("status"))
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		list := cmdService.List(status)
		entries := make([]projectCommandEnvelope, len(list))
		for i, cmd := range list {
			entries[i] = projectCommandEnvelope{
				Command: toProjectCommandJSON(cmd, projectID, repoName, sessionKeys),
			}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, projectListCommandsResponse{Entries: entries})
		return
	}

	if path == CommandActionsPath {
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		actions := cmdService.AvailableActions()
		out := make([]projectActionJSON, len(actions))
		for i, act := range actions {
			out[i] = projectActionJSON{
				ID:          act.ID,
				Name:        act.Name,
				Interactive: act.Interactive,
			}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, projectListActionsResponse{Actions: out})
		return
	}

	parts := strings.SplitN(strings.TrimPrefix(rest, "/"), "/", 2)
	commandID := parts[0]
	verb := ""
	if len(parts) > 1 {
		verb = parts[1]
	}

	switch verb {
	case "":
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		cmd, err := cmdService.Get(commandID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, toProjectCommandJSON(cmd, projectID, repoName, sessionKeys))
	case "log":
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		sev, err := parseOptionalSeverity(r.URL.Query().Get("severity"))
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		ch, err := parseOptionalChannel(r.URL.Query().Get("channel"))
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		lines, err := cmdService.Log(commandID, sev, ch)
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
		cmd, err := cmdService.Terminate(commandID)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, toProjectCommandJSON(cmd, projectID, repoName, sessionKeys))
	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
	}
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
	cmdService := a.commands
	launch := a.agentLaunch
	sessions := a.agentSessions
	defaults := a.agentDefaults
	caps := a.agentCapabilities
	imageVersion := a.imageVersion
	reportedBy := a.reportedBy
	projCtx := a.projectContext
	creds := a.sessionCredentials
	sessionKeys := a.sessionKeys
	a.mu.RUnlock()

	if cmdService == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}
	if launch == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Coding agents are not available yet")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	switch path {
	case AgentsAvailablePath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		defaultAgent := codingagents.AgentTypeClaude
		if defaults != nil {
			defaultAgent = defaults.DefaultAgentType()
		}
		reports := caps
		if reports == nil {
			reports = []codingagents.HarnessCapabilities{}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, codingagents.AvailableAgentsResponse{
			Agents:       codingagents.AllAgentTypes(),
			DefaultAgent: defaultAgent,
			ImageVersion: imageVersion,
			ReportedBy:   reportedBy,
			Capabilities: reports,
		})

	case AgentsPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readJSONObject(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		req, err := parseAgentLaunchRequest(body)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		overlay, err := creds.OverlayFor(DeskAgentsKey, nil)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		req = req.WithEnvironment(ScrubSecretOverlay(nil, overlay))
		cmd, err := launch.Launch(req)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, projectCommandEnvelope{
			Command: toProjectCommandJSON(cmd, projCtx.ProjectID(), projCtx.RepoName(), nil),
		})

	case AgentsSignInPath:
		if r.Method != http.MethodPost {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readJSONObject(r)
		if err != nil {
			httpapi.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		agentType := codingagents.AgentTypeClaude
		if defaults != nil {
			agentType = defaults.DefaultAgentType()
		}
		if requested, _ := body["agentType"].(string); strings.TrimSpace(requested) != "" {
			parsed, ok := codingagents.ParseAgentType(requested)
			if !ok {
				httpapi.WriteError(w, http.StatusBadRequest, "Invalid agentType: "+requested)
				return
			}
			agentType = parsed
		}
		cmd, err := launch.LaunchLogin(agentType)
		if err != nil {
			a.writeDomainError(w, path, err)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, projectCommandEnvelope{
			Command: toProjectCommandJSON(cmd, projCtx.ProjectID(), projCtx.RepoName(), nil),
		})

	case AgentSessionsPath:
		if r.Method != http.MethodGet {
			httpapi.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		var tree []codingagents.AgentSessionNodeDTO
		if sessions != nil {
			tree = sessions.SessionTree()
		}
		nodes := make([]projectAgentSessionNodeJSON, len(tree))
		for i, n := range tree {
			nodes[i] = toProjectAgentSessionNode(n, sessionKeys)
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, projectListAgentSessionsResponse{Sessions: nodes})

	default:
		httpapi.WriteError(w, http.StatusNotFound, "No such endpoint")
	}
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
	cmdService := a.commands
	inbox := a.frontDeskInbox
	a.mu.RUnlock()

	if inbox == nil {
		writeRefused(w, http.StatusServiceUnavailable, "The front desk is not available yet")
		return
	}
	if cmdService == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}

	switch path {
	case FrontDeskLastAnswerPath:
		if r.Method != http.MethodGet {
			writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		ans, ok := inbox.LastAnswer()
		if !ok {
			writeRefused(w, http.StatusNotFound, "No front desk is kept")
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, answerJSON(ans))

	case FrontDeskSubmitPath:
		if r.Method != http.MethodPost {
			writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		sub := inbox.Submit()
		if sub.CommandID == nil {
			writeRefused(w, http.StatusConflict, "The front desk is not running")
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, submitJSON{
			CommandID: sub.CommandID,
			Submitted: sub.Submitted,
		})

	case FrontDeskTurnPath:
		if r.Method != http.MethodPost {
			writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readJSONObject(r)
		if err != nil {
			writeRefused(w, http.StatusBadRequest, err.Error())
			return
		}
		marker, _ := body["marker"].(string)
		if strings.TrimSpace(marker) == "" {
			writeRefused(w, http.StatusBadRequest, "marker is required")
			return
		}
		commandID, _ := body["commandId"].(string)
		turn, ok := inbox.Turn(marker, commandID)
		if !ok {
			writeRefused(w, http.StatusNotFound, "No front desk is kept")
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, turnJSON{
			CommandID:     turn.CommandID,
			KeptCommandID: turn.KeptCommandID,
			TakenAt:       turn.TakenAt,
			Queued:        turn.Queued,
			LastPromptAt:  turn.LastPromptAt,
			IdleSince:     turn.IdleSince,
		})

	case FrontDeskPromptPath:
		if r.Method != http.MethodPost {
			writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		body, err := readJSONObject(r)
		if err != nil {
			writeRefused(w, http.StatusBadRequest, err.Error())
			return
		}
		text, _ := body["text"].(string)
		if strings.TrimSpace(text) == "" {
			writeRefused(w, http.StatusBadRequest, "text is required")
			return
		}
		outcome := inbox.Prompt(text)
		writePromptOutcome(w, outcome, "The front desk is not running",
			"The front desk inbox is full ("+strconv.Itoa(FrontDeskInboxCapacity)+" turns)")
	}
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
	cmdService := a.commands
	host := a.namedAgents
	a.mu.RUnlock()

	if host == nil {
		writeRefused(w, http.StatusServiceUnavailable, "Named agents are not available yet")
		return
	}
	if cmdService == nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "Commands are not available yet")
		return
	}

	if path == NamedAgentsPath {
		if r.Method != http.MethodGet {
			writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		agents := host.Agents()
		items := make([]namedAgentJSON, len(agents))
		for i, ag := range agents {
			items[i] = namedAgentJSON{
				Name:      ag.Name,
				Key:       ag.Key,
				Surface:   ag.Surface,
				State:     ag.State,
				CommandID: ag.CommandID,
				SessionID: ag.SessionID,
			}
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, namedAgentsResponseJSON{Agents: items})
		return
	}

	name, rest, _ := parseNamedAgentPath(path)
	isPrompt := rest == NamedAgentPromptSuffix
	expectedMethod := http.MethodGet
	if isPrompt {
		expectedMethod = http.MethodPost
	}
	if r.Method != expectedMethod {
		writeRefused(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !ValidNamedAgentName(name) {
		writeRefused(w, http.StatusBadRequest, "Not a named agent's name: "+name)
		return
	}

	if !isPrompt {
		ans, ok := host.LastAnswer(name)
		if !ok {
			writeRefused(w, http.StatusNotFound, "No named agent '"+name+"'")
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusOK, answerJSON(ans))
		return
	}

	body, err := readJSONObject(r)
	if err != nil {
		writeRefused(w, http.StatusBadRequest, err.Error())
		return
	}
	text, _ := body["text"].(string)
	if strings.TrimSpace(text) == "" {
		writeRefused(w, http.StatusBadRequest, "text is required")
		return
	}
	outcome, ok := host.Prompt(name, text)
	if !ok {
		writeRefused(w, http.StatusNotFound, "No named agent '"+name+"'")
		return
	}
	writePromptOutcome(w, outcome,
		"The named agent '"+name+"' is not running",
		"The named agent '"+name+"' inbox is full ("+strconv.Itoa(FrontDeskInboxCapacity)+" turns)")
}

// --- JSON wire shapes matching golden masters byte-for-byte ---

type projectCommandJSON struct {
	ID                string                         `json:"id"`
	ProjectID         string                         `json:"projectId"`
	RepoName          string                         `json:"repoName"`
	Branch            string                         `json:"branch"`
	ActionName        string                         `json:"actionName"`
	Status            commands.CommandStatus         `json:"status"`
	Interactive       bool                           `json:"interactive"`
	Kind              commands.CommandKind           `json:"kind"`
	LaunchedAt        string                         `json:"launchedAt"`
	AgentSessions     []commands.AgentSessionRefJSON `json:"agentSessions"`
	AgentSurface      string                         `json:"agentSurface,omitempty"`
	SessionKey        string                         `json:"sessionKey,omitempty"`
	AgentLaunchRecord json.RawMessage                `json:"agentLaunchRecord,omitempty"`
	CommitHash        string                         `json:"commitHash,omitempty"`
	ShortCommitHash   string                         `json:"shortCommitHash,omitempty"`
	ActionID          string                         `json:"actionId,omitempty"`
	ExitCode          *int                           `json:"exitCode,omitempty"`
	FinishedAt        string                         `json:"finishedAt,omitempty"`
}

type projectCommandEnvelope struct {
	Command projectCommandJSON `json:"command"`
}

type projectListCommandsResponse struct {
	Entries []projectCommandEnvelope `json:"entries"`
}

type projectActionJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Interactive bool   `json:"interactive"`
}

type projectListActionsResponse struct {
	Actions []projectActionJSON `json:"actions"`
}

type projectAgentSessionNodeJSON struct {
	SessionID           string                          `json:"sessionId"`
	FirstRecordedAt     string                          `json:"firstRecordedAt,omitempty"`
	ForkedFromSessionID string                          `json:"forkedFromSessionId,omitempty"`
	MessageCount        *int                            `json:"messageCount,omitempty"`
	NewestCommandID     string                          `json:"newestCommandId,omitempty"`
	SessionKey          string                          `json:"sessionKey,omitempty"`
	Subagents           []codingagents.AgentSubagentDTO `json:"subagents"`
	Children            []projectAgentSessionNodeJSON   `json:"children"`
}

type projectListAgentSessionsResponse struct {
	Sessions []projectAgentSessionNodeJSON `json:"sessions"`
}

type promptedJSON struct {
	CommandID *string `json:"commandId"`
	State     *string `json:"state"`
	Delivered bool    `json:"delivered"`
	Queued    bool    `json:"queued"`
	Position  *int    `json:"position"`
}

type frontDeskAnswerJSON struct {
	CommandID *string `json:"commandId"`
	SessionID *string `json:"sessionId"`
	State     *string `json:"state"`
	Text      *string `json:"text"`
	At        *string `json:"at"`
}

type turnJSON struct {
	CommandID     string  `json:"commandId"`
	KeptCommandID *string `json:"keptCommandId"`
	TakenAt       *string `json:"takenAt"`
	// Queued covers both the daemon's inbox queue and Claude Code's own input queue.
	Queued       bool    `json:"queued"`
	LastPromptAt *string `json:"lastPromptAt"`
	// IdleSince is when the target's last turn ended; null while a turn is running.
	IdleSince *string `json:"idleSince"`
}

type submitJSON struct {
	CommandID *string `json:"commandId"`
	Submitted bool    `json:"submitted"`
}

type namedAgentJSON struct {
	Name      string  `json:"name"`
	Key       string  `json:"key"`
	Surface   *string `json:"surface"`
	State     string  `json:"state"`
	CommandID *string `json:"commandId"`
	SessionID *string `json:"sessionId"`
}

type namedAgentsResponseJSON struct {
	Agents []namedAgentJSON `json:"agents"`
}

type refusedJSON struct {
	Message string `json:"message"`
	Reason  string `json:"reason"`
}

type notSignedInJSON struct {
	Error     string  `json:"error"`
	AgentType *string `json:"agentType"`
	Message   string  `json:"message"`
}

func toProjectCommandJSON(cmd commands.Command, projectID, repoName string, sessionKeys func(string) string) projectCommandJSON {
	sessions := make([]commands.AgentSessionRefJSON, len(cmd.AgentSessions))
	for i, s := range cmd.AgentSessions {
		sessions[i] = commands.AgentSessionRefJSON{
			SessionID:           s.SessionID,
			Source:              s.Source,
			RecordedAt:          formatInstant(s.RecordedAt),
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
		Status:          cmd.Status,
		Interactive:     cmd.Interactive,
		Kind:            cmd.Kind,
		LaunchedAt:      formatInstant(cmd.LaunchedAt),
		AgentSessions:   sessions,
		AgentSurface:    cmd.AgentSurface,
		SessionKey:      sk,
		CommitHash:      cmd.CommitHash,
		ShortCommitHash: commands.ShortCommitHash(cmd.CommitHash),
		ActionID:        cmd.ActionID,
		ExitCode:        cmd.ExitCode,
	}
	if cmd.FinishedAt != nil {
		out.FinishedAt = formatInstant(*cmd.FinishedAt)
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
	return projectAgentSessionNodeJSON{
		SessionID:           n.SessionID,
		FirstRecordedAt:     n.FirstRecordedAt,
		ForkedFromSessionID: n.ForkedFromSessionID,
		MessageCount:        n.MessageCount,
		NewestCommandID:     n.NewestCommandID,
		SessionKey:          sk,
		Subagents:           subs,
		Children:            children,
	}
}

func answerJSON(ans FrontDeskAnswer) frontDeskAnswerJSON {
	return frontDeskAnswerJSON{
		CommandID: ans.CommandID,
		SessionID: ans.SessionID,
		State:     ans.State,
		Text:      ans.Text,
		At:        ans.At,
	}
}

func writePromptOutcome(w http.ResponseWriter, outcome PromptOutcome, notRunningMsg, fullMsg string) {
	switch outcome.Kind {
	case PromptDelivered, PromptQueued:
		_ = httpapi.WriteJSON(w, http.StatusOK, promptedJSON{
			CommandID: outcome.CommandID,
			State:     outcome.State,
			Delivered: outcome.Kind == PromptDelivered,
			Queued:    outcome.Kind == PromptQueued,
			Position:  outcome.Position,
		})
	case PromptNoDesk:
		writeRefused(w, http.StatusConflict, notRunningMsg)
	case PromptFull:
		writeRefused(w, http.StatusTooManyRequests, fullMsg)
	}
}

func writeRefused(w http.ResponseWriter, status int, reason string) {
	_ = httpapi.WriteJSON(w, status, refusedJSON{Message: reason, Reason: reason})
}

func (a *ProjectsAPI) writeDomainError(w http.ResponseWriter, path string, err error) {
	var awaitErr *AwaitingSessionCredentialsError
	if errors.As(err, &awaitErr) {
		w.Header().Set("Retry-After", strconv.Itoa(SessionCredentialsRetryAfterSeconds))
		httpapi.WriteError(w, http.StatusServiceUnavailable, WaitingForSessionCredentialsMessage)
		return
	}
	var missErr *MissingSessionCredentialError
	if errors.As(err, &missErr) {
		a.logger.Warn("Refused a launch: no session credential", "key", missErr.Key)
		httpapi.WriteError(w, http.StatusServiceUnavailable, missErr.Error())
		return
	}
	var notSignedIn *codingagents.AgentNotSignedInError
	if errors.As(err, &notSignedIn) {
		var agentType *string
		if notSignedIn.Harness != "" {
			s := notSignedIn.Harness.String()
			agentType = &s
		}
		_ = httpapi.WriteJSON(w, http.StatusConflict, notSignedInJSON{
			Error:     "not-signed-in",
			AgentType: agentType,
			Message:   notSignedIn.Error(),
		})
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
	if errors.Is(err, commands.ErrCheckoutUnavailable) {
		httpapi.WriteError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	a.logger.Error("projects-daemon API failed", "path", path, "err", err)
	httpapi.WriteError(w, http.StatusInternalServerError, "Internal error")
}

// --- Request parsing helpers ---

func readJSONObject(r *http.Request) (map[string]any, error) {
	if r.Body == nil {
		return map[string]any{}, nil
	}
	limited := io.LimitReader(r.Body, httpapi.DefaultMaxBodyBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, errors.New("Could not read the request body")
	}
	if int64(len(data)) > httpapi.DefaultMaxBodyBytes {
		return nil, errors.New("Request body too large")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]any{}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, errors.New("Expected a JSON body")
	}
	return obj, nil
}

func parseAgentLaunchRequest(body map[string]any) (codingagents.AgentLaunchRequest, error) {
	var scope codingagents.AgentMcpScope
	if raw, _ := body["scope"].(string); strings.TrimSpace(raw) != "" {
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
	if raw, _ := body["surface"].(string); strings.TrimSpace(raw) != "" {
		s, err := codingagents.AgentSurfaceOf(raw)
		if err != nil {
			return codingagents.AgentLaunchRequest{}, err
		}
		surface = s
	}
	var mode codingagents.AgentLaunchMode
	if raw, _ := body["mode"].(string); strings.TrimSpace(raw) != "" {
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
	if raw, _ := body["agentType"].(string); strings.TrimSpace(raw) != "" {
		t, ok := codingagents.ParseAgentType(raw)
		if !ok {
			return codingagents.AgentLaunchRequest{}, commands.NewInvalidCommandRequestError("Invalid agentType: " + raw)
		}
		agentType = t
	}
	initialContext, _ := body["initialContext"].(string)
	resumeSessionID, _ := body["resumeSessionId"].(string)
	fork, _ := body["fork"].(bool)
	deliverTaskPrompt, _ := body["deliverTaskPrompt"].(bool)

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

func parseOptionalStatus(raw string) (commands.CommandStatus, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return commands.ParseCommandStatus(raw)
}

func parseOptionalSeverity(raw string) (commands.LogSeverity, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return commands.ParseLogSeverity(raw)
}

func parseOptionalChannel(raw string) (commands.LogChannel, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return commands.ParseLogChannel(raw)
}

func formatInstant(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
