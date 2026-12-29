package workspacemode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// interruptEnv sets up a work (or adhoc) agent in a real PTY whose shell echoes OSC 0 titles
// from a control pipe so tests can drive exact Claude Code terminal title transitions alongside
// session .jsonl entries and hooks.
type interruptEnv struct {
	t        *testing.T
	rt       *AgentRuntime
	hooks    *HookWebhook
	pty      *ptyHarness
	id       string
	oscFIFO  string
	mu       sync.Mutex
	frames   []AgentActivity
	sessionF string
}

func newInterruptEnv(t *testing.T, req AgentStartRequest) *interruptEnv {
	t.Helper()
	env := &interruptEnv{t: t}
	fx := covARSetupRepo(t)
	rt, store, reg, _, _ := covARNewHarness(t, fx, nil, nil, false)
	service := commands.NewCommandService(store, reg, commands.NewCommandLifecycleService(store, nil),
		commands.NewCommandLogService(store, nil), NewDaemonWorkspaceContext("ws-1", nil, nil), nil)
	oscFile := filepath.Join(fx.tmp, "osc.fifo")
	if err := syscall.Mkfifo(oscFile, 0o600); err != nil {
		t.Fatal(err)
	}
	env.oscFIFO = oscFile

	// Background reader inside the PTY copies anything written to oscFile straight to the PTY master
	// immediately (< 1ms) so tests can inject OSC 0/2 sequences deterministically.
	pty := &ptyHarness{
		CommandsAgentCommands: codingagents.NewCommandsAgentCommands(service, reg, store),
		entered:               filepath.Join(fx.tmp, "entered"),
		first:                 `(exec 3<>'` + oscFile + `'; cat <&3) & trap 'kill $! 2>/dev/null' EXIT; `,
	}
	rt.commands, rt.terminalTurns.typist = pty, pty.SendKeystrokes
	rt.interruptPollInterval = 15 * time.Millisecond
	rt.interruptSettle = 60 * time.Millisecond
	rt.interruptWatchTimeout = 2 * time.Second
	t.Cleanup(func() {
		rt.Close()
		reg.TerminateAll()
	})

	hooks := NewHookWebhook(HookWebhookOptions{
		Send: func(m Message) {
			act := rt.Tag(m).(AgentActivity)
			env.mu.Lock()
			env.frames = append(env.frames, act)
			env.mu.Unlock()
		},
		OnHook:     rt.ObserveHook,
		OnActivity: rt.OnActivity,
		IsClaude: func(commandID string) bool {
			cmd, ok := store.Find(commandID)
			return !ok || isClaude(cmd)
		},
	})
	t.Cleanup(hooks.Close)

	rt.inFlight = hooks.InFlight
	rt.busySeq = hooks.BusySeq
	rt.onInterruptIdle = hooks.InterruptIdle
	rt.onDialog = hooks.Report

	if req.AgentID == "" {
		req.AgentID = "one"
	}
	if !req.Adhoc && req.WorkID == "" {
		req.WorkID = "qits-1"
		req.EntityID = "qits-1"
	}
	if req.WrapperBranch == "" {
		req.WrapperBranch = "ticket/qits-1"
	}
	if req.Surface.IsZero() {
		req.Surface = apigen.AgentSurfaceWorkspaceChat
	}
	if req.Mode.IsZero() {
		req.Mode = apigen.AgentLaunchModeInteractive
	}

	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	if req.Mode == apigen.AgentLaunchModeInteractive {
		rt.registry.AwaitOutput(started.CommandID, 0, 5*time.Second)
	}
	agent := rt.agents[req.AgentID]
	sessionFile, _ := rt.sessionFiles.MainFile(agent.directory, agent.sessionID)
	env.sessionF = sessionFile
	if sessionFile != "" {
		if err := os.MkdirAll(filepath.Dir(sessionFile), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if req.Harness == apigen.AgentTypeAgy {
		hooks.Handle("SessionStart", mustRawMap(t, `{"hookEventName":"SessionStart","conversationId":"conv-1"}`), started.CommandID)
	} else {
		sfRaw, _ := json.Marshal(sessionFile)
		hooks.Handle("SessionStart", mustRawMap(t, `{"source":"startup","session_id":"`+agent.sessionID+`","transcript_path":`+string(sfRaw)+`}`), started.CommandID)
	}
	for !rt.terminalTurns.IsStarted(started.CommandID) && req.Mode == apigen.AgentLaunchModeInteractive {
		time.Sleep(time.Millisecond)
	}

	env.rt = rt
	env.hooks = hooks
	env.pty = pty
	env.id = started.CommandID
	return env
}

func (e *interruptEnv) emitOSC(seq string) {
	e.t.Helper()
	f, err := os.OpenFile(e.oscFIFO, os.O_WRONLY, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := f.WriteString(seq); err != nil {
		f.Close()
		e.t.Fatal(err)
	}
	f.Close()
}

func (e *interruptEnv) waitTitle(want string) uint64 {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		title, seq := e.rt.registry.TerminalTitle(e.id)
		if title == want && seq > 0 {
			return seq
		}
		time.Sleep(10 * time.Millisecond)
	}
	title, seq := e.rt.registry.TerminalTitle(e.id)
	e.t.Fatalf("timed out waiting for title %q, got (%q, %d)", want, title, seq)
	return 0
}

func (e *interruptEnv) appendJSONL(lines ...string) {
	e.t.Helper()
	f, err := os.OpenFile(e.sessionF, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			f.Close()
			e.t.Fatal(err)
		}
	}
	f.Close()
}

func (e *interruptEnv) hook(event, body string) {
	e.t.Helper()
	e.hooks.Handle(event, mustRawMap(e.t, "{"+body+"}"), e.id)
}

func (e *interruptEnv) prompt(text string) {
	e.t.Helper()
	raw, _ := json.Marshal(text)
	sfRaw, _ := json.Marshal(e.sessionF)
	e.hook("UserPromptSubmit", `"prompt":`+string(raw)+`,"transcript_path":`+string(sfRaw))
}

func (e *interruptEnv) interruptFrames() []AgentActivity {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []AgentActivity
	for _, f := range e.frames {
		if V(f.HookEvent) == "Interrupt" {
			out = append(out, f)
		}
	}
	return out
}

func (e *interruptEnv) waitInterruptIdle() AgentActivity {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := e.interruptFrames(); len(got) > 0 {
			return got[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("timed out waiting for Interrupt IDLE frame")
	return AgentActivity{}
}

func (e *interruptEnv) waitPersonIdle() {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.rt.mu.Lock()
		p := &e.rt.agents["one"].person
		idle := p.idle && p.atPrompt == e.id
		e.rt.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("timed out waiting for personTurns to become idle")
}

// AC 1, 3: Interrupt before first answer (empty .jsonl) becomes IDLE via OSC title and takes next message.
func TestInterruptIdleViaOSCTitleBeforeFirstAnswer(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.emitOSC("\x1b]0;◐ Thinking\x07")
	e.waitTitle("◐ Thinking")
	// A message of the platform: a person's prompt would be their draft now (qits-5775).
	if res, err := e.rt.Say("one", "m-first", "first"); err != nil || res.State != apigen.AgentMessageStateTyped.String() {
		t.Fatalf("Say: %+v %v", res, err)
	}
	e.prompt("first")
	if !e.hooks.InFlight(e.id) {
		t.Fatal("expected BUSY / InFlight after prompt")
	}

	out, err := e.rt.Interrupt("one")
	if err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("Interrupt: %v %v", out, err)
	}
	// Claude switches OSC 0 title to idle sparkle without writing to .jsonl.
	e.emitOSC("\x1b]0;✳ Claude Code\x07")

	act := e.waitInterruptIdle()
	if V(act.State) != StateIdle || V(act.HookEvent) != "Interrupt" ||
		act.AwaitingInput == nil || !*act.AwaitingInput ||
		act.BackgroundWork == nil || *act.BackgroundWork {
		t.Fatalf("unexpected Interrupt activity: %+v", act)
	}
	if e.hooks.InFlight(e.id) {
		t.Fatal("expected InFlight false after interrupt idle")
	}
	e.waitPersonIdle()

	e.rt.mu.Lock()
	idleSince := e.rt.agents["one"].hooksOf(e.id).idleSince
	bg := e.rt.agents["one"].person.background
	e.rt.mu.Unlock()
	if idleSince.IsZero() {
		t.Fatal("expected agent.hooks.idleSince to be set")
	}
	if !bg {
		t.Fatal("expected personTurns.background to remain true after interrupt")
	}

	// Next message is delivered cleanly immediately.
	res, err := e.rt.Say("one", "m-next", "second prompt")
	if err != nil || res.State != apigen.AgentMessageStateTyped.String() {
		t.Fatalf("Say after interrupt idle: %+v %v", res, err)
	}
}

// AC 4: Interrupt after partial answer, during tool call, or with background shell becomes IDLE;
// AC 8: YieldIdle still refuses with BACKGROUND_WORK after interrupt.
func TestInterruptIdleViaTranscriptAndYieldIdleRefusesBackgroundWork(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.rt.restSettle = 10 * time.Millisecond
	e.prompt("run tool")
	e.appendJSONL(
		`{"type":"user","uuid":"u1","parentUuid":null,"message":{"content":"run tool"}}`,
		`{"type":"assistant","uuid":"u2","parentUuid":"u1","message":{"content":[{"type":"text","text":"running bash"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"interrupted"}]}}`,
	)

	out, err := e.rt.Interrupt("one")
	if err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("Interrupt: %v %v", out, err)
	}
	e.appendJSONL(`{"type":"user","message":{"content":"[Request interrupted by user for tool use]"}}`)

	e.waitInterruptIdle()
	e.waitPersonIdle()
	time.Sleep(30 * time.Millisecond) // past restSettle

	e.rt.mu.Lock()
	sid := e.rt.agents["one"].sessionID
	e.rt.mu.Unlock()
	yielded, waits, err := e.rt.YieldIdle("one", sid)
	if err != nil || yielded || waits != apigen.AgentNotAtRestReasonBackgroundWork {
		t.Fatalf("YieldIdle after interrupt: yielded=%v waits=%s err=%v, want BACKGROUND_WORK", yielded, waits, err)
	}
}

// AC 4: Interrupt closing a main AskUserQuestion / PermissionRequest dialog (before 6s Notification)
// transitions BUSY -> IDLE via .jsonl even when OSC title was already ✳ before Esc.
func TestInterruptClosingMainDialogTransitionsToIdleViaTranscript(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.emitOSC("\x1b]0;✳ Claude Code\x07")
	e.waitTitle("✳ Claude Code")
	e.prompt("ask user")
	e.hook("PermissionRequest", `{"tool_name":"AskUserQuestion"}`[1:len(`{"tool_name":"AskUserQuestion"}`)-1])

	// Before Notification arrives, HookWebhook is still BUSY and title is already ✳.
	if _, busy := e.hooks.BusySeq(e.id); !busy {
		t.Fatal("expected BUSY before Notification")
	}

	out, err := e.rt.Interrupt("one")
	if err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("Interrupt: %v %v", out, err)
	}
	e.appendJSONL(
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"cancelled"}]}}`,
		`{"type":"user","message":{"content":"[Request interrupted by user for tool use]"}}`,
	)

	e.waitInterruptIdle()
	e.waitPersonIdle()
	if e.hooks.InFlight(e.id) {
		t.Fatal("expected InFlight false after closing main dialog")
	}
}

// AC 2, 5: Queued prompt continuing after Esc stays BUSY.
func TestInterruptWithQueuedPromptStaysBusy(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.emitOSC("\x1b]0;◐ First\x07")
	e.waitTitle("◐ First")
	e.prompt("first")
	e.appendJSONL(`{"type":"queue-operation","operation":"enqueue","content":"queued"}`)

	out, err := e.rt.Interrupt("one")
	if err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("Interrupt: %v %v", out, err)
	}
	// Claude writes dequeue + interrupted + queued user + api-request within ~30ms and keeps spinning.
	e.appendJSONL(
		`{"type":"queue-operation","operation":"dequeue"}`,
		`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
		`{"type":"user","message":{"content":"queued"}}`,
		`{"type":"api-request"}`,
	)
	e.emitOSC("\x1b]0;◑ Queued\x07")

	time.Sleep(200 * time.Millisecond)
	if got := e.interruptFrames(); len(got) != 0 {
		t.Fatalf("expected no Interrupt IDLE frame when queued prompt continues, got %+v", got)
	}
	if !e.hooks.InFlight(e.id) {
		t.Fatal("expected agent to remain BUSY / InFlight")
	}
}

