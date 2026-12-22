package projectmode

import (
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

func TestWorkerSchedulerExecutionPanicAndShutdown(t *testing.T) {
	w := NewWorkerScheduler()
	var ran atomic.Int32
	done := make(chan struct{}, 2)

	w.Schedule(nil, 0) // ignored safely
	w.Schedule(func() {
		panic("boom") // recovered safely
	}, 0)
	w.Schedule(func() {
		ran.Add(1)
		done <- struct{}{}
	}, 0)
	w.Schedule(func() {
		ran.Add(1)
		done <- struct{}{}
	}, 15*time.Millisecond)

	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for scheduled task %d", i+1)
		}
	}
	if ran.Load() != 2 {
		t.Fatalf("expected 2 runs, got %d", ran.Load())
	}

	// Timer pending during Shutdown is canceled; Shutdown is idempotent.
	w.Schedule(func() { ran.Add(100) }, 5*time.Second)
	w.Shutdown()
	w.Shutdown()
	// Scheduling after Shutdown is a no-op.
	w.Schedule(func() { ran.Add(100) }, 0)
	w.Schedule(func() { ran.Add(100) }, 5*time.Millisecond)
	if ran.Load() != 2 {
		t.Fatalf("expected no runs after shutdown, got %d", ran.Load())
	}

	// Exercise enqueueSafe when closed and non-blocking full-queue path.
	ws := NewWorkerScheduler().(*workerScheduler)
	ws.mu.Lock()
	ws.closed = true
	ws.mu.Unlock()
	ws.enqueueSafe(func() {})
}

