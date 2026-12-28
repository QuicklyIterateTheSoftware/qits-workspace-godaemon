package workspacemode

import (
	"encoding/json"
	"maps"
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

// agyStopVerdictLocked is the verdict on a Stop with agyBackground. It does not say what goes on, but the
// subagents' own hooks do. Without one it is a command, which counts for a while only: it may be a server
// that never ends.
func (h *HookWebhook) agyStopVerdictLocked(commandID string) stopVerdict {
	for c := range h.agySubagents {
		if c.command == commandID {
			return stopVerdict{awaitingNow: boolPtr(false), grace: h.backgroundWorkGrace}
		}
	}
	return stopVerdict{awaitingNow: boolPtr(false), grace: h.backgroundShellGrace, clearsInFlightOnExpir: true}
}

func (h *HookWebhook) noAgySubagentsLocked(commandID string) {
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
			h.onHook(commandID, HarnessHook{Event: event, AgentID: agent, At: h.now()})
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
	default:
		h.agySubagents[in] = struct{}{}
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