// AC 2, 5: Ignored Esc while spinner keeps running stays BUSY.
func TestIgnoredEscWithActiveSpinnerStaysBusy(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.emitOSC("\x1b]0;◐ Working\x07")
	e.waitTitle("◐ Working")
	e.prompt("first")

	out, err := e.rt.Interrupt("one")
	if err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("Interrupt: %v %v", out, err)
	}
	// Spinner keeps ticking, never shows ✳.
	e.emitOSC("\x1b]0;◑ Working\x07")
	time.Sleep(250 * time.Millisecond)

	if got := e.interruptFrames(); len(got) != 0 {
		t.Fatalf("expected no Interrupt IDLE frame while spinning, got %+v", got)
	}
	if !e.hooks.InFlight(e.id) {
		t.Fatal("expected agent to remain BUSY / InFlight")
	}
}

// AC 5: New hook during settle aborts watch and stays BUSY.
func TestNewHookDuringSettleAbortsInterruptIdle(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.rt.interruptSettle = 150 * time.Millisecond
	e.emitOSC("\x1b]0;◐ Working\x07")
	e.waitTitle("◐ Working")
	e.prompt("first")

	if _, err := e.rt.Interrupt("one"); err != nil {
		t.Fatal(err)
	}
	e.emitOSC("\x1b]0;✳ Claude Code\x07")
	e.waitTitle("✳ Claude Code")
	// Before 150ms settle finishes, a new hook arrives.
	time.Sleep(30 * time.Millisecond)
	e.hook("PreToolUse", `"tool_name":"Read"`)

	time.Sleep(250 * time.Millisecond)
	if got := e.interruptFrames(); len(got) != 0 {
		t.Fatalf("expected new hook to abort interrupt idle, got %+v", got)
	}
	if !e.hooks.InFlight(e.id) {
		t.Fatal("expected agent to remain BUSY")
	}
}