func TestFrontDeskInboxEdgeCasesAndLaunchingQueue(t *testing.T) {
	now := int64(1_700_000_000_000)
	sess := newFakeDeskSession()
	sched := &syncScheduler{}
	var transcript []string
	launching := true
	hasTarget := false
	targetID := "fd-1"

	// Exercise default nil callbacks in NewNamedAgentInbox.
	nilInbox := NewNamedAgentInbox(nil, nil, "", sess, nil, nil, nil)
	if out := nilInbox.Prompt("hi"); out.Kind != PromptNoDesk {
		t.Fatalf("expected PromptNoDesk, got %+v", out)
	}
	if _, ok := nilInbox.Turn("m", ""); ok {
		t.Fatalf("expected Turn false when no desk")
	}
	if sub := nilInbox.Submit(); sub.Submitted {
		t.Fatalf("expected Submit false when no desk")
	}
	if _, ok := nilInbox.LastAnswer(); ok {
		t.Fatalf("expected LastAnswer false when no desk")
	}
	nilInbox.OnActivity("", AgentStateIdle)
	nilInbox.OnActivity("x", AgentStateIdle)
	nilInbox.Stop()

	inbox := NewNamedAgentInbox(
		func() (string, bool) { return targetID, hasTarget },
		func() bool { return launching },
		"Test agent",
		sess,
		func(string) []string { return transcript },
		sched,
		func() int64 { return now },
	)
	defer inbox.Stop()

	// While launching, prompts queue up to capacity then refuse as PromptFull.
	for i := 0; i < FrontDeskInboxCapacity; i++ {
		out := inbox.Prompt("turn")
		if out.Kind != PromptQueued || out.Position == nil || *out.Position != i+1 {
			t.Fatalf("i=%d expected PromptQueued pos %d, got %+v", i, i+1, out)
		}
	}
	if out := inbox.Prompt("overflow"); out.Kind != PromptFull {
		t.Fatalf("expected PromptFull while launching, got %+v", out)
	}
	if inbox.Queued() != FrontDeskInboxCapacity || !inbox.Pending() {
		t.Fatalf("expected queued=%d pending=true", FrontDeskInboxCapacity)
	}

	// FlushOne while target not running is a no-op.
	inbox.FlushOne()
	if inbox.Queued() != FrontDeskInboxCapacity {
		t.Fatalf("expected queue unchanged while not running")
	}

	// Become running and IDLE: FlushOne delivers one; Prompt refuses as PromptFull.
	hasTarget = true
	sess.running[targetID] = true
	if out := inbox.Prompt("overflow-running"); out.Kind != PromptFull {
		t.Fatalf("expected PromptFull while running, got %+v", out)
	}
	// Activity state not set yet: FlushOne is a no-op.
	inbox.FlushOne()
	if inbox.Queued() != FrontDeskInboxCapacity {
		t.Fatalf("expected queue unchanged with no activity state")
	}
	sess.states[targetID] = AgentStateIdle
	sess.drafts[targetID] = true
	inbox.FlushOne() // kept for draft
	if inbox.Queued() != FrontDeskInboxCapacity {
		t.Fatalf("expected queue unchanged when draft held")
	}
	sess.drafts[targetID] = false
	inbox.FlushOne()
	if inbox.Queued() != FrontDeskInboxCapacity-1 {
		t.Fatalf("expected one dequeued, got %d", inbox.Queued())
	}

	// OnActivity with mismatched commandID ignored.
	inbox.OnActivity("other-id", AgentStateIdle)
	// OnActivity with IDLE schedules FlushOne.
	inbox.OnActivity(targetID, AgentStateIdle)
	sched.drainImmediate() // blocked by awaitingStartLocked

	// Grace elapses; enter pressed once; grace elapses again -> heldLogged=true.
	now += FrontDeskStartGrace.Milliseconds() + 10
	inbox.FlushOne()
	if len(sess.submits) != 1 {
		t.Fatalf("expected 1 submit, got %d", len(sess.submits))
	}
	now += FrontDeskStartGrace.Milliseconds() + 10
	inbox.FlushOne()
	if !inbox.heldLogged {
		t.Fatalf("expected heldLogged set after second grace period")
	}

	// Transcript shows prompt recorded after typedAt -> clears awaiting state without hook.
	// Keep one queued turn and set state BUSY so FlushOne checks awaitingStartLocked without typing.
	inbox.queue = []string{"waiting"}
	sess.states[targetID] = AgentStateBusy
	transcript = []string{
		`{"type":"user","timestamp":"` + time.UnixMilli(now).UTC().Format(time.RFC3339Nano) + `","message":{"content":"hello"}}`,
	}
	inbox.FlushOne()
	if inbox.typedAt != -1 {
		t.Fatalf("expected typedAt cleared when prompt reached transcript")
	}

	// Session disappears while awaiting start -> awaitingStartLocked clears typedAt.
	sess.running[targetID] = false
	inbox.typedAt = now
	inbox.graceFrom = now - FrontDeskStartGrace.Milliseconds() - 10
	if inbox.awaitingStartLocked() {
		t.Fatalf("expected awaitingStartLocked false when session not running")
	}
	if sub := inbox.Submit(); sub.Submitted || sub.CommandID != nil {
		t.Fatalf("expected Submit refused when not running, got %+v", sub)
	}

	// Turn with explicit commandId different from kept target.
	turn, ok := inbox.Turn("hello", "old-cmd")
	if !ok || turn.CommandID != "old-cmd" || turn.KeptCommandID == nil || *turn.KeptCommandID != targetID {
		t.Fatalf("unexpected explicit Turn: %+v (%v)", turn, ok)
	}

	// Prompt when running returns GuardedInputNotRunning.
	inbox2 := NewFrontDeskInbox(
		func() (string, bool) { return "x", true },
		notRunningSendSession{sess: newFakeDeskSession()},
		nil,
		sched,
		func() int64 { return now },
	)
	if out := inbox2.Prompt("hi"); out.Kind != PromptNoDesk {
		t.Fatalf("expected PromptNoDesk on GuardedInputNotRunning, got %+v", out)
	}
}

type notRunningSendSession struct {
	sess *fakeDeskSession
}

func (n notRunningSendSession) Running(string) bool                 { return true }
func (n notRunningSendSession) ActivityState(string) (string, bool) { return AgentStateIdle, true }
func (n notRunningSendSession) Send(string, string) commands.GuardedInput {
	return commands.GuardedInputNotRunning
}
func (n notRunningSendSession) Submit(string) bool   { return false }
func (n notRunningSendSession) HasDraft(string) bool { return false }

