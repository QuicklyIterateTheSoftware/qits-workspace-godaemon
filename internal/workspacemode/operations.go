package workspacemode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

// The operations of docs/openapi.yml in workspace mode. ServeHTTP has made
// sure that what an operation needs is wired.

// refusals are an operation's answers for the statuses a refusal may have.
type refusals[A any] map[int]func(apigen.Error) A

// of is the answer of an operation that ended in err. A status the document
// does not have for the operation is a 500: it has to name it first.
func (rs refusals[A]) of(answer A, err error) (A, error) {
	if status, body := refusalOf(err); rs[status] != nil {
		return rs[status](body), nil
	}
	return answer, err
}

// refusalOf is the status and the body of err; 0 for one that is no refusal.
func refusalOf(err error) (int, apigen.Error) {
	var worktree *AgentWorktreeError
	var unknown *UnknownAgentError
	var file *files.Error
	var memory *MemoryFileError
	var terms *codingagents.AgyTermsError
	switch {
	case err == nil:
		return 0, apigen.Error{Message: ""}
	case errors.Is(err, errNoFiles):
		return http.StatusNotFound, apigen.Error{Code: CodeNoSuchAgent, Message: err.Error()}
	case errors.Is(err, ErrAgentImageNotFound), errors.Is(err, ErrAgentImageHTMLNotFound), errors.Is(err, ErrAgentImagePitchNotFound):
		return http.StatusNotFound, apigen.Error{Message: err.Error()}
	case errors.Is(err, ErrAgentImagePitchLimitReached):
		return http.StatusConflict, apigen.Error{Message: err.Error()}
	case errors.Is(err, ErrInvalidPitchHTML):
		return http.StatusBadRequest, apigen.Error{Message: err.Error()}
	case errors.Is(err, httpapi.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, apigen.Error{Message: err.Error()}
	case errors.As(err, &worktree):
		return worktree.Status, apigen.Error{Message: worktree.Message}
	case errors.As(err, &terms):
		return http.StatusConflict, apigen.Error{Message: terms.Error()}
	case errors.As(err, &unknown):
		return http.StatusNotFound, apigen.Error{Code: unknown.Code(), Message: unknown.Error()}
	case errors.As(err, &file):
		return file.Status(), apigen.Error{Message: file.Error()}
	case errors.As(err, &memory):
		return memory.Status, apigen.Error{Code: memory.Code, Message: memory.Message}
	case errors.Is(err, commands.ErrCommandNotFound):
		return http.StatusNotFound, apigen.Error{Message: err.Error()}
	case errors.Is(err, commands.ErrInvalidCommandRequest):
		return http.StatusBadRequest, apigen.Error{Message: err.Error()}
	}
	return 0, apigen.Error{Message: ""}
}

// conflictOf is the body of a 409 that names itself in error; nil for any
// other error.
func conflictOf(err error) any {
	var notSignedIn *codingagents.AgentNotSignedInError
	var missing *SessionMissingError
	var offset *OffsetMismatchError
	switch {
	case errors.As(err, &notSignedIn):
		return notSignedInOf(notSignedIn)
	case errors.As(err, &missing):
		return apigen.SessionMissing{Error: apigen.SessionMissingErrorSessionMissing, SessionID: missing.SessionID, Message: missing.Error()}
	case errors.As(err, &offset):
		return apigen.OffsetMismatch{Error: apigen.OffsetMismatchErrorOffsetMismatch, Size: offset.Size, Message: offset.Error()}
	}
	return nil
}

func notSignedInOf(err *codingagents.AgentNotSignedInError) apigen.NotSignedIn {
	return apigen.NotSignedIn{Error: apigen.NotSignedInErrorNotSignedIn, AgentType: err.Harness, Message: err.Error()}
}

// said is an Error where a 409 has several bodies.
func said[A any](answer func(json.RawMessage) A) func(apigen.Error) A {
	return func(e apigen.Error) A { return answer(enum.JSON(e)) }
}

// failed is the body of a 500.
func (a *WorkspaceAPI) failed(r *http.Request, err error) any {
	a.logger.Error("workspace-daemon API failed", "reason", daemonlog.Because(err, daemonlog.RequestFailed), "path", r.URL.Path, "err", err)
	return apigen.Error{Message: "Internal error"}
}

func badRequest(message string) error { return commands.NewInvalidCommandRequestError(message) }

// objectOf are the members of a call's body, none of them checked.
func objectOf(read func(limit int64) (json.RawMessage, error)) (map[string]json.RawMessage, error) {
	obj, err := httpapi.Object(read)
	return obj, unreadable(err)
}

func unreadable(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, httpapi.ErrNoObject):
		return badRequest(err.Error())
	}
	return badRequest("Could not read the request body")
}

// --- commands ---

func (a *WorkspaceAPI) commandService() (*commands.CommandService, string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.workspaceContext == nil {
		return a.commands, ""
	}
	return a.commands, a.workspaceContext.WorkspaceID()
}

// filter reads a query parameter in any case and in the daemon's own words;
// a blank one filters nothing.
func filter[T any](given error, value interface{ String() string }, parse func(string) (T, error)) (none T, _ error) {
	raw := value.String()
	var wrong *apicall.ParameterError
	if errors.As(given, &wrong) {
		raw = wrong.Value
	}
	if isJavaBlank(raw) {
		return none, nil
	}
	v, err := parse(raw)
	if err != nil {
		return none, badRequest(err.Error())
	}
	return v, nil
}

func (a *WorkspaceAPI) ListCommands(_ context.Context, call apigen.ListCommandsCall) (none apigen.ListCommandsAnswer, _ error) {
	service, workspaceID := a.commandService()
	given, wrong := call.Status()
	status, err := filter(wrong, given, commands.ParseCommandStatus)
	if err != nil {
		return refusals[apigen.ListCommandsAnswer]{400: apigen.ListCommands400}.of(none, err)
	}
	return apigen.ListCommands200(commands.ToListCommandsResponse(service.List(status), workspaceID)), nil
}

