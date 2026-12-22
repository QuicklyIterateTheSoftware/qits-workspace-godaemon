package projectmode

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// qits-4738: a queued desk turn is typed once the transcript shows the turn ended, even when
// the stored hook state is stale.

const idleTestNow = int64(1_800_000_000_000)

func tsAt(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func userLine(ms int64, text string) string {
	return `{"type":"user","timestamp":"` + tsAt(ms) + `","message":{"role":"user","content":"` + text + `"}}`
}

func assistantEndTurn(ms int64) string {
	return `{"type":"assistant","timestamp":"` + tsAt(ms) + `","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}}`
}

func assistantToolUse(ms int64) string {
	return `{"type":"assistant","timestamp":"` + tsAt(ms) + `","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]}}`
}

func systemLine(ms int64, subtype string) string {
	return `{"type":"system","subtype":"` + subtype + `","timestamp":"` + tsAt(ms) + `"}`
}

func TestTurnEndedAt(t *testing.T) {
	base := idleTestNow - 60_000
	noise := []string{
		`{"type":"file-history-snapshot","messageId":"m","snapshot":{}}`,
		`{"type":"attachment","timestamp":"` + tsAt(base+5) + `","attachment":{"type":"todo"}}`,
		`{"type":"last-prompt","lastPrompt":"x"}`,
		`not json`,
	}
	cases := []struct {
		name  string
		lines []string
		want  *int64
	}{
		{"empty", nil, nil},
		{"only noise", noise, nil},
		{"turn_duration after end", []string{
			userLine(base, "hi"),
			`{"type":"assistant","timestamp":"` + tsAt(base+1000) + `","message":{"content":[{"type":"text","text":"ok"}]}}`,
			noise[0],
			systemLine(base+2000, "turn_duration"),
			noise[2],
		}, ptr(base + 2000)},
		{"stop_hook_summary after end", []string{
			userLine(base, "hi"),
			assistantEndTurn(base + 1000),
			systemLine(base+1500, "stop_hook_summary"),
			systemLine(base+1600, "turn_duration"),
		}, ptr(base + 1500)},
		{"end_turn last", append([]string{userLine(base, "hi"), assistantEndTurn(base + 1000)}, noise...), ptr(base + 1000)},
		{"tool_use last", []string{userLine(base, "hi"), assistantToolUse(base + 1000)}, nil},
		{"user last", []string{userLine(base, "hi"), assistantEndTurn(base + 1000), userLine(base+2000, "again")}, nil},
		{"system before last user does not count", []string{
			userLine(base, "hi"), systemLine(base+500, "turn_duration"), userLine(base+1000, "tool result"),
		}, nil},
		{"pending enqueue", []string{
			userLine(base, "hi"), assistantEndTurn(base + 1000),
			`{"type":"queue-operation","operation":"enqueue","timestamp":"` + tsAt(base+1100) + `","content":"next"}`,
		}, nil},
		{"enqueue then dequeue", []string{
			userLine(base, "hi"), assistantEndTurn(base + 1000),
			`{"type":"queue-operation","operation":"enqueue","timestamp":"` + tsAt(base+1100) + `","content":"next"}`,
			`{"type":"queue-operation","operation":"dequeue","timestamp":"` + tsAt(base+1200) + `"}`,
		}, ptr(base + 1000)},
		{"sidechain ignored", []string{
			userLine(base, "hi"), assistantEndTurn(base + 1000),
			`{"type":"assistant","isSidechain":true,"timestamp":"` + tsAt(base+1500) + `","message":{"stop_reason":"tool_use","content":[{"type":"tool_use"}]}}`,
			`{"type":"user","isSidechain":true,"timestamp":"` + tsAt(base+1600) + `","message":{"content":"sub"}}`,
		}, ptr(base + 1000)},
		{"meta user ignored", []string{
			userLine(base, "hi"), assistantEndTurn(base + 1000),
			`{"type":"user","isMeta":true,"timestamp":"` + tsAt(base+1600) + `","message":{"content":"caveat"}}`,
		}, ptr(base + 1000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := transcript.TurnEndedAt(tc.lines)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("want nil, got %v", got)
			case tc.want != nil && got == nil:
				t.Fatalf("want %d, got nil", *tc.want)
			case tc.want != nil && got.UnixMilli() != *tc.want:
				t.Fatalf("want %d, got %d", *tc.want, got.UnixMilli())
			}
		})
	}
}

func ptr(v int64) *int64 { return &v }

func newIdleTestInbox(state string, transcript *[]string, sched Scheduler, now *int64) (*FrontDeskInbox, *fakeDeskSession) {
	sess := newFakeDeskSession()
	sess.running["fd-1"] = true
	if state != "" {
		sess.states["fd-1"] = state
	}
	inbox := NewFrontDeskInbox(
		func() (string, bool) { return "fd-1", true },
		sess,
		func(string) []string { return *transcript },
		sched,
		func() int64 { return *now },
	)
	return inbox, sess
}

