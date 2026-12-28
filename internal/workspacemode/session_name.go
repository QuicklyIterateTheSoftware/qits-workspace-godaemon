package workspacemode

import (
	"encoding/json"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

// The session name of an ad-hoc agent (qits-5063). The host says it, and says it again on every
// start and connection. A launch carries it; a session that runs gets it by whichever comes first:
//   - the answer to Claude Code's hook of a new prompt (titleLocked, qits-5632), or
//   - a typed `/rename`, in typeHeld: only while the harness is idle at an empty prompt, and only when no
//     turn waits and no message is unheard.
//
// The newest name replaces one that still waits. A name is no message: it is never held, said or taken,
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

// givenTitle is the name that the answer to a UserPromptSubmit gave the session of the command in. Only the
// next such hook tells whether the session took it (qits-5632).
type givenTitle struct {
	in, name string // name is "" once that hook came
	was      string // the session's title until then, as the hook told it
	carried  string // carriedName until then
	typed    bool   // a /rename was typed since
	lost     int    // how many answers in a row changed nothing
}

// titleLocked is the name that the answer to hook gives the session, "" for none. Nothing is typed for it,
// so it needs no idle prompt and no taken message, and it leaves the person's draft alone. A session in which
// no turn starts gets the name typed.
func (r *AgentRuntime) titleLocked(agent *runtimeAgent, commandID string, hook HarnessHook) string {
	cmd := r.runningLocked(agent)
	if hook.Event != "UserPromptSubmit" || hook.AgentID != "" || cmd == nil || cmd.ID != commandID || !isClaude(*cmd) {
		return ""
	}
	given := &agent.given
	if given.in != commandID {
		*given = givenTitle{in: commandID}
	}
	before := agent.carriedName
	if given.name != "" {
		// Any title but the one from before is the given one, or the person's own, which stays.
		if hook.Title == given.was && hook.Title != given.name {
			given.lost++
			if !given.typed {
				agent.carriedName = given.carried
			}
		} else {
			given.lost = 0
			if !given.typed {
				agent.carriedName = given.name
			}
		}
		given.name = ""
	}
	answer := ""
	if agent.sessionName != agent.carriedName && r.renameWaitsLocked(agent) {
		answer = agent.sessionName
		given.name, given.was, given.carried, given.typed = answer, hook.Title, agent.carriedName, false
		// A Claude Code that does not know the field ignores it. After two lost answers the name is typed
		// as well, at the next idle prompt.
		if given.lost < 2 {
			agent.carriedName = answer
		}
	}
	if agent.carriedName != before {
		r.writeMetadata(agent)
	}
	r.retryHeldLocked(agent)
	return answer
}

// titleAnswer is what Claude Code reads as the session's new title. It adds nothing else to the prompt: a
// text that is no JSON would become a part of it.
func titleAnswer(event, title string) []byte {
	if title == "" {
		return nil
	}
	type output struct {
		HookEventName string `json:"hookEventName"`
		SessionTitle  string `json:"sessionTitle"`
	}
	raw, err := json.Marshal(struct {
		HookSpecificOutput output `json:"hookSpecificOutput"`
	}{output{event, title}})
	if err != nil {
		return nil
	}
	return raw
}
