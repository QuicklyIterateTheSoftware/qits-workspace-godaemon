package workspacemode

import (
	"fmt"
	"strings"
	"sync"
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

// The main conversation's last Stop often says that a subagent works, which ends just after it, or whose Stop
// arrives first. No other Stop of the main conversation follows (qits-5626).
func TestAntigravityIsIdleOnceItsLastSubagentHasEnded(t *testing.T) {
	const working, idle, busy = "at work", "idle", "in a turn"
	for name, c := range map[string]struct {
		hooks string // M and S: a Stop of main and of a subagent, with + fully idle; m and s: a turn begins
		want  string
	}{
		"its Stop comes last":            {"m a M m M A+", idle},
		"its Stop comes first":           {"m a M m A+ M", idle},
		"the main Stop is the last":      {"m a M m A+ M+", idle},
		"one of two works":               {"m a b M m M A+", working},
		"both have ended":                {"m a b M m M A+ B+", idle},
		"another begins after the Stop":  {"m a M A+ b", working},
		"it waits for its own command":   {"m a M A", working},
		"a turn begins before its Stop":  {"m a M m A+", busy},
		"a turn begins after its Stop":   {"m a M A+ m", busy},
		"that turn leaves another":       {"m a M A+ m b M", working},
		"the work grace time had passed": {"m a M . A+", idle},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var last AgentActivity
			h := NewHookWebhook(HookWebhookOptions{Send: func(m Message) { mu.Lock(); last = m.(AgentActivity); mu.Unlock() },
				BackgroundShellGrace: time.Hour, BackgroundWorkGrace: time.Hour})
			h.agySettle = 100 * time.Millisecond
			t.Cleanup(h.Close)
			for _, hook := range strings.Fields(c.hooks) {
				if hook == "." {
					h.mu.Lock()
					entry := h.graceTimers["cmd"]
					h.mu.Unlock()
					h.graceExpired("cmd", entry, false)
					continue
				}
				conversation, event := strings.ToLower(hook[:1]), "PreInvocation"
				if hook[:1] != conversation {
					event = "Stop"
				}
				h.Handle(event, mustRawMap(t, fmt.Sprintf(`{"hookEventName":%q,"conversationId":%q,"rootConversationId":"m","fullyIdle":%v}`,
					event, conversation, strings.HasSuffix(hook, "+"))), "cmd")
			}
			time.Sleep(400 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			got := idle
			if V(last.State) == StateBusy {
				got = busy
			} else if *last.BackgroundWork {
				got = working
			}
			if got != c.want || h.InFlight("cmd") != (c.want != idle) || (last.AwaitingInput != nil && *last.AwaitingInput) != (c.want == idle) {
				t.Fatalf("%s, in flight %v, %+v", got, h.InFlight("cmd"), last)
			}
		})
	}
}