func (a *WorkspaceAPI) GetCommand(_ context.Context, call apigen.GetCommandCall) (none apigen.GetCommandAnswer, _ error) {
	service, workspaceID := a.commandService()
	cmd, err := service.Get(call.CommandID())
	if err != nil {
		return refusals[apigen.GetCommandAnswer]{404: apigen.GetCommand404}.of(none, err)
	}
	return apigen.GetCommand200(cmd.ToJSON(workspaceID)), nil
}

func (a *WorkspaceAPI) GetCommandLog(_ context.Context, call apigen.GetCommandLogCall) (apigen.GetCommandLogAnswer, error) {
	service, _ := a.commandService()
	page, err := func() (none commands.LogPage, _ error) {
		given, wrong := call.Severity()
		severity, err := filter(wrong, given, commands.ParseLogSeverity)
		if err != nil {
			return none, err
		}
		from, wrong := call.Channel()
		channel, err := filter(wrong, from, commands.ParseLogChannel)
		if err != nil {
			return none, err
		}
		cursor := call.Cursor()
		if isJavaBlank(cursor) {
			cursor = ""
		}
		return service.Log(call.CommandID(), commands.LogQuery{Severity: severity, Channel: channel, Cursor: cursor})
	}()
	return refusals[apigen.GetCommandLogAnswer]{400: apigen.GetCommandLog400, 404: apigen.GetCommandLog404}.of(
		apigen.GetCommandLog200(commands.ToCommandLogResponse(page)), err)
}

func (a *WorkspaceAPI) TerminateCommand(_ context.Context, call apigen.TerminateCommandCall) (none apigen.TerminateCommandAnswer, _ error) {
	service, workspaceID := a.commandService()
	cmd, err := service.Terminate(call.CommandID())
	if err != nil {
		return refusals[apigen.TerminateCommandAnswer]{404: apigen.TerminateCommand404}.of(none, err)
	}
	return apigen.TerminateCommand200(cmd.ToJSON(workspaceID)), nil
}

// --- the coding agents ---

func (a *WorkspaceAPI) OpenSignInTerminal(_ context.Context, call apigen.OpenSignInTerminalCall) (none apigen.OpenSignInTerminalAnswer, _ error) {
	a.mu.RLock()
	launch, defaults := a.agentLaunch, a.agentDefaults
	a.mu.RUnlock()
	_, workspaceID := a.commandService()
	cmd, err := func() (commands.Command, error) {
		obj, err := httpapi.OptionalObject(call.Body)
		if err != nil {
			return commands.Command{}, unreadable(err)
		}
		var requested apigen.AgentType
		if raw, ok := objString(obj, "agentType"); ok && !isJavaBlank(raw) {
			parsed, valid := codingagents.ParseAgentType(raw)
			if !valid {
				return commands.Command{}, badRequest("Invalid agentType: " + raw)
			}
			requested = parsed
		}
		return launch.LaunchLogin(defaults.Resolve(requested))
	}()
	if err != nil {
		return refusals[apigen.OpenSignInTerminalAnswer]{400: apigen.OpenSignInTerminal400}.of(none, err)
	}
	return apigen.OpenSignInTerminal200(commands.ToCommandResponse(cmd, workspaceID)), nil
}

func (a *WorkspaceAPI) AvailableAgents(context.Context, apigen.AvailableAgentsCall) (apigen.AvailableAgentsAnswer, error) {
	a.mu.RLock()
	defaults, imageVersion, reports := a.agentDefaults, a.imageVersion, a.harnessCapabilities
	a.mu.RUnlock()
	return apigen.AvailableAgents200(codingagents.Available(defaults.DefaultAgentType(), imageVersion, reportedByName, reports())), nil
}

func (a *WorkspaceAPI) AgentSessions(context.Context, apigen.AgentSessionsCall) (apigen.AgentSessionsAnswer, error) {
	a.mu.RLock()
	sessions := a.agentSessions
	a.mu.RUnlock()
	tree := sessions.SessionTree()
	if tree == nil {
		tree = []codingagents.AgentSessionNodeDTO{}
	}
	return apigen.AgentSessions200(codingagents.ListAgentSessionsResponse{Sessions: tree}), nil
}

func pluginList(list []codingagents.InstalledPluginDTO) codingagents.ListPluginsResponse {
	if list == nil {
		list = []codingagents.InstalledPluginDTO{}
	}
	return codingagents.ListPluginsResponse{Installed: list}
}

func (a *WorkspaceAPI) ListPlugins(context.Context, apigen.ListPluginsCall) (apigen.ListPluginsAnswer, error) {
	a.mu.RLock()
	plugins := a.agentPlugins
	a.mu.RUnlock()
	list, err := plugins.ListInstalled()
	return refusals[apigen.ListPluginsAnswer]{400: apigen.ListPlugins400}.of(apigen.ListPlugins200(pluginList(list)), err)
}

func (a *WorkspaceAPI) InstallPlugin(_ context.Context, call apigen.InstallPluginCall) (apigen.InstallPluginAnswer, error) {
	a.mu.RLock()
	plugins := a.agentPlugins
	a.mu.RUnlock()
	list, err := plugins.Install(call.PluginID())
	return refusals[apigen.InstallPluginAnswer]{400: apigen.InstallPlugin400, 404: apigen.InstallPlugin404}.of(
		apigen.InstallPlugin200(pluginList(list)), err)
}

