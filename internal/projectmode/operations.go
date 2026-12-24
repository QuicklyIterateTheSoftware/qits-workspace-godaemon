package projectmode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

// The operations of docs/openapi.yml in project mode. ServeHTTP has made sure
// that what an operation needs is wired.

// refusals are an operation's answers for the statuses a refusal may have.
type refusals[A any] map[int]func(apigen.Error) A

// of is the answer of an operation that ended in err. A status the document
// does not have for the operation is a 500: it has to name it first.
func (rs refusals[A]) of(answer A, err error) (A, error) {
	if status := statusOf(err); rs[status] != nil {
		return rs[status](apigen.Error{Message: err.Error()}), nil
	}
	return answer, err
}

// statusOf is the status of err; 0 for one that is no refusal.
func statusOf(err error) int {
	var missing *MissingSessionCredentialError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &missing), errors.Is(err, commands.ErrCheckoutUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, commands.ErrCommandNotFound):
		return http.StatusNotFound
	case errors.Is(err, commands.ErrInvalidCommandRequest):
		return http.StatusBadRequest
	}
	return 0
}

// failed is the body of a 500.
func (a *ProjectsAPI) failed(r *http.Request, err error) any {
	a.logger.Error("projects-daemon API failed", "reason", daemonlog.Because(err, daemonlog.RequestFailed), "path", r.URL.Path, "err", err)
	return apigen.Error{Message: "Internal error"}
}

func badRequest(message string) error { return commands.NewInvalidCommandRequestError(message) }

// text is the member name of a body, "" for one that is no text.
func text(obj map[string]json.RawMessage, name string) string {
	var s string
	_ = json.Unmarshal(obj[name], &s)
	return s
}

// yes is the member name of a body, false for one that is no boolean.
func yes(obj map[string]json.RawMessage, name string) bool {
	var b bool
	_ = json.Unmarshal(obj[name], &b)
	return b
}

// unreadable is the refusal of a body.
func unreadable(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, httpapi.ErrNoObject), errors.Is(err, httpapi.ErrTooLarge):
		return badRequest(err.Error())
	}
	return badRequest("Could not read the request body")
}

func objectOf(read func(limit int64) (json.RawMessage, error)) (map[string]json.RawMessage, error) {
	obj, err := httpapi.Object(read)
	return obj, unreadable(err)
}

func optionalObjectOf(read func(limit int64) (*json.RawMessage, error)) (map[string]json.RawMessage, error) {
	obj, err := httpapi.OptionalObject(read)
	return obj, unreadable(err)
}

// --- commands ---

// project is what a command's answer says beside the command.
type project struct {
	id, repoName string
	sessionKeys  func(commandID string) string
}

func (a *ProjectsAPI) commandService() (*commands.CommandService, project) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.commands, project{a.projectContext.ProjectID(), a.projectContext.RepoName(), a.sessionKeys}
}

// launched is the answer of a command that just started: it has no session yet,
// so no key of one.
func (p project) launched(cmd commands.Command) projectCommandEnvelope {
	return projectCommandEnvelope{Command: toProjectCommandJSON(cmd, p.id, p.repoName, nil)}
}

func (p project) command(cmd commands.Command) projectCommandJSON {
	return toProjectCommandJSON(cmd, p.id, p.repoName, p.sessionKeys)
}

// filter reads a query parameter in any case and in the daemon's own words;
// a blank one filters nothing.
func filter[T ~string](given error, value interface{ String() string }, parse func(string) (T, error)) (T, error) {
	raw := value.String()
	var wrong *apicall.ParameterError
	if errors.As(given, &wrong) {
		raw = wrong.Value
	}
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	v, err := parse(raw)
	if err != nil {
		return "", badRequest(err.Error())
	}
	return v, nil
}

func (a *ProjectsAPI) ProjectListCommands(_ context.Context, call apigen.ProjectListCommandsCall) (none apigen.ProjectListCommandsAnswer, _ error) {
	service, project := a.commandService()
	given, wrong := call.Status()
	status, err := filter(wrong, given, commands.ParseCommandStatus)
	if err != nil {
		return refusals[apigen.ProjectListCommandsAnswer]{400: apigen.ProjectListCommands400}.of(none, err)
	}
	list := service.List(status)
	entries := make([]projectCommandEnvelope, len(list))
	for i, cmd := range list {
		entries[i] = projectCommandEnvelope{Command: project.command(cmd)}
	}
	return apigen.ProjectListCommands200(projectListCommandsResponse{Entries: entries}), nil
}

