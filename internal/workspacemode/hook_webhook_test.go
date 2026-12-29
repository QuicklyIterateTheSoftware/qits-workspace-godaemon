package workspacemode

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustRawMap(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return m
}

func TestHookWebhookShellGraceClearsBackgroundWork(t *testing.T) {
	var mu sync.Mutex
	var sent []AgentActivity
	var forwarded []string
	hw := NewHookWebhook(HookWebhookOptions{
		BackgroundShellGrace: 20 * time.Millisecond,
		BackgroundWorkGrace:  200 * time.Millisecond,
		Send: func(m Message) {
			mu.Lock()
			sent = append(sent, m.(AgentActivity))
			mu.Unlock()
		},
		OnActivity: func(commandID, state string) {
			mu.Lock()
			forwarded = append(forwarded, commandID+":"+state)
			mu.Unlock()
		},
	})
	defer hw.Close()

	hw.Handle("Stop", mustRawMap(t, `{
		"hook_event_name":"Stop",
		"session_id":"s1",
		"background_tasks":[{"type":"shell","command":"sleep 99"}],
		"session_crons":[]
	}`), "cmd-1")

	if !hw.InFlight("cmd-1") {
		t.Fatal("expected shell background task to be in flight")
	}
	mu.Lock()
	if len(sent) != 1 {
		t.Fatalf("expected 1 frame, got %d", len(sent))
	}
	if sent[0].AwaitingInput == nil || *sent[0].AwaitingInput {
		t.Fatalf("expected awaitingInput=false, got %v", sent[0].AwaitingInput)
	}
	if sent[0].BackgroundWork == nil || !*sent[0].BackgroundWork {
		t.Fatalf("expected backgroundWork=true, got %v", sent[0].BackgroundWork)
	}
	mu.Unlock()

	// idle_prompt Notification must NOT cancel the grace or clear backgroundWork.
	hw.Handle("Notification", mustRawMap(t, `{
		"hook_event_name":"Notification",
		"session_id":"s1",
		"notification_type":"idle_prompt"
	}`), "cmd-1")

	if !hw.InFlight("cmd-1") {
		t.Fatal("expected backgroundWork to survive idle_prompt")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 3 {
		t.Fatalf("expected 3 frames (Stop, Notification, grace Stop), got %d", len(sent))
	}
	expired := sent[2]
	if V(expired.HookEvent) != "Stop" {
		t.Fatalf("expected grace hookEvent=Stop, got %s", V(expired.HookEvent))
	}
	if expired.AwaitingInput == nil || !*expired.AwaitingInput {
		t.Fatalf("expected grace awaitingInput=true, got %v", expired.AwaitingInput)
	}
	if expired.BackgroundWork == nil || *expired.BackgroundWork {
		t.Fatalf("expected shell grace to clear backgroundWork=false, got %v", expired.BackgroundWork)
	}
	if hw.InFlight("cmd-1") {
		t.Fatal("expected shell grace expiry to clear InFlight")
	}
	if len(forwarded) != 2 {
		t.Fatalf("expected grace expiry NOT to notify activity listener, got %v", forwarded)
	}
}

func TestHookWebhookWorkGraceKeepsBackgroundWork(t *testing.T) {
	var mu sync.Mutex
	var sent []AgentActivity
	hw := NewHookWebhook(HookWebhookOptions{
		BackgroundShellGrace: 200 * time.Millisecond,
		BackgroundWorkGrace:  25 * time.Millisecond,
		Send: func(m Message) {
			mu.Lock()
			sent = append(sent, m.(AgentActivity))
			mu.Unlock()
		},
	})
	defer hw.Close()

	hw.Handle("Stop", mustRawMap(t, `{
		"hook_event_name":"Stop",
		"session_id":"s2",
		"background_tasks":[{"type":"subagent"}],
		"session_crons":[]
	}`), "cmd-2")

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sent)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("expected 2 frames, got %d", len(sent))
	}
	if sent[1].AwaitingInput == nil || !*sent[1].AwaitingInput {
		t.Fatalf("expected awaitingInput=true, got %v", sent[1].AwaitingInput)
	}
	if sent[1].BackgroundWork == nil || !*sent[1].BackgroundWork {
		t.Fatalf("expected background work grace to KEEP backgroundWork=true, got %v", sent[1].BackgroundWork)
	}
	if !hw.InFlight("cmd-2") {
		t.Fatal("expected subagent background work to remain InFlight after work grace")
	}
}