func (a *WorkspaceAPI) RefinePrompt(_ context.Context, call apigen.RefinePromptCall) (apigen.RefinePromptAnswer, error) {
	a.mu.RLock()
	refinement := a.promptRefinement
	a.mu.RUnlock()
	prompt, err := func() (string, error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return "", err
		}
		transcript, _ := objString(obj, "transcript")
		preamble, _ := objString(obj, "preamble")
		return refinement.Refine(transcript, preamble)
	}()
	return refusals[apigen.RefinePromptAnswer]{400: apigen.RefinePrompt400}.of(
		apigen.RefinePrompt200(codingagents.RefinePromptResponse{Prompt: prompt}), err)
}

// --- the agents' worktrees ---

func (a *WorkspaceAPI) runtime() *AgentRuntime {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.agents
}

func (a *WorkspaceAPI) ListAgentWorktrees(context.Context, apigen.ListAgentWorktreesCall) (apigen.ListAgentWorktreesAnswer, error) {
	views := a.runtime().List()
	out := make([]agentWorktreeJSON, len(views))
	for i, v := range views {
		out[i] = toAgentWorktreeJSON(v)
	}
	return apigen.ListAgentWorktrees200(out), nil
}

func (a *WorkspaceAPI) StartAgentWorktree(_ context.Context, call apigen.StartAgentWorktreeCall) (apigen.StartAgentWorktreeAnswer, error) {
	started, err := func() (AgentStarted, error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return AgentStarted{}, err
		}
		req, err := parseStartRequest(obj)
		if err != nil {
			return AgentStarted{}, err
		}
		return a.runtime().Start(req)
	}()
	if conflict := conflictOf(err); conflict != nil {
		return apigen.StartAgentWorktree409(enum.JSON(conflict)), nil
	}
	return refusals[apigen.StartAgentWorktreeAnswer]{400: apigen.StartAgentWorktree400, 404: apigen.StartAgentWorktree404, 409: said(apigen.StartAgentWorktree409),
		503: apigen.StartAgentWorktree503}.of(apigen.StartAgentWorktree200(agentWorktreeStartedJSON{AgentID: started.AgentID,
		Path: started.Path, CommandID: started.CommandID, Launched: started.Launched, Resumed: started.Resumed, SessionID: started.SessionID,
		InstructionState: enum.Of(apigen.ParseAgentMessageState, started.InstructionState), Missing: toMissingProjectsJSON(started.Missing)}), err)
}

func toMissingProjectsJSON(in []MissingProjectWorktree) []apigen.AgentProjectWorktreeMissing {
	if len(in) == 0 {
		return nil
	}
	out := make([]apigen.AgentProjectWorktreeMissing, len(in))
	for i, m := range in {
		out[i] = apigen.AgentProjectWorktreeMissing{ProjectSlug: m.Slug, Code: m.Code, Reason: m.Reason}
	}
	return out
}

func (a *WorkspaceAPI) GetAgentWorktree(_ context.Context, call apigen.GetAgentWorktreeCall) (apigen.GetAgentWorktreeAnswer, error) {
	v, err := a.runtime().View(call.AgentID())
	return refusals[apigen.GetAgentWorktreeAnswer]{404: apigen.GetAgentWorktree404}.of(apigen.GetAgentWorktree200(toAgentWorktreeJSON(v)), err)
}

func (a *WorkspaceAPI) RemoveAgentWorktree(_ context.Context, call apigen.RemoveAgentWorktreeCall) (none apigen.RemoveAgentWorktreeAnswer, _ error) {
	force, wrong := call.Force()
	whole, unread := call.Whole()
	if unread != nil {
		whole = nil // as if it was not there
	}
	refused, err := a.runtime().Remove(call.AgentID(), wrong == nil && force != nil && *force, whole) // only the word true forces
	switch {
	case err != nil:
		return refusals[apigen.RemoveAgentWorktreeAnswer]{404: apigen.RemoveAgentWorktree404}.of(none, err)
	case refused != nil:
		return apigen.RemoveAgentWorktree409(toCleanupCheckJSON(*refused)), nil
	}
	a.mu.Lock()
	delete(a.agentFiles, call.AgentID())
	a.mu.Unlock()
	return apigen.RemoveAgentWorktree200(apigen.AgentRemoved{AgentID: call.AgentID(), Removed: true}), nil
}

func (a *WorkspaceAPI) YieldAgent(_ context.Context, call apigen.YieldAgentCall) (apigen.YieldAgentAnswer, error) {
	yielded, err := a.runtime().Yield(call.AgentID())
	return refusals[apigen.YieldAgentAnswer]{404: apigen.YieldAgent404}.of(
		apigen.YieldAgent200(apigen.AgentYielded{AgentID: call.AgentID(), Yielded: yielded}), err)
}

func (a *WorkspaceAPI) YieldIdleAgent(_ context.Context, call apigen.YieldIdleAgentCall) (apigen.YieldIdleAgentAnswer, error) {
	var waits apigen.AgentNotAtRestReason
	yielded, err := func() (yielded bool, err error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return false, err
		}
		sessionID, _ := objString(obj, "sessionId")
		if isJavaBlank(sessionID) {
			return false, badRequest("sessionId is required")
		}
		yielded, waits, err = a.runtime().YieldIdle(call.AgentID(), sessionID)
		return yielded, err
	}()
	if err == nil && !waits.IsZero() {
		return apigen.YieldIdleAgent409(apigen.AgentNotAtRest{Reason: waits}), nil
	}
	return refusals[apigen.YieldIdleAgentAnswer]{400: apigen.YieldIdleAgent400, 404: apigen.YieldIdleAgent404, 503: apigen.YieldIdleAgent503}.of(
		apigen.YieldIdleAgent200(apigen.AgentYielded{AgentID: call.AgentID(), Yielded: yielded}), err)
}