func (a *ProjectsAPI) LaunchCommand(_ context.Context, call apigen.LaunchCommandCall) (none apigen.LaunchCommandAnswer, _ error) {
	service, project := a.commandService()
	cmd, err := func() (commands.Command, error) {
		body, err := objectOf(call.Body)
		if err != nil {
			return commands.Command{}, err
		}
		actionID := text(body, "actionId")
		if strings.TrimSpace(actionID) == "" {
			return commands.Command{}, badRequest("actionId is required")
		}
		return service.Launch(actionID)
	}()
	if err != nil {
		return refusals[apigen.LaunchCommandAnswer]{400: apigen.LaunchCommand400, 503: apigen.LaunchCommand503}.of(none, err)
	}
	return apigen.LaunchCommand200(project.launched(cmd)), nil
}

func (a *ProjectsAPI) ListCommandActions(context.Context, apigen.ListCommandActionsCall) (apigen.ListCommandActionsAnswer, error) {
	service, _ := a.commandService()
	actions := service.AvailableActions()
	out := make([]projectActionJSON, len(actions))
	for i, act := range actions {
		out[i] = projectActionJSON{ID: act.ID, Name: act.Name, Interactive: act.Interactive}
	}
	return apigen.ListCommandActions200(projectListActionsResponse{Actions: out}), nil
}

func (a *ProjectsAPI) ProjectGetCommand(_ context.Context, call apigen.ProjectGetCommandCall) (none apigen.ProjectGetCommandAnswer, _ error) {
	service, project := a.commandService()
	cmd, err := service.Get(call.CommandID())
	if err != nil {
		return refusals[apigen.ProjectGetCommandAnswer]{404: apigen.ProjectGetCommand404}.of(none, err)
	}
	return apigen.ProjectGetCommand200(project.command(cmd)), nil
}

func (a *ProjectsAPI) ProjectGetCommandLog(_ context.Context, call apigen.ProjectGetCommandLogCall) (apigen.ProjectGetCommandLogAnswer, error) {
	service, _ := a.commandService()
	lines, err := func() ([]commands.CommandLogLine, error) {
		given, wrong := call.Severity()
		severity, err := filter(wrong, given, commands.ParseLogSeverity)
		if err != nil {
			return nil, err
		}
		from, wrong := call.Channel()
		channel, err := filter(wrong, from, commands.ParseLogChannel)
		if err != nil {
			return nil, err
		}
		return service.Log(call.CommandID(), severity, channel)
	}()
	return refusals[apigen.ProjectGetCommandLogAnswer]{400: apigen.ProjectGetCommandLog400, 404: apigen.ProjectGetCommandLog404}.of(
		apigen.ProjectGetCommandLog200(commands.ToCommandLogResponse(lines)), err)
}

func (a *ProjectsAPI) ProjectTerminateCommand(_ context.Context, call apigen.ProjectTerminateCommandCall) (none apigen.ProjectTerminateCommandAnswer, _ error) {
	service, project := a.commandService()
	cmd, err := service.Terminate(call.CommandID())
	if err != nil {
		return refusals[apigen.ProjectTerminateCommandAnswer]{404: apigen.ProjectTerminateCommand404}.of(none, err)
	}
	return apigen.ProjectTerminateCommand200(project.command(cmd)), nil
}

// --- the coding agents ---

func (a *ProjectsAPI) defaultAgent() codingagents.AgentType {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.agentDefaults == nil {
		return codingagents.AgentTypeClaude
	}
	return a.agentDefaults.DefaultAgentType()
}

func (a *ProjectsAPI) ListAvailableAgents(context.Context, apigen.ListAvailableAgentsCall) (apigen.ListAvailableAgentsAnswer, error) {
	a.mu.RLock()
	imageVersion, reportedBy, reports := a.imageVersion, a.reportedBy, a.agentCapabilities
	a.mu.RUnlock()
	return apigen.ListAvailableAgents200(codingagents.Available(a.defaultAgent(), imageVersion, reportedBy, reports)), nil
}

func (a *ProjectsAPI) LaunchAgent(_ context.Context, call apigen.LaunchAgentCall) (none apigen.LaunchAgentAnswer, _ error) {
	a.mu.RLock()
	launch, creds := a.agentLaunch, a.sessionCredentials
	a.mu.RUnlock()
	cmd, err := func() (commands.Command, error) {
		body, err := optionalObjectOf(call.Body)
		if err != nil {
			return commands.Command{}, err
		}
		req, err := parseAgentLaunchRequest(body)
		if err != nil {
			return commands.Command{}, badRequest(err.Error())
		}
		overlay, err := creds.OverlayFor(DeskAgentsKey, nil)
		if err != nil {
			return commands.Command{}, err
		}
		return launch.Launch(req.WithEnvironment(ScrubSecretOverlay(nil, overlay)))
	}()
	var awaiting *AwaitingSessionCredentialsError
	var missing *MissingSessionCredentialError
	var notSignedIn *codingagents.AgentNotSignedInError
	switch {
	case errors.As(err, &awaiting):
		return apigen.LaunchAgent503(apigen.Error{Message: WaitingForSessionCredentialsMessage}).
			With("Retry-After", strconv.Itoa(SessionCredentialsRetryAfterSeconds)), nil
	case errors.As(err, &missing):
		a.logger.Warn("Refused a launch: no session credential", "reason", daemonlog.NoCredential, "key", missing.Key)
	case errors.As(err, &notSignedIn):
		return apigen.LaunchAgent409(apigen.NotSignedIn{Error: apigen.NotSignedInErrorNotSignedIn,
			AgentType: enum.Of(apigen.ParseAgentType, notSignedIn.Harness), Message: notSignedIn.Error()}), nil
	}
	if err != nil {
		return refusals[apigen.LaunchAgentAnswer]{400: apigen.LaunchAgent400, 404: apigen.LaunchAgent404, 503: apigen.LaunchAgent503}.of(none, err)
	}
	_, project := a.commandService()
	return apigen.LaunchAgent200(project.launched(cmd)), nil
}