func TestHookWebhookIdlePromptDoesNotHoldStopButPermissionPromptDoes(t *testing.T) {
	var sent []AgentActivity
	var forwarded []string
	hw := NewHookWebhook(HookWebhookOptions{
		Send:       func(m Message) { sent = append(sent, m.(AgentActivity)) },
		OnActivity: func(_, state string) { forwarded = append(forwarded, state) },
	})
	defer hw.Close()

	// idle_prompt -> WAITING with awaitingInput == nil
	hw.Handle("Notification", mustRawMap(t, `{"hook_event_name":"Notification","notification_type":"idle_prompt"}`), "cmd-idle")
	if sent[0].AwaitingInput != nil {
		t.Fatalf("expected idle_prompt awaitingInput=nil, got %v", *sent[0].AwaitingInput)
	}
	// Stop after idle_prompt must NOT be held!
	hw.Handle("Stop", mustRawMap(t, `{"hook_event_name":"Stop","background_tasks":[],"session_crons":[]}`), "cmd-idle")
	if len(sent) != 2 {
		t.Fatalf("expected Stop after idle_prompt to emit frame, got %d frames", len(sent))
	}
	if V(sent[1].State) != StateIdle || sent[1].AwaitingInput == nil || !*sent[1].AwaitingInput {
		t.Fatalf("expected IDLE awaitingInput=true, got state=%s awaiting=%v", V(sent[1].State), sent[1].AwaitingInput)
	}

	// permission_prompt -> WAITING with awaitingInput == true; a running subagent may own the dialog
	hw.Handle("Notification", mustRawMap(t, `{"hook_event_name":"Notification","notification_type":"permission_prompt"}`), "cmd-perm")
	hw.Handle("Stop", mustRawMap(t, `{"hook_event_name":"Stop","background_tasks":[{"type":"subagent"}],"session_crons":[]}`), "cmd-perm")
	if len(sent) != 3 {
		t.Fatalf("expected Stop during permission_prompt to be held (no frame), got %d frames", len(sent))
	}
	if forwarded[len(forwarded)-1] != StateWaiting {
		t.Fatalf("expected held Stop to forward WAITING, got %s", forwarded[len(forwarded)-1])
	}

	// A Stop without a task list cannot rule a subagent out: held too.
	hw.Handle("Stop", mustRawMap(t, `{"hook_event_name":"Stop"}`), "cmd-perm")
	if len(sent) != 3 {
		t.Fatalf("expected a Stop without a task list to be held, got %d frames", len(sent))
	}

	// With only a shell or a monitor left, the dialog was answered: the Stop ends WAITING (qits-4736).
	hw.Handle("Stop", mustRawMap(t, `{"hook_event_name":"Stop","background_tasks":[{"type":"shell"},{"type":"monitor"}],"session_crons":[]}`), "cmd-perm")
	if len(sent) != 4 || V(sent[3].State) != StateIdle {
		t.Fatalf("expected the Stop to send IDLE, got %+v", sent)
	}
	if forwarded[len(forwarded)-1] != StateIdle {
		t.Fatalf("expected the Stop to forward IDLE, got %s", forwarded[len(forwarded)-1])
	}
}