func (a *WorkspaceAPI) InterruptAgent(_ context.Context, call apigen.InterruptAgentCall) (none apigen.InterruptAgentAnswer, _ error) {
	outcome, err := a.runtime().Interrupt(call.AgentID())
	if err != nil {
		return refusals[apigen.InterruptAgentAnswer]{404: apigen.InterruptAgent404}.of(none, err)
	}
	switch outcome {
	case InterruptOutcomeNoHarness:
		return apigen.InterruptAgent409(interruptErrorJSON{Error: "The agent has no running harness."}), nil
	case InterruptOutcomeNotTerminal:
		return apigen.InterruptAgent409(interruptErrorJSON{Error: "This harness cannot be interrupted."}), nil
	case InterruptOutcomeNotStarted:
		return apigen.InterruptAgent409(interruptErrorJSON{Error: "The harness has not started yet."}), nil
	}
	return apigen.InterruptAgent200(apigen.AgentInterrupted{AgentID: call.AgentID(), Interrupted: true}), nil
}

func (a *WorkspaceAPI) DeliverAgentTurn(_ context.Context, call apigen.DeliverAgentTurnCall) (none apigen.DeliverAgentTurnAnswer, _ error) {
	res, err := func() (AgentTurnResult, error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return AgentTurnResult{}, err
		}
		text, _ := objString(obj, "text")
		if isJavaBlank(text) {
			return AgentTurnResult{}, badRequest("text is required")
		}
		messageID, ok := objNullableString(obj, "messageId")
		if !ok {
			return AgentTurnResult{}, badRequest("messageId must be a string")
		}
		if id := V(messageID); !isJavaBlank(id) {
			if string(obj["goal"]) == "true" {
				return a.runtime().SayGoal(call.AgentID(), id, text)
			}
			return a.runtime().Say(call.AgentID(), id, text)
		}
		return a.runtime().Turn(call.AgentID(), text)
	}()
	var notSignedIn *codingagents.AgentNotSignedInError
	if errors.As(err, &notSignedIn) {
		return apigen.DeliverAgentTurn409(notSignedInOf(notSignedIn)), nil
	}
	if err != nil {
		return refusals[apigen.DeliverAgentTurnAnswer]{400: apigen.DeliverAgentTurn400, 404: apigen.DeliverAgentTurn404,
			503: apigen.DeliverAgentTurn503}.of(none, err)
	}
	out := apigen.AgentTurnResult{Delivered: res.Delivered, Restarted: res.Restarted, CommandID: res.CommandID,
		State: enum.Of(apigen.ParseAgentMessageState, res.State), TakenAt: enum.Text(res.TakenAt),
		Reason: enum.Of(apigen.ParseAgentTurnResultReason, res.Reason), Kind: enum.Of(apigen.ParseCommandKind, res.Kind)}
	if res.Held {
		out.Held = &res.Held
	}
	if res.Dropped {
		out.Dropped = &res.Dropped
	}
	return apigen.DeliverAgentTurn200(out), nil
}

func (a *WorkspaceAPI) SetAgentEntity(_ context.Context, call apigen.SetAgentEntityCall) (apigen.SetAgentEntityAnswer, error) {
	out, err := func() (none apigen.AgentEntityResult, _ error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return none, err
		}
		blocked, ok := objRequiredBool(obj, "blocked")
		if !ok {
			return none, badRequest("blocked is required and must be a boolean")
		}
		title, ok := objNullableString(obj, "title")
		if !ok {
			return none, badRequest("title must be a string or null")
		}
		status, ok := objNullableString(obj, "status")
		if !ok {
			return none, badRequest("status must be a string or null")
		}
		blockSource, ok := objNullableString(obj, "blockSource")
		if !ok {
			return none, badRequest("blockSource must be a string or null")
		}
		renamed, err := a.runtime().SetEntity(call.AgentID(), codingagents.EntityFacts{Title: V(title), Status: V(status),
			Blocked: blocked, BlockSource: V(blockSource)})
		return apigen.AgentEntityResult{Title: title, Status: status, Blocked: blocked, BlockSource: blockSource, Renamed: int64(renamed)}, err
	}()
	return refusals[apigen.SetAgentEntityAnswer]{400: apigen.SetAgentEntity400, 404: apigen.SetAgentEntity404}.of(apigen.SetAgentEntity200(out), err)
}

func (a *WorkspaceAPI) SetAgentBlocked(_ context.Context, call apigen.SetAgentBlockedCall) (apigen.SetAgentBlockedAnswer, error) {
	out, err := func() (none apigen.AgentBlockedResult, _ error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return none, err
		}
		blocked, ok := objRequiredBool(obj, "blocked")
		if !ok {
			return none, badRequest("blocked is required and must be a boolean")
		}
		blockSource, ok := objNullableString(obj, "blockSource")
		if !ok {
			return none, badRequest("blockSource must be a string or null")
		}
		renamed, err := a.runtime().SetBlocked(call.AgentID(), blocked, V(blockSource))
		return apigen.AgentBlockedResult{Blocked: blocked, Renamed: int64(renamed)}, err
	}()
	return refusals[apigen.SetAgentBlockedAnswer]{400: apigen.SetAgentBlocked400, 404: apigen.SetAgentBlocked404}.of(apigen.SetAgentBlocked200(out), err)
}

func (a *WorkspaceAPI) ClearAgentGoal(_ context.Context, call apigen.ClearAgentGoalCall) (apigen.ClearAgentGoalAnswer, error) {
	state, err := func() (none apigen.AgentGoalState, _ error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return none, err
		}
		text, ok := objRequiredString(obj, "text")
		if !ok || isJavaBlank(text) {
			return none, badRequest("text is required and must be a string")
		}
		return a.runtime().ClearGoal(call.AgentID(), text)
	}()
	return refusals[apigen.ClearAgentGoalAnswer]{400: apigen.ClearAgentGoal400, 404: apigen.ClearAgentGoal404}.of(
		apigen.ClearAgentGoal200(apigen.AgentGoalCleared{State: state}), err)
}