func TestPromptTypedWhenTranscriptShowsTurnEndedDespiteStaleBusy(t *testing.T) {
	now := idleTestNow
	transcript := []string{
		userLine(now-10*60_000, "hi"),
		assistantEndTurn(now - 9*60_000),
		systemLine(now-9*60_000+10, "turn_duration"),
	}
	sched := &syncScheduler{}
	inbox, sess := newIdleTestInbox(AgentStateBusy, &transcript, sched, &now)

	out := inbox.Prompt("desk trigger m1")
	if out.Kind != PromptDelivered {
		t.Fatalf("expected PromptDelivered, got %+v", out)
	}
	if len(sess.sent) != 1 || sess.sent[0] != "fd-1:desk trigger m1" {
		t.Fatalf("unexpected sent: %v", sess.sent)
	}
	if len(sched.tasks) != 0 {
		t.Fatalf("expected no retry scheduled for a typed prompt, got %d", len(sched.tasks))
	}
}

func TestPromptQueuedWhenTurnEndedWithinGrace(t *testing.T) {
	now := idleTestNow
	transcript := []string{userLine(now-20_000, "hi"), assistantEndTurn(now - 10_000)}
	sched := &syncScheduler{}
	inbox, sess := newIdleTestInbox(AgentStateBusy, &transcript, sched, &now)

	if out := inbox.Prompt("m1"); out.Kind != PromptQueued {
		t.Fatalf("expected PromptQueued within grace, got %+v", out)
	}
	if len(sess.sent) != 0 {
		t.Fatalf("expected nothing typed, got %v", sess.sent)
	}
	// The scheduled retry types it once the grace has passed, with no hook.
	now += FrontDeskStartGrace.Milliseconds()
	if !sched.runNext() {
		t.Fatalf("expected a scheduled retry")
	}
	if len(sess.sent) != 1 || inbox.Queued() != 0 {
		t.Fatalf("expected retry to type the queued turn, sent=%v queued=%d", sess.sent, inbox.Queued())
	}
}

func TestQueuedPromptTypedByScheduledRetryWithoutOnActivity(t *testing.T) {
	now := idleTestNow
	// A turn is running: the prompt queues behind it.
	transcript := []string{userLine(now-60_000, "hi"), assistantToolUse(now - 50_000)}
	sched := &syncScheduler{}
	inbox, sess := newIdleTestInbox(AgentStateBusy, &transcript, sched, &now)

	if out := inbox.Prompt("m1"); out.Kind != PromptQueued {
		t.Fatalf("expected PromptQueued, got %+v", out)
	}
	if len(sched.tasks) != 1 || sched.lastDelay() != FrontDeskStartGrace {
		t.Fatalf("expected one retry after FrontDeskStartGrace, got %+v", sched.tasks)
	}

	// Still on a tool_use: the retry keeps the turn queued and schedules the next one.
	now += FrontDeskStartGrace.Milliseconds()
	sched.runNext()
	if len(sess.sent) != 0 || inbox.Queued() != 1 {
		t.Fatalf("expected turn kept queued while tool_use is last, sent=%v", sess.sent)
	}
	if len(sched.tasks) != 1 {
		t.Fatalf("expected exactly one retry pending, got %d", len(sched.tasks))
	}

	// The turn ends (the hook state stays BUSY); the next retry, past the grace, types it.
	transcript = append(transcript, `{"type":"user","timestamp":"`+tsAt(now-40_000)+`","message":{"content":[{"type":"tool_result","tool_use_id":"t1"}]}}`,
		assistantEndTurn(now-35_000))
	now += FrontDeskStartGrace.Milliseconds()
	sched.runNext()
	if len(sess.sent) != 1 || sess.sent[0] != "fd-1:m1" || inbox.Queued() != 0 {
		t.Fatalf("expected retry to type the queued turn, sent=%v queued=%d", sess.sent, inbox.Queued())
	}
	if len(sched.tasks) != 0 {
		t.Fatalf("expected no retry once the queue is empty, got %d", len(sched.tasks))
	}
}

func TestWaitingWithToolUseLastStaysQueued(t *testing.T) {
	now := idleTestNow
	transcript := []string{userLine(now-10*60_000, "hi"), assistantToolUse(now - 9*60_000)}
	sched := &syncScheduler{}
	inbox, sess := newIdleTestInbox(AgentStateWaiting, &transcript, sched, &now)

	if out := inbox.Prompt("m1"); out.Kind != PromptQueued {
		t.Fatalf("expected PromptQueued for a dialog waiting on a tool, got %+v", out)
	}
	inbox.FlushOne()
	if len(sess.sent) != 0 || inbox.Queued() != 1 {
		t.Fatalf("expected turn kept queued, sent=%v", sess.sent)
	}
}