func TestTranscriptHelpersAndAnswerOf(t *testing.T) {
	lines := []string{
		"",
		"not-json",
		`{"type":"user","message":{"content":"first without ts"}}`,
		`{"type":"user","timestamp":"2026-10-01T10:00:00Z","sessionId":"s1","message":{"content":[{"type":"text","text":"hello marker"}]}}`,
		`{"type":"assistant","timestamp":"2026-10-01T10:00:05Z","message":{"content":"plain string answer"}}`,
		`{"type":"user","timestamp":"not-a-timestamp","message":{"content":"bad ts"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result"}]}}`,
		`{"type":"user","message":{"content":"reset answer"}}`,
		`{"type":"user","isSidechain":true,"timestamp":"2026-10-01T11:00:00Z","message":{"content":"sidechain"}}`,
	}
	ans := AnswerOf("cmd-1", nil, lines)
	if ans.Text != nil || ans.At != nil || ans.SessionID == nil || *ans.SessionID != "s1" || ans.CommandID == nil || *ans.CommandID != "cmd-1" {
		t.Fatalf("unexpected AnswerOf after reset: %+v", ans)
	}
	if at := transcript.PromptAt(lines, "first without ts"); at != nil {
		t.Fatalf("expected nil timestamp for prompt without ts, got %v", *at)
	}
	if at := transcript.PromptAt(lines, "marker"); at == nil || *at != "2026-10-01T10:00:00Z" {
		t.Fatalf("unexpected PromptAt: %v", at)
	}
	if at := transcript.PromptAt(lines, "absent"); at != nil {
		t.Fatalf("expected nil PromptAt for absent marker")
	}
	if at := transcript.LastPromptAt(lines); at == nil || *at != "not-a-timestamp" {
		t.Fatalf("unexpected LastPromptAt: %v", at)
	}
	if transcript.PromptSince(lines, time.Date(2026, 10, 1, 10, 0, 1, 0, time.UTC).UnixMilli()) {
		t.Fatalf("expected PromptSince false")
	}
	if !transcript.PromptSince(lines, time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()) {
		t.Fatalf("expected PromptSince true")
	}
	if transcript.IsPromptContent(123) {
		t.Fatalf("expected non-string/slice false")
	}
	if transcript.IsPromptContent([]any{"not-a-map"}) {
		t.Fatalf("expected non-map block false")
	}
	if got := transcript.TextBlocks([]any{"not-a-map", map[string]any{"type": "text", "text": "  "}, map[string]any{"type": "text", "text": "ok"}}); len(got) != 1 || got[0] != "ok" {
		t.Fatalf("unexpected extractTextBlocks: %v", got)
	}
	if got := transcript.TextBlocks("plain"); len(got) != 1 || got[0] != "plain" {
		t.Fatalf("unexpected extractTextBlocks string: %v", got)
	}
}

const (
	qoEnqueue  = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-04T17:25:04.082Z","sessionId":"s","content":"first prompt MARK-A"}`
	qoEnqueue2 = `{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-04T17:25:05.000Z","sessionId":"s","content":"second prompt MARK-B"}`
	qoRemove   = `{"type":"queue-operation","operation":"remove","timestamp":"2026-12-04T17:25:06.772Z","sessionId":"s","content":"first prompt MARK-A","reason":"absorbed_mid_turn"}`
	qoDequeue  = `{"type":"queue-operation","operation":"dequeue","timestamp":"2026-12-04T17:25:07.000Z","sessionId":"s"}`

	qcString = `{"parentUuid":"p","isSidechain":false,"attachment":{"type":"queued_command","prompt":"first prompt MARK-A","source_uuid":"u","commandMode":"prompt","origin":{"kind":"human"},"timestamp":"2026-12-04T17:25:04.100Z","humanTurn":true},"type":"attachment","uuid":"x","timestamp":"2026-12-04T17:25:04.082Z"}`
	qcBlocks = `{"isSidechain":false,"attachment":{"type":"queued_command","prompt":[{"type":"text","text":"block prompt MARK-C"}],"timestamp":"2026-12-04T17:26:00.000Z"},"type":"attachment","uuid":"y"}`
	qcSide   = `{"isSidechain":true,"attachment":{"type":"queued_command","prompt":"side MARK-S"},"type":"attachment","timestamp":"2026-12-04T17:27:00.000Z"}`
	qcBlank  = `{"attachment":{"type":"queued_command","prompt":"  "},"type":"attachment","timestamp":"2026-12-04T17:28:00.000Z"}`
	qcOther  = `{"attachment":{"type":"hook_success","prompt":"MARK-O"},"type":"attachment","timestamp":"2026-12-04T17:29:00.000Z"}`
)