// A turn that ends on an API error leaves the agent idle and waiting for input (qits-4745).
func TestHookWebhookStopFailure(t *testing.T) {
	var sent []AgentActivity
	var forwarded []string
	hw := NewHookWebhook(HookWebhookOptions{
		Send:       func(m Message) { sent = append(sent, m.(AgentActivity)) },
		OnActivity: func(_, state string) { forwarded = append(forwarded, state) },
	})
	defer hw.Close()

	hw.Handle("UserPromptSubmit", mustRawMap(t, `{"prompt":"x"}`), "cmd-1")
	hw.Handle("StopFailure", mustRawMap(t, `{"error":"rate_limit"}`), "cmd-1")
	if len(sent) != 2 || V(sent[1].State) != StateIdle || sent[1].AwaitingInput == nil || !*sent[1].AwaitingInput ||
		*sent[1].BackgroundWork || forwarded[1] != StateIdle || hw.InFlight("cmd-1") {
		t.Fatalf("frames %+v, forwarded %v", sent, forwarded)
	}

	// The open dialog may be a background agent's, which outlives the turn.
	hw.Handle("Notification", mustRawMap(t, `{"notification_type":"permission_prompt"}`), "cmd-1")
	hw.Handle("StopFailure", mustRawMap(t, `{"error":"rate_limit"}`), "cmd-1")
	if len(sent) != 3 || forwarded[3] != StateWaiting {
		t.Fatalf("frames %+v, forwarded %v", sent, forwarded)
	}
}

func TestHookWebhookDaemonStopEndVerdictAndReplay(t *testing.T) {
	var sent []AgentActivity
	daemonStopped := map[string]bool{"cmd-yield": true}
	hw := NewHookWebhook(HookWebhookOptions{
		Send:            func(m Message) { sent = append(sent, m.(AgentActivity)) },
		StoppedByDaemon: func(id string) bool { return daemonStopped[id] },
	})
	defer hw.Close()

	hw.Handle("SessionStart", mustRawMap(t, `{"hook_event_name":"SessionStart","session_id":"s-live"}`), "cmd-live")
	hw.Handle("SessionEnd", mustRawMap(t, `{"hook_event_name":"SessionEnd"}`), "cmd-yield")
	hw.Handle("SessionEnd", mustRawMap(t, `{"hook_event_name":"SessionEnd"}`), "cmd-user")

	if sent[1].AwaitingInput != nil {
		t.Fatalf("expected daemon-stopped SessionEnd awaitingInput=nil, got %v", *sent[1].AwaitingInput)
	}
	if sent[2].AwaitingInput == nil || !*sent[2].AwaitingInput {
		t.Fatalf("expected normal SessionEnd awaitingInput=true, got %v", sent[2].AwaitingInput)
	}

	sent = nil
	hw.ReportCurrent()
	if len(sent) != 1 || V(sent[0].CommandID) != "cmd-live" {
		t.Fatalf("expected replay of cmd-live only, got %+v", sent)
	}

	hw.Killed("cmd-live", EventOomKilled, SIGKILLExit, "killed")
	if len(sent) != 2 || V(sent[1].State) != StateEnded || sent[1].ExitCode == nil || *sent[1].ExitCode != 137 {
		t.Fatalf("unexpected kill frame: %+v", sent[1])
	}
	sent = nil
	hw.ReportCurrent()
	if len(sent) != 0 {
		t.Fatalf("expected killed command evicted from replay, got %d", len(sent))
	}
}