func (a *ProjectsAPI) OpenAgentSignIn(_ context.Context, call apigen.OpenAgentSignInCall) (none apigen.OpenAgentSignInAnswer, _ error) {
	a.mu.RLock()
	launch := a.agentLaunch
	a.mu.RUnlock()
	cmd, err := func() (commands.Command, error) {
		body, err := optionalObjectOf(call.Body)
		if err != nil {
			return commands.Command{}, err
		}
		agentType := a.defaultAgent()
		if requested := text(body, "agentType"); strings.TrimSpace(requested) != "" {
			parsed, ok := codingagents.ParseAgentType(requested)
			if !ok {
				return commands.Command{}, badRequest("Invalid agentType: " + requested)
			}
			agentType = parsed
		}
		return launch.LaunchLogin(agentType)
	}()
	if err != nil {
		return refusals[apigen.OpenAgentSignInAnswer]{400: apigen.OpenAgentSignIn400, 503: apigen.OpenAgentSignIn503}.of(none, err)
	}
	_, project := a.commandService()
	return apigen.OpenAgentSignIn200(project.launched(cmd)), nil
}

func (a *ProjectsAPI) ListAgentSessions(context.Context, apigen.ListAgentSessionsCall) (apigen.ListAgentSessionsAnswer, error) {
	a.mu.RLock()
	sessions, sessionKeys := a.agentSessions, a.sessionKeys
	a.mu.RUnlock()
	var tree []codingagents.AgentSessionNodeDTO
	if sessions != nil {
		tree = sessions.SessionTree()
	}
	nodes := make([]projectAgentSessionNodeJSON, len(tree))
	for i, n := range tree {
		nodes[i] = toProjectAgentSessionNode(n, sessionKeys)
	}
	return apigen.ListAgentSessions200(projectListAgentSessionsResponse{Sessions: nodes}), nil
}

// --- the front desk and the named agents ---

// refused says why twice: callers read either.
func refused(reason string) apigen.DeskRefusal {
	return apigen.DeskRefusal{Message: reason, Reason: reason}
}

func answerOf(ans FrontDeskAnswer) frontDeskAnswerJSON {
	return frontDeskAnswerJSON{CommandID: ans.CommandID, SessionID: ans.SessionID, State: ans.State, Text: ans.Text, At: handedOn(ans.At)}
}

// handedOn is a time as the session's files have it, null for none.
func handedOn(at *string) json.RawMessage {
	if at == nil {
		return nil
	}
	return enum.JSON(*at)
}

func promptedOf(outcome PromptOutcome) promptedJSON {
	out := promptedJSON{CommandID: outcome.CommandID, State: outcome.State, Delivered: outcome.Kind == PromptDelivered,
		Queued: outcome.Kind == PromptQueued, Position: nil}
	if outcome.Position != nil {
		position := int32(*outcome.Position)
		out.Position = &position
	}
	return out
}

// promptOf is the text of a prompt, or why there is none.
func promptOf(read func(limit int64) (json.RawMessage, error)) (prompt string, refusal string) {
	body, err := objectOf(read)
	if err != nil {
		return "", err.Error()
	}
	if prompt = text(body, "text"); strings.TrimSpace(prompt) == "" {
		return "", "text is required"
	}
	return prompt, ""
}

func (a *ProjectsAPI) inbox() *FrontDeskInbox {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.frontDeskInbox
}

func (a *ProjectsAPI) PromptFrontDesk(_ context.Context, call apigen.PromptFrontDeskCall) (apigen.PromptFrontDeskAnswer, error) {
	prompt, refusal := promptOf(call.Body)
	if refusal != "" {
		return apigen.PromptFrontDesk400(refused(refusal)), nil
	}
	switch outcome := a.inbox().Prompt(prompt); outcome.Kind {
	case PromptNoDesk:
		return apigen.PromptFrontDesk409(refused("The front desk is not running")), nil
	case PromptFull:
		return apigen.PromptFrontDesk429(refused("The front desk inbox is full (" + strconv.Itoa(FrontDeskInboxCapacity) + " turns)")), nil
	default:
		return apigen.PromptFrontDesk200(promptedOf(outcome)), nil
	}
}

