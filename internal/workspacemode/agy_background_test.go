package workspacemode

import (
	"testing"
	"time"
)

// Work that goes on behind an Antigravity turn (qits-5626). The hooks are those that agy 1.6.4 sent.
func TestAntigravitysBackgroundWorkCounts(t *testing.T) {
	const cmd = "cmd"
	var last AgentActivity
	h := NewHookWebhook(HookWebhookOptions{Send: func(m Message) { last = m.(AgentActivity) },
		BackgroundShellGrace: 200 * time.Millisecond, BackgroundWorkGrace: time.Hour})
	t.Cleanup(h.Close)
	hook := func(conversation, event, fields string) {
		t.Helper()
		h.Handle(event, mustRawMap(t, `{"hookEventName":"`+event+`","conversationId":"`+conversation+`","rootConversationId":"main"`+fields+`}`), cmd)
	}
	const goesOn, done = `,"fullyIdle":false,"terminationReason":"NO_TOOL_CALL"`, `,"fullyIdle":true,"terminationReason":"NO_TOOL_CALL"`
	want := func(what string, works bool) {
		t.Helper()
		if h.InFlight(cmd) != works || V(last.State) != StateIdle || last.AwaitingInput == nil || *last.AwaitingInput == works || *last.BackgroundWork != works {
			t.Fatalf("%s: in flight %v, %s awaiting %v background %v", what, h.InFlight(cmd), V(last.State), last.AwaitingInput != nil && *last.AwaitingInput, *last.BackgroundWork)
		}
	}

	hook("main", "PreInvocation", "")
	hook("sub", "PreInvocation", "")
	hook("main", "Stop", goesOn)
	hook("sub", "Stop", goesOn) // its own command runs
	time.Sleep(400 * time.Millisecond)
	want("a subagent works", true)
	hook("sub", "PreInvocation", "")
	hook("main", "PreInvocation", "") // it reported
	hook("sub", "Stop", done)
	hook("main", "Stop", done)
	want("all have ended", false)

	// A command alone may be a server that never ends.
	hook("main", "PreInvocation", "")
	hook("main", "Stop", goesOn)
	want("a command runs", true)
	for i := 0; h.InFlight(cmd) && i < 300; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if h.InFlight(cmd) {
		t.Fatal("a command counts for ever")
	}
}
