package projectmode

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

func TestHookWebhookStateTransitionsAndWaitingGuards(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var sent []AgentActivity
	var launchEvents []string
	var activityEvents []string

	h := NewHookWebhookWithOptions(func(msg Message) {
		mu.Lock()
		sent = append(sent, msg.(AgentActivity))
		mu.Unlock()
	}, func() time.Time { return now }, nil)

	h.SetAgentLaunchListener(func(commandID, state string) {
		launchEvents = append(launchEvents, commandID+":"+state)
	})
	h.SetActivityListener(func(commandID, state string) {
		activityEvents = append(activityEvents, commandID+":"+state)
	})

	// Ignored events and blank command IDs emit nothing.
	h.Handle("SubagentStop", map[string]any{}, "cmd-1")
	h.Handle("PreToolUse", map[string]any{}, "cmd-1")
	h.Handle("SessionStart", map[string]any{}, "   ")
	if len(sent) != 0 {
		t.Fatalf("expected 0 frames, got %d", len(sent))
	}

	// SessionStart -> IDLE
	h.Handle("SessionStart", map[string]any{
		"session_id":      "sess-1",
		"source":          "startup",
		"transcript_path": "/claude-home/.claude/projects/p/sess-1.jsonl",
	}, "cmd-1")
	if st, ok := h.LastState("cmd-1"); !ok || st != AgentStateIdle {
		t.Fatalf("expected IDLE, got %q (%v)", st, ok)
	}

	// UserPromptSubmit -> BUSY
	h.Handle("UserPromptSubmit", map[string]any{"session_id": "sess-1"}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateBusy {
		t.Fatalf("expected BUSY, got %q", st)
	}

	// Notification (permission_prompt) -> WAITING
	h.Handle("Notification", map[string]any{"notification_type": "permission_prompt"}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateWaiting {
		t.Fatalf("expected WAITING, got %q", st)
	}

	sentBefore := len(sent)
	launchBefore := len(launchEvents)
	activityBefore := len(activityEvents)

	// Stop while WAITING with a background agent running must be dropped (no state change, no WS frame),
	// while listeners still hear WAITING.
	h.Handle("Stop", map[string]any{"background_tasks": []any{map[string]any{"type": "subagent"}}}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateWaiting {
		t.Fatalf("Stop downgraded WAITING to %q", st)
	}
	if len(sent) != sentBefore {
		t.Fatalf("expected Stop while WAITING to emit no frame")
	}
	if len(launchEvents) != launchBefore+1 || launchEvents[len(launchEvents)-1] != "cmd-1:WAITING" {
		t.Fatalf("expected launch listener to hear WAITING, got %v", launchEvents)
	}
	if len(activityEvents) != activityBefore+1 || activityEvents[len(activityEvents)-1] != "cmd-1:WAITING" {
		t.Fatalf("expected activity listener to hear WAITING, got %v", activityEvents)
	}

	// idle_prompt comes only when no background agent runs, so it ends WAITING.
	h.Handle("Notification", map[string]any{"notification_type": "idle_prompt"}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateIdle {
		t.Fatalf("idle_prompt left the state at %q", st)
	}
	if len(sent) != sentBefore+1 {
		t.Fatalf("expected idle_prompt to emit one frame")
	}

	// Unknown notification type stays WAITING; UserPromptSubmit transitions to BUSY.
	h.Handle("UserPromptSubmit", map[string]any{}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateBusy {
		t.Fatalf("expected BUSY, got %q", st)
	}

	// idle_prompt Notification while BUSY maps to IDLE (not WAITING).
	h.Handle("Notification", map[string]any{"notification_type": "idle_prompt"}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateIdle {
		t.Fatalf("expected idle_prompt to map to IDLE, got %q", st)
	}

	// Older Claude Code without notification_type checks message text.
	h.Handle("UserPromptSubmit", map[string]any{}, "cmd-1")
	h.Handle("Notification", map[string]any{
		"notification_type": nil,
		"message":           "Claude is waiting for your input",
	}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateIdle {
		t.Fatalf("expected legacy idle message to map to IDLE, got %q", st)
	}

	// Unrecognised notification_type stays WAITING.
	h.Handle("Notification", map[string]any{"notification_type": "elicitation_dialog"}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateWaiting {
		t.Fatalf("expected elicitation_dialog to map to WAITING, got %q", st)
	}

	// Reconnect replay emits tracked state.
	replayedStart := len(sent)
	h.ReportCurrent()
	if len(sent) != replayedStart+1 || sent[replayedStart].CommandID != "cmd-1" || sent[replayedStart].State != AgentStateWaiting {
		t.Fatalf("unexpected replay: %+v", sent[replayedStart:])
	}

	// SessionEnd emits ENDED and evicts tracking.
	h.Handle("SessionEnd", map[string]any{}, "cmd-1")
	if _, ok := h.LastState("cmd-1"); ok {
		t.Fatalf("expected cmd-1 to be evicted after SessionEnd")
	}
	replayedAfterEnd := len(sent)
	h.ReportCurrent()
	if len(sent) != replayedAfterEnd {
		t.Fatalf("expected nothing replayed after SessionEnd")
	}
}

func TestHookWebhookOverHTTPServer(t *testing.T) {
	var mu sync.Mutex
	var got []AgentActivity
	h := NewHookWebhook(func(msg Message) {
		mu.Lock()
		got = append(got, msg.(AgentActivity))
		mu.Unlock()
	})
	h.SetAgentLaunchListener(func(string, string) { panic("listener panic must not break 200") })

	srv, err := httpapi.NewHooksServer(httpapi.HooksConfig{Port: 0}, h.HandleHTTP)
	if err != nil {
		t.Fatalf("NewHooksServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(context.Background()) }()

	url := "http://" + srv.Addr() + HooksPath + "?commandId=http-cmd-1"
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(`{"hook_event_name":"SessionStart","session_id":"s-123"}`))
	if err != nil {
		t.Fatalf("POST hook: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Malformed JSON still yields 200 and emits nothing.
	resp2, err := http.Post(url, "application/json", bytes.NewBufferString(`not-json`))
	if err != nil {
		t.Fatalf("POST bad json: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on bad json, got %d", resp2.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].CommandID != "http-cmd-1" || got[0].State != AgentStateIdle {
		t.Fatalf("unexpected captured activities: %+v", got)
	}
	if got[0].SessionID == nil || *got[0].SessionID != "s-123" {
		t.Fatalf("expected sessionId s-123, got %+v", got[0].SessionID)
	}
}

func TestHookWebhookEdgeCases(t *testing.T) {
	h := NewHookWebhookWithOptions(nil, nil, nil)
	h.SetAgentLaunch(nil)
	h.HandleHTTP("c1", nil) // empty body ok
	if _, ok := h.LastState(""); ok {
		t.Fatalf("empty commandID must return false")
	}
	if IsIdlePrompt(nil) {
		t.Fatalf("nil body must return false")
	}
	if IsIdlePrompt(map[string]any{"unrelated": "x"}) {
		t.Fatalf("unrelated body must return false")
	}
	if optionalMapString(nil, "k") != nil {
		t.Fatalf("nil body must return nil")
	}
}

// qits-4738: a turn that ends on an API error (StopFailure) leaves the session IDLE. From WAITING it is
// held, because it cannot rule out the open dialog of a background agent (qits-4736).
func TestHookWebhookStopFailure(t *testing.T) {
	if got := mapHookState("StopFailure"); got != AgentStateIdle {
		t.Fatalf("expected StopFailure to map to IDLE, got %q", got)
	}
	var sent []AgentActivity
	var heard []string
	h := NewHookWebhookWithOptions(func(msg Message) { sent = append(sent, msg.(AgentActivity)) }, nil, nil)
	h.SetActivityListener(func(commandID, state string) { heard = append(heard, state) })

	h.Handle("UserPromptSubmit", map[string]any{}, "cmd-1")
	h.Handle("StopFailure", map[string]any{"error": "rate_limit"}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateIdle {
		t.Fatalf("expected StopFailure after BUSY to store IDLE, got %q", st)
	}
	if len(sent) != 2 || sent[1].State != AgentStateIdle || sent[1].HookEvent != "StopFailure" {
		t.Fatalf("expected an IDLE frame for StopFailure, got %+v", sent)
	}

	h.Handle("Notification", map[string]any{"notification_type": "permission_prompt"}, "cmd-1")
	h.Handle("StopFailure", map[string]any{}, "cmd-1")
	if st, _ := h.LastState("cmd-1"); st != AgentStateWaiting {
		t.Fatalf("StopFailure downgraded WAITING to %q", st)
	}
	if heard[len(heard)-1] != AgentStateWaiting {
		t.Fatalf("expected listener to hear WAITING, got %v", heard)
	}
}

// qits-4736: the end of a turn ends WAITING, unless a background agent may still have a dialog open.
func TestHookWebhookTurnEndClearsWaiting(t *testing.T) {
	tasks := func(types ...string) map[string]any {
		list := []any{}
		for _, typ := range types {
			list = append(list, map[string]any{"type": typ})
		}
		return map[string]any{"background_tasks": list}
	}
	permission := map[string]any{"notification_type": "permission_prompt"}
	idle := map[string]any{"notification_type": "idle_prompt"}
	type event struct {
		name string
		body map[string]any
	}
	cases := []struct {
		name   string
		events []event
		want   string
	}{
		{"stop without task list", []event{{"Notification", permission}, {"Stop", nil}}, AgentStateWaiting},
		{"stop with a malformed list", []event{{"Notification", permission}, {"Stop", map[string]any{"background_tasks": "x"}}}, AgentStateWaiting},
		{"idle_prompt after a failed turn", []event{{"Notification", permission}, {"StopFailure", nil}, {"Notification", idle}}, AgentStateIdle},
		{"stop with no tasks", []event{{"Notification", permission}, {"Stop", tasks()}}, AgentStateIdle},
		{"stop with shell and monitor", []event{{"Notification", permission}, {"Stop", tasks("shell", "monitor")}}, AgentStateIdle},
		{"idle_prompt after a lost stop", []event{{"Notification", permission}, {"Notification", idle}}, AgentStateIdle},
		{"stop with a subagent", []event{{"Notification", permission}, {"Stop", tasks("shell", "subagent")}}, AgentStateWaiting},
		{"stop with an unknown task", []event{{"Notification", permission}, {"Stop", tasks("new-kind")}}, AgentStateWaiting},
		{"dialog of a subagent after the stop", []event{{"Stop", tasks("subagent")}, {"Notification", permission}}, AgentStateWaiting},
		{"idle_prompt after a held stop", []event{{"Notification", permission}, {"Stop", tasks("subagent")}, {"Notification", idle}}, AgentStateIdle},
		{"subagent ended", []event{{"Notification", permission}, {"Stop", tasks("subagent")}, {"Stop", tasks()}}, AgentStateIdle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHookWebhook(nil)
			var heard string
			h.SetActivityListener(func(_, state string) { heard = state })
			h.Handle("UserPromptSubmit", nil, "cmd-1")
			for _, e := range tc.events {
				h.Handle(e.name, e.body, "cmd-1")
			}
			if st, _ := h.LastState("cmd-1"); st != tc.want || heard != tc.want {
				t.Fatalf("stored %q, listener heard %q, want %q", st, heard, tc.want)
			}
		})
	}
}
