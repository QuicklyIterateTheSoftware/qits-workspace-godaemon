package workspacemode

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

// The session name of an ad-hoc agent (qits-5063). The host says it, and says it again on every
// start and connection. A launch carries it; a session that runs gets it as a typed `/rename`, in
// typeHeld: only while the harness is idle at an empty prompt, and only when no turn waits. The
// newest name replaces one that still waits. A name is no message: it is never held, said or taken,
// it starts no harness, and neither Claude Code nor Antigravity sends a hook for a `/rename`, so nothing
// waits for one. An Antigravity launch carries no name, so there it is typed after a start too (qits-5312).
//
// A standing agent, as a worker, gets a name in the same way (qits-5619). Nobody shares its terminal, so its
// launch service types it, as it does the name of a work agent.

// SetSessionName sets what the agent's session is called, and answers the name as it is used.
func (r *AgentRuntime) SetSessionName(agentID, name string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent, err := r.knownLocked(agentID)
	if err != nil {
		return "", err
	}
	if !agent.adhoc && !agent.standing {
		return "", newAgentWorktreeError(http.StatusConflict,
			"Only the session of an ad-hoc or a standing agent gets a name; another one is named for its work item")
	}
	if name = codingagents.SessionName(name); name == "" {
		return "", newAgentWorktreeError(http.StatusBadRequest, "name must not be blank")
	}
	agent.sessionName = name
	if !agent.adhoc {
		go agent.launch.StoreName(name)() // the rename needs r.mu
		return name, nil
	}
	r.renameSoonLocked(agent)
	return name, nil
}

// renameSoonLocked types a name that waits, now if it can be, off the caller's goroutine.
func (r *AgentRuntime) renameSoonLocked(agent *runtimeAgent) {
	if len(agent.person.held) == 0 && r.renameWaitsLocked(agent) {
		go r.typeHeld(agent)
	}
	r.retryHeldLocked(agent)
}

// renameWaitsLocked reports whether the running session has to be renamed.
func (r *AgentRuntime) renameWaitsLocked(agent *runtimeAgent) bool {
	if !agent.adhoc || agent.sessionName == "" {
		return false
	}
	cmd := r.runningLocked(agent)
	if cmd == nil || cmd.Kind != apigen.CommandKindTerminal {
		return false
	}
	if parsed, ok := codingagents.ParseAgentType(cmd.AgentType); ok && !codingagents.SupportsRenameSlash(parsed) {
		return false
	}
	// A rename left in the input line without its Enter goes on, also when its name is the old one again.
	left := agent.person.rename
	return agent.sessionName != agent.carriedName || (left.typedIn == cmd.ID && left.typed != "")
}

// personName is what an ad-hoc agent's session is launched as: the host's name for it, else the
// agent's own, which its branch external/<name> carries. "" when it has a work item, whose title says
// more.
func personName(agent *runtimeAgent) string {
	if !agent.adhoc {
		return ""
	}
	if agent.sessionName != "" {
		return agent.sessionName
	}
	return ownName(agent)
}

func ownName(agent *runtimeAgent) string {
	if agent.entityID != "" {
		return ""
	}
	return strings.TrimPrefix(agent.wrapperBranch, "external/")
}

// nameAfterLaunch is the name that is known to be the session's once it is launched. Whether a resumed
// session takes the launch's name or keeps its own is not known, so there the last one counts, and
// another is typed.
func nameAfterLaunch(agent *runtimeAgent, resume bool) string {
	switch {
	case !resume:
		return personName(agent)
	case agent.carriedName != "":
		return agent.carriedName
	}
	return ownName(agent) // the session is from a daemon that wrote down no name
}

// unheardLocked: the agent's last message was typed, and nothing shows that the session took it. Its
// text may still be in the input line, so no name is typed behind it.
func (a *runtimeAgent) unheardLocked() bool {
	return a.message != nil && a.message.state == apigen.AgentMessageStateTyped.String()
}