func TestRetryNeverStacksMoreThanOneTimer(t *testing.T) {
	now := idleTestNow
	transcript := []string{userLine(now-1000, "hi")}
	sched := &syncScheduler{}
	inbox, _ := newIdleTestInbox(AgentStateBusy, &transcript, sched, &now)

	for i := 0; i < 5; i++ {
		if out := inbox.Prompt("m"); out.Kind != PromptQueued {
			t.Fatalf("expected PromptQueued, got %+v", out)
		}
	}
	inbox.FlushOne()
	inbox.FlushOne()
	inbox.OnActivity("fd-1", AgentStateIdle) // schedules an immediate FlushOne (delay 0)
	pendingRetries := func() int {
		n := 0
		for _, task := range sched.tasks {
			if task.delay == FrontDeskStartGrace {
				n++
			}
		}
		return n
	}
	if got := pendingRetries(); got != 1 {
		t.Fatalf("expected exactly one pending retry, got %d", got)
	}
	// Running each task (the immediate flush, then retries) keeps exactly one retry armed.
	for i := 0; i < 4; i++ {
		if !sched.runNext() {
			t.Fatalf("expected a task to run at step %d", i)
		}
		if got := pendingRetries(); got != 1 {
			t.Fatalf("step %d: expected exactly one pending retry, got %d", i, got)
		}
	}
	if len(sched.tasks) != 1 {
		t.Fatalf("expected only the one retry left, got %d", len(sched.tasks))
	}

	// A nil scheduler never schedules and does not panic.
	nilInbox, _ := newIdleTestInbox(AgentStateBusy, &transcript, nil, &now)
	if out := nilInbox.Prompt("m"); out.Kind != PromptQueued {
		t.Fatalf("expected PromptQueued, got %+v", out)
	}
	nilInbox.FlushOne()
}

func TestTurnCarriesIdleSince(t *testing.T) {
	now := idleTestNow
	transcript := []string{userLine(now-60_000, "desk trigger m1"), assistantToolUse(now - 50_000)}
	inbox, _ := newIdleTestInbox(AgentStateBusy, &transcript, &syncScheduler{}, &now)

	turn, ok := inbox.Turn("m1", "")
	if !ok || turn.IdleSince != nil {
		t.Fatalf("expected idleSince nil while a turn runs, got %+v", turn)
	}
	transcript = append(transcript, assistantEndTurn(now-40_000), systemLine(now-39_000, "turn_duration"))
	turn, _ = inbox.Turn("m1", "")
	if turn.IdleSince == nil || *turn.IdleSince != tsAt(now-39_000) {
		t.Fatalf("expected idleSince %s, got %v", tsAt(now-39_000), turn.IdleSince)
	}
}

// qits-4738 follow-up: the main turn ended long ago, but the stored state is WAITING because a
// background subagent's permission dialog is open in the main session. Neither the prompt nor
// the retry may type into it, and the turn answer must not call the desk idle.
func TestWaitingAfterMainTurnEndedNeverTypes(t *testing.T) {
	now := idleTestNow
	transcript := []string{
		userLine(now-10*60_000, "hi"),
		assistantEndTurn(now - 9*60_000),
		systemLine(now-9*60_000+10, "turn_duration"),
	}
	sched := &syncScheduler{}
	inbox, sess := newIdleTestInbox(AgentStateWaiting, &transcript, sched, &now)

	if out := inbox.Prompt("desk trigger m1"); out.Kind != PromptQueued {
		t.Fatalf("expected PromptQueued while WAITING, got %+v", out)
	}
	for i := 0; i < 3; i++ {
		now += FrontDeskStartGrace.Milliseconds()
		sched.runNext()
	}
	if len(sess.sent) != 0 || inbox.Queued() != 1 {
		t.Fatalf("expected nothing typed while WAITING, sent=%v queued=%d", sess.sent, inbox.Queued())
	}
	if turn, _ := inbox.Turn("m1", ""); turn.IdleSince != nil {
		t.Fatalf("expected idleSince nil while WAITING, got %v", *turn.IdleSince)
	}

	// A hook ends WAITING (idle_prompt, qits-4736): the retry types it.
	sess.states["fd-1"] = AgentStateIdle
	now += FrontDeskStartGrace.Milliseconds()
	sched.runNext()
	if len(sess.sent) != 1 || sess.sent[0] != "fd-1:desk trigger m1" {
		t.Fatalf("expected the turn typed once IDLE, sent=%v", sess.sent)
	}
}
