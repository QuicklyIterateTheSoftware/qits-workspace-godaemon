package workspacemode

import (
	"encoding/json"
	"maps"
	"time"
)

// Antigravity's hooks tell of a tool call only, not of a dialog (qits-5303). This reads them as the
// hooks that personTurns knows from Claude Code.

// agyConversation is a conversation of a command; agent is "" for the main one.
type agyConversation struct{ command, agent string }

// agyAgent is the subagent that a hook is about, "" for the main conversation. A subagent has a
// conversation of its own, whose root is the main one.
func agyAgent(body map[string]json.RawMessage) string {
	conversation, root := rawJSONString(body, "conversationId"), rawJSONString(body, "rootConversationId")
	if root == "" || root == conversation {
		return ""
	}
	return conversation
}

// agyBackground reports whether a Stop says that something still runs in the background.
func agyBackground(body map[string]json.RawMessage) bool {
	return string(body["fullyIdle"]) == "false"
}

// agySettleTime is how long after its last subagent's end a main conversation may still begin a turn, or its
// Stop arrive: the hooks of two conversations come in either order.
const agySettleTime = 2 * time.Second

// agyStopVerdictLocked is the verdict on a Stop with agyBackground. It does not say what goes on, but the
// subagents' own hooks do. The main conversation's last Stop often comes just before its last subagent's, or
// with it, and no other follows. Without a subagent it is a command, which counts for a while only: it may be
// a server that never ends.
func (h *HookWebhook) agyStopVerdictLocked(commandID string) stopVerdict {
	if h.agySubagentsWorkLocked(commandID) {
		return stopVerdict{awaitingNow: boolPtr(false), grace: h.backgroundWorkGrace}
	}
	grace := h.backgroundShellGrace
	if ended, ok := h.agySubagentEnded[commandID]; ok && h.now().Sub(ended) < h.agySettle {
		grace = h.agySettle
	}
	return stopVerdict{awaitingNow: boolPtr(false), grace: grace, clearsInFlightOnExpir: true}
}

// agySubagentsMovedLocked times the background work anew, if the main conversation's turn has ended: the
// first subagent has begun, or the last one has ended.
func (h *HookWebhook) agySubagentsMovedLocked(commandID string) {
	if _, ok := h.backgroundByCommand[commandID]; !ok {
		return
	}
	h.cancelGraceLocked(commandID)
	verdict := h.agyStopVerdictLocked(commandID)
	if last, ok := h.lastByCommand[commandID]; ok {
		last.AwaitingInput = verdict.awaitingNow // also after the grace time ran out: its next end is told
		h.lastByCommand[commandID] = last
	}
	h.armGraceLocked(commandID, verdict.grace, verdict.clearsInFlightOnExpir)
}

func (h *HookWebhook) agySubagentsWorkLocked(commandID string) bool {
	for c := range h.agySubagents {
		if c.command == commandID {
			return true
		}
	}
	return false
}

func (h *HookWebhook) noAgySubagentsLocked(commandID string) {
	delete(h.agySubagentEnded, commandID)
	maps.DeleteFunc(h.agySubagents, func(c agyConversation, _ struct{}) bool { return c.command == commandID })
}

// observeAgy takes in an Antigravity hook. True: it says nothing of the main conversation's turn, and
// is done with.
//
// A call that may open a dialog holds the platform's text from its PreToolUse on, a question for the
// person as an open dialog. The calls of one step run side by side, so the hold ends with the last
// PostToolUse. A call that was refused may have none: the conversation's next PreInvocation, or its
// Stop, ends the hold as well, as both come after all calls.
func (h *HookWebhook) observeAgy(event string, body map[string]json.RawMessage, commandID string) bool {
	agent := agyAgent(body)
	in := agyConversation{commandID, agent}
	tell := func(event string) {
		if h.onHook != nil {
			h.onHook(commandID, HarnessHook{Event: event, AgentID: agent, At: h.now(), Limited: h.limitedNow(commandID)})
		}
	}
	var call struct{ ID, Name string }
	_ = json.Unmarshal(body["toolCall"], &call)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return true
	}
	calls := h.agyCalls[in]
	open := len(calls) > 0
	switch event {
	case "PreToolUse":
		if calls == nil {
			calls = make(map[string]struct{})
			h.agyCalls[in] = calls
		}
		calls[call.ID] = struct{}{}
	case "PostToolUse":
		delete(calls, call.ID)
	default:
		clear(calls)
	}
	ended := open && len(calls) == 0
	if len(calls) == 0 {
		delete(h.agyCalls, in)
	}
	switch {
	case agent == "" && event == "Stop" && !agyBackground(body):
		h.noAgySubagentsLocked(commandID) // one that was stopped tells nothing itself
	case agent == "":
	case event == "Stop" && !agyBackground(body):
		delete(h.agySubagents, in)
		if !h.agySubagentsWorkLocked(commandID) {
			h.agySubagentEnded[commandID] = h.now()
			h.agySubagentsMovedLocked(commandID)
		}
	default:
		first := !h.agySubagentsWorkLocked(commandID)
		h.agySubagents[in] = struct{}{}
		if first {
			h.agySubagentsMovedLocked(commandID)
		}
	}
	h.mu.Unlock()

	switch {
	case event == "PreToolUse" && (call.Name == "ask_question" || call.Name == "ask_permission"):
		tell("PermissionRequest")
	case event == "PreToolUse":
		tell("PreToolUse")
	case event == "Stop" && agent != "":
		tell("SubagentStop")
	case ended && event != "Stop":
		tell("PostToolBatch")
	}
	return agent != "" || event == "PreToolUse" || event == "PostToolUse"
}