func TestHookWebhookAntigravityCamelCasePayloads(t *testing.T) {
	var sent []AgentActivity
	hw := NewHookWebhook(HookWebhookOptions{
		Send: func(m Message) {
			if a, ok := m.(AgentActivity); ok {
				sent = append(sent, a)
			}
		},
		Now: func() time.Time { return time.UnixMilli(9000) },
	})
	defer hw.Close()

	hw.HandleRaw("cmd-agy", []byte(`{"hookEventName":"SessionStart","conversationId":"11111111-2222-3333-4444-555555555555","transcriptPath":"/claude-home/.gemini/antigravity-cli/brain/11111111-2222-3333-4444-555555555555/.system_generated/logs/transcript.jsonl"}`))
	hw.HandleRaw("cmd-agy", []byte(`{"hookEventName":"PreInvocation","conversationId":"11111111-2222-3333-4444-555555555555","lastUserInput":"Fix the tests"}`))
	hw.HandleRaw("cmd-agy", []byte(`{"hookEventName":"Stop","conversationId":"11111111-2222-3333-4444-555555555555"}`))

	if len(sent) != 3 {
		t.Fatalf("expected 3 frames, got %d: %+v", len(sent), sent)
	}
	if V(sent[0].State) != StateIdle || V(sent[0].SessionID) != "11111111-2222-3333-4444-555555555555" ||
		!strings.HasSuffix(V(sent[0].TranscriptPath), "transcript.jsonl") {
		t.Fatalf("unexpected SessionStart frame: %+v", sent[0])
	}
	if V(sent[1].State) != StateBusy || sent[1].Prompt != "Fix the tests" ||
		sent[1].AwaitingInput == nil || *sent[1].AwaitingInput {
		t.Fatalf("unexpected PreInvocation frame: %+v", sent[1])
	}
	if V(sent[2].State) != StateIdle || sent[2].AwaitingInput == nil || !*sent[2].AwaitingInput ||
		sent[2].BackgroundWork == nil || *sent[2].BackgroundWork {
		t.Fatalf("unexpected Stop frame: %+v", sent[2])
	}
}

func TestHookWebhookSyntheticSessionStartOnlyWhenUnseen(t *testing.T) {
	var sent []AgentActivity
	hw := NewHookWebhook(HookWebhookOptions{
		Send:     func(m Message) { sent = append(sent, m.(AgentActivity)) },
		IsClaude: func(string) bool { return false },
		Now:      func() time.Time { return time.UnixMilli(12000) },
	})
	defer hw.Close()

	// Unseen command -> emits IDLE SessionStart with resumed sessionId.
	if !hw.SyntheticSessionStart("cmd-fresh", "22222222-3333-4444-5555-666666666666") {
		t.Fatal("expected SyntheticSessionStart to fire for unseen command")
	}
	if len(sent) != 1 || V(sent[0].State) != StateIdle || V(sent[0].HookEvent) != "SessionStart" ||
		V(sent[0].SessionID) != "22222222-3333-4444-5555-666666666666" {
		t.Fatalf("unexpected synthetic SessionStart frame: %+v", sent)
	}
	// Second synthetic call for same command is a no-op.
	if hw.SyntheticSessionStart("cmd-fresh", "22222222-3333-4444-5555-666666666666") {
		t.Fatal("expected second SyntheticSessionStart to be ignored")
	}
	// Command that already fired PreInvocation -> synthetic SessionStart must not overwrite BUSY.
	hw.HandleRaw("cmd-busy", []byte(`{"hookEventName":"PreInvocation","conversationId":"33333333-4444-5555-6666-777777777777","lastUserInput":"hi"}`))
	if hw.SyntheticSessionStart("cmd-busy", "33333333-4444-5555-6666-777777777777") {
		t.Fatal("expected SyntheticSessionStart to be ignored after PreInvocation")
	}
	if len(sent) != 2 || V(sent[1].State) != StateBusy {
		t.Fatalf("unexpected frames: %+v", sent)
	}
}