func (a *WorkspaceAPI) SetAgentSessionName(_ context.Context, call apigen.SetAgentSessionNameCall) (apigen.SetAgentSessionNameAnswer, error) {
	kept, err := func() (string, error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return "", err
		}
		name, ok := objRequiredString(obj, "name")
		if !ok {
			return "", badRequest("name is required and must be a string")
		}
		return a.runtime().SetSessionName(call.AgentID(), name)
	}()
	return refusals[apigen.SetAgentSessionNameAnswer]{400: apigen.SetAgentSessionName400, 404: apigen.SetAgentSessionName404,
		409: apigen.SetAgentSessionName409}.of(apigen.SetAgentSessionName200(apigen.AgentSessionName{Name: kept}), err)
}

func (a *WorkspaceAPI) SetAgentProjects(_ context.Context, call apigen.SetAgentProjectsCall) (apigen.SetAgentProjectsAnswer, error) {
	out := apigen.AgentProjectWorktrees{Worktrees: []apigen.AgentProjectWorktree{}}
	err := func() error {
		obj, err := objectOf(call.Body)
		if err != nil {
			return err
		}
		projects, ok := objStrings(obj, "projects")
		if !ok || projects == nil {
			return badRequest("projects is required and must be a list of strings")
		}
		worktrees, missing, err := a.runtime().AddProjects(call.AgentID(), projects)
		for _, w := range worktrees {
			out.Worktrees = append(out.Worktrees, apigen.AgentProjectWorktree{ProjectSlug: w.Slug, Directory: w.Directory})
		}
		out.Missing = toMissingProjectsJSON(missing)
		return err
	}()
	return refusals[apigen.SetAgentProjectsAnswer]{400: apigen.SetAgentProjects400, 404: apigen.SetAgentProjects404}.of(
		apigen.SetAgentProjects200(out), err)
}

func (a *WorkspaceAPI) AgentCleanupCheck(_ context.Context, call apigen.AgentCleanupCheckCall) (apigen.AgentCleanupCheckAnswer, error) {
	whole, unread := call.Whole()
	if unread != nil {
		whole = nil // as if it was not there
	}
	check, err := a.runtime().CleanupCheck(call.AgentID(), whole)
	return refusals[apigen.AgentCleanupCheckAnswer]{404: apigen.AgentCleanupCheck404}.of(apigen.AgentCleanupCheck200(toCleanupCheckJSON(check)), err)
}

func (a *WorkspaceAPI) RestoreAgentSessionFile(_ context.Context, call apigen.RestoreAgentSessionFileCall) (apigen.RestoreAgentSessionFileAnswer, error) {
	out, err := func() (none apigen.SessionFileWritten, _ error) {
		obj, err := objectOf(call.Body)
		if err != nil {
			return none, err
		}
		sessionID, okS := objRequiredString(obj, "sessionId")
		file, okF := objRequiredString(obj, "file")
		offset, okO := objRequiredInt64(obj, "offset")
		data, okD := objRequiredString(obj, "data")
		last, okL := objOptionalBool(obj, "last")
		if !okS || !okF || !okO || !okD || !okL {
			return none, badRequest("sessionId, file and data must be strings, offset a number and last a boolean")
		}
		written, err := a.runtime().RestoreSessionFile(call.AgentID(), sessionID, file, offset, data, last)
		return apigen.SessionFileWritten{AgentID: call.AgentID(), SessionID: sessionID, File: file, Size: written.Size, Restored: written.Restored}, err
	}()
	if conflict := conflictOf(err); conflict != nil {
		return apigen.RestoreAgentSessionFile409(enum.JSON(conflict)), nil
	}
	return refusals[apigen.RestoreAgentSessionFileAnswer]{400: apigen.RestoreAgentSessionFile400, 404: apigen.RestoreAgentSessionFile404,
		409: said(apigen.RestoreAgentSessionFile409)}.of(apigen.RestoreAgentSessionFile200(out), err)
}

// ListAgentImages lists the stored images of the agent, newest first.
func (a *WorkspaceAPI) ListAgentImages(_ context.Context, call apigen.ListAgentImagesCall) (apigen.ListAgentImagesAnswer, error) {
	items, err := a.runtime().ListImages(call.AgentID())
	if err != nil {
		return refusals[apigen.ListAgentImagesAnswer]{404: apigen.ListAgentImages404}.of(apigen.ListAgentImagesAnswer{}, err)
	}
	entries := make([]apigen.AgentImageEntry, len(items))
	for i, m := range items {
		entry := apigen.AgentImageEntry{
			ID:          m.ID,
			Filename:    m.Filename,
			ContentType: m.ContentType,
			Size:        m.Size,
			CreatedAt:   m.CreatedAt,
			Path:        m.Path,
		}
		if m.Width > 0 {
			w := int64(m.Width)
			entry.Width = &w
		}
		if m.Height > 0 {
			h := int64(m.Height)
			entry.Height = &h
		}
		if m.HasHTML {
			hasHTML := true
			entry.HasHtml = &hasHTML
			entry.HtmlPath = m.HTMLPath
		}
		if m.CSSWidth > 0 {
			cw := int64(m.CSSWidth)
			entry.CssWidth = &cw
		}
		if m.CSSHeight > 0 {
			ch := int64(m.CSSHeight)
			entry.CssHeight = &ch
		}
		if m.BackdropColor != "" {
			entry.BackdropColor = m.BackdropColor
		}
		if m.ColorScheme != "" {
			if cs, err := apigen.ParseAgentImageEntryColorScheme(m.ColorScheme); err == nil {
				entry.ColorScheme = cs
			}
		}
		if len(m.Pitches) > 0 {
			pitches := make([]apigen.AgentImagePitchEntry, len(m.Pitches))
			for j, p := range m.Pitches {
				pitches[j] = toAgentImagePitchEntry(p)
			}
			entry.Pitches = pitches
			latestVer := int64(m.LatestPitchVersion)
			entry.LatestPitchVersion = &latestVer
			entry.LatestPitchAt = m.LatestPitchAt
		}
		entries[i] = entry
	}
	return apigen.ListAgentImages200(apigen.AgentImageList{Images: entries}), nil
}