// AC 5: Open subagent dialog prevents IDLE transition.
func TestOpenSubagentDialogStaysBusy(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.emitOSC("\x1b]0;◐ Working\x07")
	e.waitTitle("◐ Working")
	e.prompt("first")
	e.hook("PermissionRequest", `"agent_id":"sub-1","tool_name":"Bash"`)

	if _, err := e.rt.Interrupt("one"); err != nil {
		t.Fatal(err)
	}
	e.emitOSC("\x1b]0;✳ Claude Code\x07")
	e.appendJSONL(`{"type":"user","message":{"content":"[Request interrupted by user]"}}`)

	time.Sleep(200 * time.Millisecond)
	if got := e.interruptFrames(); len(got) != 0 {
		t.Fatalf("expected subagent dialog to block interrupt idle, got %+v", got)
	}
	if !e.hooks.InFlight(e.id) {
		t.Fatal("expected agent to remain BUSY with open subagent dialog")
	}
}

// AC 6: Duplicate interrupt during settle preserves pre-Esc titleSeqBefore and emits at most one IDLE frame;
// interrupting an idle agent is a no-op.
func TestDuplicateInterruptDuringSettleAndInterruptingIdleAgent(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{})
	e.rt.interruptSettle = 100 * time.Millisecond
	e.emitOSC("\x1b]0;◐ Working\x07")
	e.waitTitle("◐ Working")

	// Interrupting an idle agent (right after SessionStart) is a no-op.
	if out, err := e.rt.Interrupt("one"); err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("Interrupt on idle: %v %v", out, err)
	}
	e.emitOSC("\x1b]0;✳ Claude Code\x07")
	time.Sleep(180 * time.Millisecond)
	if got := e.interruptFrames(); len(got) != 0 {
		t.Fatalf("expected no Interrupt frame on already-idle agent, got %+v", got)
	}

	// Start a turn, interrupt once, emit ✳ title, then interrupt a second time during settle.
	e.emitOSC("\x1b]0;◐ Turn 2\x07")
	e.waitTitle("◐ Turn 2")
	e.prompt("second")

	if _, err := e.rt.Interrupt("one"); err != nil {
		t.Fatal(err)
	}
	e.emitOSC("\x1b]0;✳ Claude Code\x07")
	e.waitTitle("✳ Claude Code")

	// Second interrupt arrives AFTER ✳ title was already emitted, during the settle window.
	time.Sleep(25 * time.Millisecond)
	if _, err := e.rt.Interrupt("one"); err != nil {
		t.Fatal(err)
	}

	e.waitInterruptIdle()
	time.Sleep(200 * time.Millisecond)
	if got := e.interruptFrames(); len(got) != 1 {
		t.Fatalf("expected exactly 1 Interrupt IDLE frame across duplicate interrupts, got %d", len(got))
	}
}

