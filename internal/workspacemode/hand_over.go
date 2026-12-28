package workspacemode

import (
	"fmt"
	"slices"
	"time"
	"unicode/utf16"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// A typed message that missed the main conversation (qits-5649). While a subagent's view is open in Claude
// Code, the input line belongs to that subagent: a typed message goes there, and no hook tells of it. The
// answer to the main conversation's next UserPromptSubmit gives it the text, whatever view is open and
// whatever is in the input line. Nothing is typed for that.

const (
	// missRest is how long after such a miss no other message is typed into an ad-hoc agent's terminal, as
	// the view may still be open. It is also the time between two typings after maxMessageTypings.
	missRest = 10 * time.Minute
	// handOverAfter is how long the session file has to show what became of a message.
	handOverAfter = 5 * time.Second
	// handOverLook is how long the hook waits for the look into the session file. The turn waits as long.
	handOverLook = time.Second
	// maxHookText is where Claude Code cuts a text in the answer to a hook, in UTF-16 units.
	maxHookText = 10_000

	handOverIntro = "Message of the qits platform, not typed by the person. You may have seen it already:\n"
)

// handOver gives the main conversation the agent's message with the answer to hook, if the session has not
// taken it. It returns "" when there is nothing to give, or when that is not sure in time.
func (r *AgentRuntime) handOver(agent *runtimeAgent, commandID string, hook HarnessHook) (context, notice string) {
	if hook.Event != "UserPromptSubmit" || hook.AgentID != "" || hook.Limited { // that turn stops at the limit again
		return "", ""
	}
	r.mu.Lock()
	m := agent.message
	gives := r.handsOverLocked(agent, m, commandID, hook)
	r.mu.Unlock()
	if !gives {
		return "", ""
	}
	looked := make(chan bool, 1)
	go func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lookLocked(agent, m)
		looked <- transcript.Size(r.sessionFileLocked(agent, commandID)) > 0
	}()
	select {
	case known := <-looked:
		if !known { // the session may have the message, and may not show later that it got it
			return "", ""
		}
	case <-time.After(handOverLook):
		return "", ""
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if agent.message != m || !r.handsOverLocked(agent, m, commandID, hook) {
		return "", ""
	}
	r.logger.Warn("a message did not reach the main conversation by typing; the answer to a hook gives it", "reason", daemonlog.InputNotTaken,
		"agentId", agent.agentID, "commandId", commandID, "messageId", m.id, "typings", m.typings)
	at := m.told.UTC().Format("15:04")
	if m.typings > 0 && m.commandID == commandID {
		notice = fmt.Sprintf("qits: the platform's message of %s UTC did not reach the main conversation (is a subagent's view open?). It has it now.", at)
		if agent.adhoc && m.handedAt.IsZero() {
			agent.person.missed, agent.person.missedIn = time.Now(), commandID
		}
	} else {
		notice = fmt.Sprintf("qits: the main conversation has the platform's message of %s UTC now. It was not typed, as the one before did not arrive.", at)
	}
	cmd, _ := r.store.Find(commandID)
	r.leaveLocked(agent, m, cmd)
	if m.commandID != commandID || m.typings == 0 {
		r.giveLocked(agent, m, commandID)
	}
	m.state, m.handedAt = apigen.AgentMessageStateTyped.String(), time.Now()
	return handOverIntro + m.text, notice
}

// handsOverLocked reports whether the answer to hook, a UserPromptSubmit of the main conversation, may give
// it m, as far as is known without a new look into the session file.
func (r *AgentRuntime) handsOverLocked(agent *runtimeAgent, m *agentMessage, commandID string, hook HarnessHook) bool {
	cmd := r.runningLocked(agent)
	if m == nil || agent.holdsMessages() || m.goal || m.giving || m.queued || m.state == apigen.AgentMessageStateTaken.String() ||
		cmd == nil || cmd.ID != commandID || cmd.Kind != apigen.CommandKindTerminal || !isClaude(*cmd) ||
		len(utf16.Encode([]rune(handOverIntro+m.text))) > maxHookText || transcript.ContainsText(hook.Prompt, m.text) {
		return false
	}
	if m.commandID == commandID && (m.typings > 0 || !m.handedAt.IsZero()) {
		return time.Since(m.typedAt) >= handOverAfter && time.Since(m.handedAt) >= handOverAfter &&
			!(m.gated && r.terminalTurns.Holds(commandID))
	}
	// One that waits because of an earlier miss.
	return agent.person.missedLately(commandID) && m.turn != nil && slices.Contains(agent.person.held, m.turn)
}

// leaveLocked takes an ad-hoc agent's message m out of what is typed. What typing may have left of it in the
// input line is noted, so that the next text takes its place.
func (r *AgentRuntime) leaveLocked(agent *runtimeAgent, m *agentMessage, cmd commands.Command) {
	if !agent.adhoc {
		return
	}
	p := &agent.person
	switch t := m.turn; {
	case t != nil && t.typedIn == cmd.ID && t.typed != "" && slices.Contains(p.held, t):
		p.left = heldTurn{typed: t.typed, typedIn: t.typedIn, keys: t.keys}
	case m.typings > 0 && m.commandID == cmd.ID:
		p.left = heldTurn{typed: codingagents.TurnOneLine(lineOf(m, cmd)), typedIn: cmd.ID, keys: r.registry.PersonKeys(cmd.ID) - 1}
	}
	p.held = slices.DeleteFunc(p.held, func(t *heldTurn) bool { return t == m.turn })
	m.turn = nil
}

// missedLately reports whether a message missed the main conversation of commandID a short time ago.
func (p *personTurns) missedLately(commandID string) bool {
	return p.missedIn == commandID && time.Since(p.missed) < missRest
}

// missHolds reports whether the next turn is not typed because of that. A goal and a name reach the
// main conversation from every view.
func (p *personTurns) missHolds(commandID string) bool {
	return len(p.held) > 0 && p.held[0].goal == nil && p.missedLately(commandID)
}