// A compaction leaves the state as it was, whatever that was (qits-5433).
func TestHookWebhookCompactionKeepsTheState(t *testing.T) {
	const compact = `{"hook_event_name":"SessionStart","session_id":"s","source":"compact"}`
	for name, c := range map[string]struct {
		event, body, state string
		inFlight           bool
	}{
		"in a turn":            {"UserPromptSubmit", `{"hook_event_name":"UserPromptSubmit","session_id":"s","prompt":"go"}`, StateBusy, true},
		"idle":                 {"Stop", `{"hook_event_name":"Stop","session_id":"s","background_tasks":[],"session_crons":[]}`, StateIdle, false},
		"with background work": {"Stop", `{"hook_event_name":"Stop","session_id":"s","background_tasks":[{"type":"subagent"}],"session_crons":[]}`, StateIdle, true},
	} {
		t.Run(name, func(t *testing.T) {
			var sent []AgentActivity
			var forwarded []string
			hw := NewHookWebhook(HookWebhookOptions{
				Send:       func(m Message) { sent = append(sent, m.(AgentActivity)) },
				OnActivity: func(_, state string) { forwarded = append(forwarded, state) },
			})
			defer hw.Close()
			hw.Handle(c.event, mustRawMap(t, c.body), "cmd")
			grace := len(hw.graceTimers)

			hw.Handle("SessionStart", mustRawMap(t, compact), "cmd")

			if len(sent) != 1 || len(forwarded) != 1 {
				t.Fatalf("the compaction told a state: %+v, %v", sent, forwarded)
			}
			if hw.InFlight("cmd") != c.inFlight || len(hw.graceTimers) != grace {
				t.Fatalf("the compaction changed the work in flight: %v, %d timers", hw.InFlight("cmd"), len(hw.graceTimers))
			}
			hw.ReportCurrent()
			if len(sent) != 2 || V(sent[1].State) != c.state {
				t.Fatalf("expected %s in the replay, got %+v", c.state, sent)
			}
		})
	}
}

func TestHookWebhookBusySeqAndInterruptIdle(t *testing.T) {
	var mu sync.Mutex
	var sent []AgentActivity
	var forwarded []string
	hw := NewHookWebhook(HookWebhookOptions{
		Send: func(m Message) {
			mu.Lock()
			sent = append(sent, m.(AgentActivity))
			mu.Unlock()
		},
		OnActivity: func(commandID, state string) {
			mu.Lock()
			forwarded = append(forwarded, commandID+":"+state)
			mu.Unlock()
		},
	})
	defer hw.Close()

	// Not seen yet -> not busy.
	if seq, busy := hw.BusySeq("cmd-1"); busy || seq != 0 {
		t.Fatalf("before hooks: BusySeq=(%d,%v), want (0,false)", seq, busy)
	}
	if hw.InterruptIdle("cmd-1", 0) {
		t.Fatal("expected InterruptIdle false before any hook")
	}

	// SessionStart -> IDLE, not busy.
	hw.Handle("SessionStart", mustRawMap(t, `{"source":"startup","session_id":"s1","transcript_path":"/tmp/s1.jsonl"}`), "cmd-1")
	if _, busy := hw.BusySeq("cmd-1"); busy {
		t.Fatal("expected not busy after SessionStart")
	}

	// UserPromptSubmit -> BUSY.
	hw.Handle("UserPromptSubmit", mustRawMap(t, `{"prompt":"work","session_id":"s1","transcript_path":"/tmp/s1.jsonl"}`), "cmd-1")
	seq1, busy := hw.BusySeq("cmd-1")
	if !busy || seq1 == 0 {
		t.Fatalf("after UserPromptSubmit: BusySeq=(%d,%v), want (>0,true)", seq1, busy)
	}

	// A non-frame hook (PreToolUse) advances hookSeq so stale seq1 must fail CAS.
	hw.Handle("PreToolUse", mustRawMap(t, `{"tool_name":"Read"}`), "cmd-1")
	seq2, busy := hw.BusySeq("cmd-1")
	if !busy || seq2 <= seq1 {
		t.Fatalf("after PreToolUse: BusySeq=(%d,%v), want (>%d,true)", seq2, busy, seq1)
	}
	if hw.InterruptIdle("cmd-1", seq1) {
		t.Fatal("expected stale expectedHookSeq to fail InterruptIdle")
	}

	// Matching seq2 succeeds, emits IDLE Interrupt frame, clears InFlight, forwards StateIdle.
	if !hw.InterruptIdle("cmd-1", seq2) {
		t.Fatal("expected matching seq2 to succeed")
	}
	if hw.InFlight("cmd-1") {
		t.Fatal("expected InFlight false after InterruptIdle")
	}
	if _, busy := hw.BusySeq("cmd-1"); busy {
		t.Fatal("expected BusySeq false after InterruptIdle")
	}
	// Second call is a no-op.
	if hw.InterruptIdle("cmd-1", seq2) {
		t.Fatal("expected second InterruptIdle to return false")
	}

	mu.Lock()
	if len(sent) != 3 {
		t.Fatalf("expected 3 frames, got %d: %+v", len(sent), sent)
	}
	last := sent[2]
	if V(last.State) != StateIdle || V(last.HookEvent) != "Interrupt" ||
		last.AwaitingInput == nil || !*last.AwaitingInput ||
		last.BackgroundWork == nil || *last.BackgroundWork ||
		V(last.SessionID) != "s1" || V(last.TranscriptPath) != "/tmp/s1.jsonl" {
		t.Fatalf("unexpected Interrupt frame: %+v", last)
	}
	if forwarded[len(forwarded)-1] != "cmd-1:"+StateIdle {
		t.Fatalf("expected StateIdle forwarded, got %v", forwarded)
	}
	mu.Unlock()

	// SessionEnd and Killed clean up hookSeq.
	hw.Handle("SessionEnd", mustRawMap(t, `{}`), "cmd-1")
	hw.mu.Lock()
	_, hasSeq := hw.hookSeq["cmd-1"]
	hw.mu.Unlock()
	if hasSeq {
		t.Fatal("expected SessionEnd to clean up hookSeq")
	}
	hw.Handle("UserPromptSubmit", mustRawMap(t, `{"prompt":"work"}`), "cmd-2")
	hw.Killed("cmd-2", "Killed", 137, "boom")
	hw.mu.Lock()
	_, hasSeq2 := hw.hookSeq["cmd-2"]
	hw.mu.Unlock()
	if hasSeq2 {
		t.Fatal("expected Killed to clean up hookSeq")
	}
}