// AC 7: Person drafts stay protected after an interrupt (both person-initiated Esc and server Interrupt).
func TestPersonDraftStaysProtectedAfterInterruptIdle(t *testing.T) {
	t.Run("draft in line during server interrupt", func(t *testing.T) {
		e := newInterruptEnv(t, AgentStartRequest{})
		e.emitOSC("\x1b]0;◐ Working\x07")
		e.waitTitle("◐ Working")
		e.prompt("first")

		// Person types a draft while agent is working.
		e.rt.registry.PersonInput(e.id, []byte("my unsent draft"))
		if !e.rt.registry.HasDraft(e.id) {
			t.Fatal("expected HasDraft true")
		}

		if _, err := e.rt.Interrupt("one"); err != nil {
			t.Fatal(err)
		}
		e.emitOSC("\x1b]0;✳ Claude Code\x07")
		e.waitInterruptIdle()
		e.waitPersonIdle()

		// Draft is untouched: Say answers HELD DRAFT and Turn("/compact") returns 503.
		if !e.rt.registry.HasDraft(e.id) {
			t.Fatal("expected HasDraft to remain true after interrupt idle")
		}
		res, err := e.rt.Say("one", "m1", "next")
		if err != nil || res.State != apigen.AgentMessageStateHeld.String() || res.Reason != apigen.AgentTurnResultReasonDraft.String() {
			t.Fatalf("Say with draft: %+v %v, want HELD DRAFT", res, err)
		}
		turnRes, turnErr := e.rt.Turn("one", "/compact")
		assertTurn503(t, turnRes, turnErr, e.pty.launches)
	})

	t.Run("person Esc in browser terminal", func(t *testing.T) {
		e := newInterruptEnv(t, AgentStartRequest{})
		e.emitOSC("\x1b]0;◐ Working\x07")
		e.waitTitle("◐ Working")
		e.prompt("first")

		e.rt.registry.PersonInput(e.id, []byte("\x1b"))
		e.emitOSC("\x1b]0;✳ Claude Code\x07")
		e.waitInterruptIdle()
		e.waitPersonIdle()

		if !e.rt.registry.HasDraft(e.id) {
			t.Fatal("expected HasDraft true after person Esc")
		}
		res, err := e.rt.Say("one", "m1", "next")
		if err != nil || res.State != apigen.AgentMessageStateHeld.String() || res.Reason != apigen.AgentTurnResultReasonDraft.String() {
			t.Fatalf("Say after person Esc: %+v %v, want HELD DRAFT", res, err)
		}
		turnRes, turnErr := e.rt.Turn("one", "/compact")
		assertTurn503(t, turnRes, turnErr, e.pty.launches)
	})
}