func toAgentImagePitchEntry(p AgentImagePitchMeta) apigen.AgentImagePitchEntry {
	entry := apigen.AgentImagePitchEntry{
		Version:   int64(p.Version),
		Note:      p.Note,
		HasHtml:   p.HasHTML,
		ImageSize: p.ImageSize,
		CreatedAt: p.CreatedAt,
		ImagePath: p.ImagePath,
		HtmlPath:  p.HTMLPath,
	}
	if p.Width > 0 {
		w := int64(p.Width)
		entry.Width = &w
	}
	if p.Height > 0 {
		h := int64(p.Height)
		entry.Height = &h
	}
	if p.HasHTML {
		hb := p.HTMLBytes
		entry.HtmlBytes = &hb
	}
	return entry
}

func pitchBodyObject(read func(limit int64) (json.RawMessage, error), limit int64) (map[string]json.RawMessage, error) {
	obj, err := httpapi.Object(func(int64) (json.RawMessage, error) { return read(limit) })
	if errors.Is(err, httpapi.ErrTooLarge) {
		return nil, httpapi.ErrTooLarge
	}
	return obj, unreadable(err)
}

func objOptionalPositiveInt(obj map[string]json.RawMessage, key string) (int, bool) {
	raw, ok := obj[key]
	if !ok || isRawNull(raw) {
		return 0, true
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, false
	}
	if n <= 0 || n > 1<<20 {
		return 0, false
	}
	return int(n), true
}

// PutAgentImageHtml stores redacted scriptless capture HTML and metadata for an existing image.
func (a *WorkspaceAPI) PutAgentImageHtml(_ context.Context, call apigen.PutAgentImageHtmlCall) (none apigen.PutAgentImageHtmlAnswer, _ error) {
	stored, err := func() (AgentImageHTMLStored, error) {
		obj, err := pitchBodyObject(call.Body, maxPitchHTMLBodyBytes)
		if err != nil {
			return AgentImageHTMLStored{}, err
		}
		htmlDoc, okH := objRequiredString(obj, "html")
		if !okH {
			return AgentImageHTMLStored{}, badRequest("html is required and must be a string")
		}
		width, okW := objOptionalPositiveInt(obj, "width")
		height, okHt := objOptionalPositiveInt(obj, "height")
		backdrop, okB := objNullableString(obj, "backdropColor")
		scheme, okS := objNullableString(obj, "colorScheme")
		if !okW || !okHt {
			return AgentImageHTMLStored{}, badRequest("width and height must be positive integers")
		}
		if !okB || !okS {
			return AgentImageHTMLStored{}, badRequest("backdropColor and colorScheme must be strings")
		}
		return a.runtime().PutImageHTML(call.AgentID(), call.ImageID(), AgentImageHTMLInput{
			HTML:          htmlDoc,
			Width:         width,
			Height:        height,
			BackdropColor: V(backdrop),
			ColorScheme:   V(scheme),
		})
	}()
	return refusals[apigen.PutAgentImageHtmlAnswer]{
		400: apigen.PutAgentImageHtml400,
		404: apigen.PutAgentImageHtml404,
		413: apigen.PutAgentImageHtml413,
	}.of(apigen.PutAgentImageHtml200(apigen.AgentImageHtmlStored{
		ID:        stored.ID,
		HtmlPath:  stored.HTMLPath,
		HtmlBytes: stored.HTMLBytes,
	}), err)
}

// GetAgentImageHtml streams the stored capture HTML of an agent image.
func (a *WorkspaceAPI) GetAgentImageHtml(w http.ResponseWriter, r *http.Request) {
	a.streamAgentImageFile(w, r, MaxPitchHTMLBytes, true, func() (*OpenedAgentImageFile, error) {
		return a.runtime().OpenImageHTML(r.PathValue("agentId"), r.PathValue("imageId"))
	})
}

// CreateAgentImagePitch validates, optionally rasterizes, and persists a versioned pitch for an image.
func (a *WorkspaceAPI) CreateAgentImagePitch(ctx context.Context, call apigen.CreateAgentImagePitchCall) (none apigen.CreateAgentImagePitchAnswer, _ error) {
	meta, err := func() (AgentImagePitchMeta, error) {
		obj, err := pitchBodyObject(call.Body, maxPitchCreateBodyBytes)
		if err != nil {
			return AgentImagePitchMeta{}, err
		}
		htmlDoc, okH := objNullableString(obj, "html")
		imageB64, okI := objNullableString(obj, "imageBase64")
		note, okN := objNullableString(obj, "note")
		width, okW := objOptionalPositiveInt(obj, "width")
		height, okHt := objOptionalPositiveInt(obj, "height")
		backdrop, okB := objNullableString(obj, "backdropColor")
		scheme, okS := objNullableString(obj, "colorScheme")
		if !okH || !okI || !okN || !okB || !okS {
			return AgentImagePitchMeta{}, badRequest("html, imageBase64, note, backdropColor and colorScheme must be strings")
		}
		if !okW || !okHt {
			return AgentImagePitchMeta{}, badRequest("width and height must be positive integers")
		}

		var pngData []byte
		if rawB64 := strings.TrimSpace(V(imageB64)); rawB64 != "" {
			cleaned := strings.NewReplacer("\r", "", "\n", "").Replace(rawB64)
			decoded, err := base64.StdEncoding.DecodeString(cleaned)
			if err != nil {
				return AgentImagePitchMeta{}, badRequest("imageBase64 must be valid base64")
			}
			pngData = decoded
		}
		return a.runtime().CreateImagePitch(ctx, call.AgentID(), call.ImageID(), AgentImagePitchInput{
			HTML:          V(htmlDoc),
			PNGData:       pngData,
			Note:          V(note),
			Width:         width,
			Height:        height,
			BackdropColor: V(backdrop),
			ColorScheme:   V(scheme),
		})
	}()
	return refusals[apigen.CreateAgentImagePitchAnswer]{
		400: apigen.CreateAgentImagePitch400,
		404: apigen.CreateAgentImagePitch404,
		409: apigen.CreateAgentImagePitch409,
		413: apigen.CreateAgentImagePitch413,
	}.of(apigen.CreateAgentImagePitch201(toAgentImagePitchEntry(meta)), err)
}