func TestQueuedCommandCountsAsPrompt(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name   string
		lines  []string
		marker string
		want   *string
	}{
		{"string prompt at line timestamp", []string{qcString}, "MARK-A", str("2026-12-04T17:25:04.082Z")},
		{"block prompt falls back to attachment timestamp", []string{qcBlocks}, "MARK-C", str("2026-12-04T17:26:00.000Z")},
		{"sidechain ignored", []string{qcSide}, "MARK-S", nil},
		{"blank ignored", []string{qcBlank}, "", nil},
		{"other attachment ignored", []string{qcOther}, "MARK-O", nil},
		{"enqueue line alone is not taken", []string{qoEnqueue}, "MARK-A", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := transcript.PromptAt(c.lines, c.marker)
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Fatalf("PromptAt = %v, want %v", got, c.want)
			}
		})
	}
	if got := transcript.LastPromptAt([]string{qcString, qcBlocks, qcSide}); got == nil || *got != "2026-12-04T17:26:00.000Z" {
		t.Fatalf("LastPromptAt = %v", got)
	}
	if transcript.LastPromptAt([]string{qcSide, qcBlank, qcOther}) != nil {
		t.Fatalf("LastPromptAt should ignore sidechain, blank and other attachments")
	}
	since := time.Date(2026, 12, 4, 17, 25, 0, 0, time.UTC).UnixMilli()
	if !transcript.PromptSince([]string{qcString}, since) {
		t.Fatalf("PromptSince should count queued_command")
	}
	if transcript.PromptSince([]string{qcString}, since+60_000) || transcript.PromptSince([]string{qcSide}, since) {
		t.Fatalf("PromptSince counted too much")
	}
}

func TestHarnessQueued(t *testing.T) {
	cases := []struct {
		name   string
		lines  []string
		marker string
		want   bool
	}{
		{"enqueue only", []string{qoEnqueue}, "MARK-A", true},
		{"enqueue then remove", []string{qoEnqueue, qoRemove}, "MARK-A", false},
		{"enqueue then dequeue", []string{qoEnqueue, qoDequeue}, "MARK-A", false},
		{"two enqueues one dequeue: first gone", []string{qoEnqueue, qoEnqueue2, qoDequeue}, "MARK-A", false},
		{"two enqueues one dequeue: second waits", []string{qoEnqueue, qoEnqueue2, qoDequeue}, "MARK-B", true},
		{"remove of the second keeps the first", []string{qoEnqueue, qoEnqueue2, `{"type":"queue-operation","operation":"remove","content":"second prompt MARK-B"}`}, "MARK-A", true},
		{"remove by containment", []string{qoEnqueue, `{"type":"queue-operation","operation":"remove","content":"first prompt MARK-A plus more"}`}, "MARK-A", false},
		{"remove of unknown content does nothing", []string{qoEnqueue, `{"type":"queue-operation","operation":"remove","content":"unrelated"}`}, "MARK-A", true},
		{"popAll empties", []string{qoEnqueue, `{"type":"queue-operation","operation":"popAll"}`}, "MARK-A", false},
		{"unknown operation ignored", []string{qoEnqueue, `{"type":"queue-operation","operation":"frobnicate"}`}, "MARK-A", true},
		{"dequeue on empty is harmless", []string{qoDequeue, qoEnqueue}, "MARK-A", true},
		{"no marker", []string{qoEnqueue}, "", false},
		{"other marker", []string{qoEnqueue}, "MARK-Z", false},
		{"garbage lines", []string{"", "not json", qoEnqueue}, "MARK-A", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := transcript.HarnessQueued(c.lines, c.marker); got != c.want {
				t.Fatalf("HarnessQueued = %v, want %v", got, c.want)
			}
		})
	}
}

func TestTurnQueuedFromHarnessTranscript(t *testing.T) {
	transcript := []string{qoEnqueue}
	inbox := NewFrontDeskInbox(
		func() (string, bool) { return "fd-1", true },
		newFakeDeskSession(),
		func(string) []string { return transcript },
		nil, nil,
	)
	turn, ok := inbox.Turn("MARK-A", "")
	if !ok || !turn.Queued || turn.TakenAt != nil {
		t.Fatalf("expected queued from harness queue, got %+v (%v)", turn, ok)
	}
	// Absorbed mid-turn: remove line plus the queued_command attachment; the stale
	// enqueue must not keep it "waiting" and it is reported taken.
	transcript = []string{qoEnqueue, qcString, qoRemove}
	turn, _ = inbox.Turn("MARK-A", "")
	if turn.Queued || turn.TakenAt == nil || *turn.TakenAt != "2026-12-04T17:25:04.082Z" {
		t.Fatalf("expected taken and not queued, got %+v", turn)
	}
	// Taken wins even if the queue replay still lists it.
	transcript = []string{qoEnqueue, qcString}
	turn, _ = inbox.Turn("MARK-A", "")
	if turn.Queued || turn.TakenAt == nil {
		t.Fatalf("a taken prompt must not be reported waiting, got %+v", turn)
	}
}