func TestHookWebhookInterruptIdleRacesConcurrentHook(t *testing.T) {
	enteredOnHook := make(chan struct{})
	releaseOnHook := make(chan struct{})
	var mu sync.Mutex
	var sent []AgentActivity

	hw := NewHookWebhook(HookWebhookOptions{
		Send: func(m Message) {
			mu.Lock()
			sent = append(sent, m.(AgentActivity))
			mu.Unlock()
		},
		OnHook: func(_ string, hook HarnessHook) HookAnswer {
			if hook.Event == "PreToolUse" || hook.Event == toolRuns {
				close(enteredOnHook)
				<-releaseOnHook
			}
			return HookAnswer{}
		},
	})
	defer hw.Close()

	hw.Handle("UserPromptSubmit", mustRawMap(t, `{"prompt":"first"}`), "cmd-race")
	busySeq, busy := hw.BusySeq("cmd-race")
	if !busy {
		t.Fatal("expected busy")
	}

	done := make(chan struct{})
	go func() {
		hw.Handle("PreToolUse", mustRawMap(t, `{"tool_name":"Bash"}`), "cmd-race")
		close(done)
	}()

	<-enteredOnHook
	// Even while PreToolUse is still inside OnHook (before frame send), hookSeq already advanced.
	if hw.InterruptIdle("cmd-race", busySeq) {
		t.Fatal("expected InterruptIdle to lose race against in-flight hook")
	}
	close(releaseOnHook)
	<-done

	mu.Lock()
	if len(sent) != 1 || V(sent[0].State) != StateBusy {
		t.Fatalf("expected only original BUSY frame, got %+v", sent)
	}
	mu.Unlock()
}