// GetAgentImagePitchImage streams the PNG image of one pitch version.
func (a *WorkspaceAPI) GetAgentImagePitchImage(w http.ResponseWriter, r *http.Request) {
	a.streamAgentImageFile(w, r, MaxAgentImageBytes, false, func() (*OpenedAgentImageFile, error) {
		return a.runtime().OpenImagePitchImage(r.PathValue("agentId"), r.PathValue("imageId"), r.PathValue("version"))
	})
}

// GetAgentImagePitchHtml streams the scriptless HTML of one pitch version.
func (a *WorkspaceAPI) GetAgentImagePitchHtml(w http.ResponseWriter, r *http.Request) {
	a.streamAgentImageFile(w, r, MaxPitchHTMLBytes, true, func() (*OpenedAgentImageFile, error) {
		return a.runtime().OpenImagePitchHTML(r.PathValue("agentId"), r.PathValue("imageId"), r.PathValue("version"))
	})
}

func (a *WorkspaceAPI) streamAgentImageFile(w http.ResponseWriter, r *http.Request, maxBytes int64, sandboxCSP bool, open func() (*OpenedAgentImageFile, error)) {
	refuse := func(err error) {
		if status, body := refusalOf(err); status != 0 {
			_ = httpapi.WriteJSON(w, status, body)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusInternalServerError, a.failed(r, err))
	}
	opened, err := open()
	if err != nil {
		refuse(err)
		return
	}
	defer opened.File.Close()

	h := w.Header()
	h.Set("Content-Type", opened.ContentType)
	h.Set("Cache-Control", "private, no-store")
	if sandboxCSP {
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	h.Set("Content-Length", strconv.FormatInt(opened.Size, 10))
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, opened.File, min(opened.Size, maxBytes))
}

// UploadAgentImage keeps an image for the agent; the body is the image itself.
func (a *WorkspaceAPI) UploadAgentImage(w http.ResponseWriter, r *http.Request) {
	refuse := func(err error) {
		if status, body := refusalOf(err); status != 0 {
			_ = httpapi.WriteJSON(w, status, body)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusInternalServerError, a.failed(r, err))
	}
	agents, agentID := a.runtime(), r.PathValue("agentId")
	if err := agents.Known(agentID); err != nil {
		refuse(err)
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
		refuse(err)
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusCreated, apigen.AgentImage{Path: stored})
}

// GetAgentImage streams one stored image of the agent.
func (a *WorkspaceAPI) GetAgentImage(w http.ResponseWriter, r *http.Request) {
	refuse := func(err error) {
		if status, body := refusalOf(err); status != 0 {
			_ = httpapi.WriteJSON(w, status, body)
			return
		}
		_ = httpapi.WriteJSON(w, http.StatusInternalServerError, a.failed(r, err))
	}
	opened, err := a.runtime().OpenImage(r.PathValue("agentId"), r.PathValue("imageId"))
	if err != nil {
		refuse(err)
		return
	}
	defer opened.File.Close()

	h := w.Header()
	h.Set("Content-Type", opened.ContentType)
	h.Set("Cache-Control", "private, no-store")
	h.Set("Content-Length", strconv.FormatInt(opened.Size, 10))
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, opened.File, min(opened.Size, MaxAgentImageBytes))
}

// --- an agent's files ---

// errNoFiles is the 404 of an agent without a worktree.
var errNoFiles = errors.New("No such agent")

// filesOf reads the agent's worktree, or the checkout that a standing agent works in.
func (a *WorkspaceAPI) filesOf(agentID string) (bundle *agentFilesBundle, root string, err error) {
	a.mu.RLock()
	worktrees, agents, declared := a.worktrees, a.agents, a.declaredFrameworks
	a.mu.RUnlock()

	standing := agents != nil && agents.IsStanding(agentID)
	if !standing && !worktrees.Exists(agentID) {
		return nil, "", errNoFiles
	}
	if standing {
		root = agents.StandingPath(agentID)
		if root != worktrees.Base() {
			declared = nil // those are of the workspace's own project
		}
	} else {
		root, _ = worktrees.WrapperDir(agentID)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if bundle = a.agentFiles[agentID]; bundle == nil || bundle.root != root {
		local := files.NewLocalWorkspaceFiles(root)
		bundle = &agentFilesBundle{
			root:         root,
			browser:      files.NewBrowser(local),
			detection:    detection.NewDetectionServiceWithDeclared(local, declared),
			componentMap: detection.NewComponentMapService(local),
		}
		a.agentFiles[agentID] = bundle
	}
	return bundle, root, nil
}

func (a *WorkspaceAPI) markerFor(root string) string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.worktrees.MarkerFor(root)
}