func (a *ProjectsAPI) GetFrontDeskLastAnswer(context.Context, apigen.GetFrontDeskLastAnswerCall) (apigen.GetFrontDeskLastAnswerAnswer, error) {
	ans, ok := a.inbox().LastAnswer()
	if !ok {
		return apigen.GetFrontDeskLastAnswer404(refused("No front desk is kept")), nil
	}
	return apigen.GetFrontDeskLastAnswer200(answerOf(ans)), nil
}

func (a *ProjectsAPI) GetFrontDeskTurn(_ context.Context, call apigen.GetFrontDeskTurnCall) (apigen.GetFrontDeskTurnAnswer, error) {
	body, err := objectOf(call.Body)
	if err != nil {
		return apigen.GetFrontDeskTurn400(refused(err.Error())), nil
	}
	marker := text(body, "marker")
	if strings.TrimSpace(marker) == "" {
		return apigen.GetFrontDeskTurn400(refused("marker is required")), nil
	}
	turn, ok := a.inbox().Turn(marker, text(body, "commandId"))
	if !ok {
		return apigen.GetFrontDeskTurn404(refused("No front desk is kept")), nil
	}
	return apigen.GetFrontDeskTurn200(turnJSON{CommandID: turn.CommandID, KeptCommandID: turn.KeptCommandID, TakenAt: handedOn(turn.TakenAt),
		Queued: turn.Queued, LastPromptAt: handedOn(turn.LastPromptAt), IdleSince: handedOn(turn.IdleSince)}), nil
}

func (a *ProjectsAPI) SubmitFrontDesk(context.Context, apigen.SubmitFrontDeskCall) (apigen.SubmitFrontDeskAnswer, error) {
	sub := a.inbox().Submit()
	if sub.CommandID == nil {
		return apigen.SubmitFrontDesk409(refused("The front desk is not running")), nil
	}
	return apigen.SubmitFrontDesk200(submitJSON{CommandID: sub.CommandID, Submitted: sub.Submitted}), nil
}

func (a *ProjectsAPI) host() *NamedAgentHost {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.namedAgents
}

func (a *ProjectsAPI) ListNamedAgents(context.Context, apigen.ListNamedAgentsCall) (apigen.ListNamedAgentsAnswer, error) {
	agents := a.host().Agents()
	items := make([]namedAgentJSON, len(agents))
	for i, ag := range agents {
		items[i] = namedAgentJSON{Name: ag.Name, Key: ag.Key, Surface: ag.Surface, State: ag.State, CommandID: ag.CommandID, SessionID: ag.SessionID}
	}
	return apigen.ListNamedAgents200(namedAgentsResponseJSON{Agents: items}), nil
}

func (a *ProjectsAPI) PromptNamedAgent(_ context.Context, call apigen.PromptNamedAgentCall) (apigen.PromptNamedAgentAnswer, error) {
	name := call.Name()
	if !ValidNamedAgentName(name) {
		return apigen.PromptNamedAgent400(refused("Not a named agent's name: " + name)), nil
	}
	prompt, refusal := promptOf(call.Body)
	if refusal != "" {
		return apigen.PromptNamedAgent400(refused(refusal)), nil
	}
	outcome, ok := a.host().Prompt(name, prompt)
	switch {
	case !ok:
		return apigen.PromptNamedAgent404(refused("No named agent '" + name + "'")), nil
	case outcome.Kind == PromptNoDesk:
		return apigen.PromptNamedAgent409(refused("The named agent '" + name + "' is not running")), nil
	case outcome.Kind == PromptFull:
		return apigen.PromptNamedAgent429(refused("The named agent '" + name + "' inbox is full (" + strconv.Itoa(FrontDeskInboxCapacity) + " turns)")), nil
	}
	return apigen.PromptNamedAgent200(promptedOf(outcome)), nil
}

func (a *ProjectsAPI) GetNamedAgentLastAnswer(_ context.Context, call apigen.GetNamedAgentLastAnswerCall) (apigen.GetNamedAgentLastAnswerAnswer, error) {
	name := call.Name()
	if !ValidNamedAgentName(name) {
		return apigen.GetNamedAgentLastAnswer400(refused("Not a named agent's name: " + name)), nil
	}
	ans, ok := a.host().LastAnswer(name)
	if !ok {
		return apigen.GetNamedAgentLastAnswer404(refused("No named agent '" + name + "'")), nil
	}
	return apigen.GetNamedAgentLastAnswer200(answerOf(ans)), nil
}