// Ad-hoc agent with a held message retries and types it after server interrupt transitions to IDLE.
func TestAdhocAgentRetriesHeldTurnAfterInterruptIdle(t *testing.T) {
	e := newInterruptEnv(t, AgentStartRequest{Adhoc: true})
	e.rt.heldTurnRetry = 20 * time.Millisecond
	e.emitOSC("\x1b]0;◐ Working\x07")
	e.waitTitle("◐ Working")
	e.prompt("first")

	res, err := e.rt.Say("one", "m-held", "queued for adhoc")
	if err != nil || res.State != apigen.AgentMessageStateHeld.String() {
		t.Fatalf("expected adhoc Say while busy to be HELD, got %+v %v", res, err)
	}

	if _, err := e.rt.Interrupt("one"); err != nil {
		t.Fatal(err)
	}
	e.emitOSC("\x1b]0;✳ Claude Code\x07")
	e.waitInterruptIdle()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(strings.Join(e.pty.lines(), "\n"), "queued for adhoc") {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected held turn to be typed after interrupt idle, got lines %q", e.pty.lines())
}

// AC 9: Antigravity, Kimi, and CHAT harnesses are unaffected by the post-interrupt watcher.
func TestNonClaudeAndChatHarnessesUnaffectedByInterruptIdle(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  AgentStartRequest
	}{
		{name: "Antigravity", req: AgentStartRequest{Harness: apigen.AgentTypeAgy}},
		{name: "Kimi", req: AgentStartRequest{Harness: apigen.AgentTypeKimi}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newInterruptEnv(t, tc.req)
			e.emitOSC("\x1b]0;◐ Working\x07")
			e.waitTitle("◐ Working")
			if tc.req.Harness == apigen.AgentTypeAgy {
				e.hooks.Handle("PreInvocation", mustRawMap(t, `{"hookEventName":"PreInvocation","conversationId":"conv-1"}`), e.id)
			} else {
				e.prompt("first")
			}

			if out, err := e.rt.Interrupt("one"); err != nil || out != InterruptOutcomeInterrupted {
				t.Fatalf("Interrupt: %v %v", out, err)
			}
			e.emitOSC("\x1b]0;✳ Idle\x07")
			time.Sleep(200 * time.Millisecond)

			if got := e.interruptFrames(); len(got) != 0 {
				t.Fatalf("expected no Interrupt IDLE frame for %s, got %+v", tc.name, got)
			}
		})
	}

	t.Run("CHAT", func(t *testing.T) {
		e := newInterruptEnv(t, AgentStartRequest{Mode: apigen.AgentLaunchModeChat})
		e.prompt("first")
		if out, err := e.rt.Interrupt("one"); err != nil || out != InterruptOutcomeNotTerminal {
			t.Fatalf("expected NotTerminal for CHAT, got %v %v", out, err)
		}
		if got := e.interruptFrames(); len(got) != 0 {
			t.Fatalf("expected no Interrupt IDLE frame for CHAT, got %+v", got)
		}
	})
}

func TestTranscriptShipperObserveReturnsTrueOnInterrupt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shipper := NewTranscriptShipper(nil, nil, []string{root})
	act := AgentActivity{
		CommandID:      S("cmd-1"),
		SessionID:      S("3f2504e0-4f89-11d3-9a0c-0305e82c3301"),
		State:          S(StateIdle),
		HookEvent:      S("Interrupt"),
		TranscriptPath: S(path),
	}
	if !shipper.Observe(act) {
		t.Fatal("expected TranscriptShipper.Observe to return true for HookEvent=Interrupt")
	}
}