func (a *WorkspaceAPI) ListFiles(_ context.Context, call apigen.ListFilesCall) (apigen.ListFilesAnswer, error) {
	listing, err := func() (files.FileListing, error) {
		bundle, _, err := a.filesOf(call.AgentID())
		if err != nil {
			return files.FileListing{}, err
		}
		return bundle.browser.ListFiles(call.Path())
	}()
	if listing.Paths == nil {
		listing.Paths = []string{}
	}
	if listing.LazyDirs == nil {
		listing.LazyDirs = []files.LazyDir{}
	}
	return refusals[apigen.ListFilesAnswer]{400: apigen.ListFiles400, 404: apigen.ListFiles404, 500: apigen.ListFiles500}.of(apigen.ListFiles200(listing), err)
}

func (a *WorkspaceAPI) ReadFile(_ context.Context, call apigen.ReadFileCall) (apigen.ReadFileAnswer, error) {
	content, err := func() (files.FileContent, error) {
		bundle, _, err := a.filesOf(call.AgentID())
		if err != nil {
			return files.FileContent{}, err
		}
		return bundle.browser.ReadFile(call.Path())
	}()
	return refusals[apigen.ReadFileAnswer]{400: apigen.ReadFile400, 404: apigen.ReadFile404, 500: apigen.ReadFile500}.of(apigen.ReadFile200(content), err)
}

func (a *WorkspaceAPI) Detect(_ context.Context, call apigen.DetectCall) (apigen.DetectAnswer, error) {
	found, err := func() (detection.Detection, error) {
		bundle, root, err := a.filesOf(call.AgentID())
		if err != nil {
			return detection.Detection{}, err
		}
		return bundle.detection.Detect(a.markerFor(root))
	}()
	if found.Projects == nil {
		found.Projects = []detection.DetectionProject{}
	}
	if found.Frameworks == nil {
		found.Frameworks = []detection.FrameworkMembership{}
	}
	if found.Links == nil {
		found.Links = []detection.FileLink{}
	}
	return refusals[apigen.DetectAnswer]{404: apigen.Detect404, 500: apigen.Detect500}.of(apigen.Detect200(found), err)
}

func (a *WorkspaceAPI) ComponentMap(_ context.Context, call apigen.ComponentMapCall) (none apigen.ComponentMapAnswer, _ error) {
	bundle, root, err := a.filesOf(call.AgentID())
	if err != nil {
		return refusals[apigen.ComponentMapAnswer]{404: apigen.ComponentMap404}.of(none, err)
	}
	out := bundle.componentMap.ComponentMap(a.markerFor(root))
	if out.Components == nil {
		out.Components = []detection.ComponentMapEntry{}
	}
	return apigen.ComponentMap200(out), nil
}

// --- memory files ---

func (a *WorkspaceAPI) memoryFiles() *MemoryFiles {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.memory
}

func (a *WorkspaceAPI) ListMemoryFiles(context.Context, apigen.ListMemoryFilesCall) (apigen.ListMemoryFilesAnswer, error) {
	list, err := a.memoryFiles().List()
	return refusals[apigen.ListMemoryFilesAnswer]{503: apigen.ListMemoryFiles503}.of(apigen.ListMemoryFiles200(list), err)
}

func (a *WorkspaceAPI) ReadMemoryFile(_ context.Context, call apigen.ReadMemoryFileCall) (apigen.ReadMemoryFileAnswer, error) {
	file, err := a.memoryFiles().Read(call.Path())
	return refusals[apigen.ReadMemoryFileAnswer]{400: apigen.ReadMemoryFile400, 404: apigen.ReadMemoryFile404, 409: apigen.ReadMemoryFile409,
		503: apigen.ReadMemoryFile503}.of(apigen.ReadMemoryFile200(file), err)
}

func (a *WorkspaceAPI) WriteMemoryFile(_ context.Context, call apigen.WriteMemoryFileCall) (apigen.WriteMemoryFileAnswer, error) {
	out, err := func() (none apigen.MemoryFileWritten, _ error) {
		obj, err := objectOf(func(int64) (json.RawMessage, error) { return call.Body(maxMemoryBodyBytes) })
		if err != nil {
			return none, err
		}
		path, okP := objRequiredString(obj, "path")
		content, okC := objRequiredString(obj, "content")
		modified, okM := objRequiredString(obj, "modifiedAt")
		modifiedAt, wrongTime := time.Parse(time.RFC3339, modified)
		expected, okE := objNullableString(obj, "expectedSha256")
		if !okP || !okC || !okM || wrongTime != nil || !okE || expected != nil && !sha256Pattern.MatchString(*expected) {
			return none, badRequest("path and content must be strings, modifiedAt a date-time and expectedSha256 a sha256 or null")
		}
		return a.memoryFiles().Write(path, content, modifiedAt, expected)
	}()
	return refusals[apigen.WriteMemoryFileAnswer]{400: apigen.WriteMemoryFile400, 409: apigen.WriteMemoryFile409,
		503: apigen.WriteMemoryFile503}.of(apigen.WriteMemoryFile200(out), err)
}

func (a *WorkspaceAPI) DeleteMemoryFile(_ context.Context, call apigen.DeleteMemoryFileCall) (apigen.DeleteMemoryFileAnswer, error) {
	err := func() error {
		if !sha256Pattern.MatchString(call.ExpectedSha256()) {
			return badRequest("expectedSha256 must be a sha256")
		}
		return a.memoryFiles().Delete(call.Path(), call.ExpectedSha256())
	}()
	return refusals[apigen.DeleteMemoryFileAnswer]{400: apigen.DeleteMemoryFile400, 404: apigen.DeleteMemoryFile404, 409: apigen.DeleteMemoryFile409,
		503: apigen.DeleteMemoryFile503}.of(apigen.DeleteMemoryFile200(apigen.MemoryFileDeleted{Path: call.Path()}), err)
}
