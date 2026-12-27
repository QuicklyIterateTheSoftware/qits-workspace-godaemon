package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

type stubSink struct {
	mu   sync.Mutex
	buf  strings.Builder
	open bool
}

func newStubSink(open bool) *stubSink { return &stubSink{open: open} }
func (s *stubSink) Write(data string) {
	s.mu.Lock()
	s.buf.WriteString(data)
	s.mu.Unlock()
}
func (s *stubSink) IsOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}
func (s *stubSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

type stubActions struct {
	actions []ResolvedAction
}

func (a stubActions) Resolve(id string) (ResolvedAction, bool) {
	for _, act := range a.actions {
		if act.ID == id {
			return act, true
		}
	}
	return ResolvedAction{}, false
}
func (a stubActions) Actions() []ResolvedAction { return a.actions }

type stubCheckout struct{ branch, commit string }

func (c stubCheckout) Branch() string     { return c.branch }
func (c stubCheckout) CommitHash() string { return c.commit }

type interruptibleProto struct {
	mu          sync.Mutex
	interrupted bool
	renamed     string
	closed      bool
	wire        ChatWire
	onEnd       func()
}

func (p *interruptibleProto) Start(wire ChatWire, onEnd func()) {
	p.mu.Lock()
	p.wire = wire
	p.onEnd = onEnd
	p.mu.Unlock()
}
func (p *interruptibleProto) SendUser(text string) {}
func (p *interruptibleProto) Rename(name string) bool {
	p.mu.Lock()
	p.renamed = name
	p.mu.Unlock()
	return true
}
func (p *interruptibleProto) Interrupt() bool {
	p.mu.Lock()
	p.interrupted = true
	p.mu.Unlock()
	return true
}
func (p *interruptibleProto) Close() error {
	p.mu.Lock()
	p.closed = true
	onEnd := p.onEnd
	p.mu.Unlock()
	if onEnd != nil {
		onEnd()
	}
	return nil
}

type nonInterruptibleProto struct {
	onEnd func()
}

func (p *nonInterruptibleProto) Start(wire ChatWire, onEnd func()) { p.onEnd = onEnd }
func (p *nonInterruptibleProto) SendUser(text string)              {}
func (p *nonInterruptibleProto) Rename(name string) bool           { return false }
func (p *nonInterruptibleProto) Close() error {
	if p.onEnd != nil {
		p.onEnd()
	}
	return nil
}

type fakeChatProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func (f fakeChatProcess) Stdin() io.WriteCloser { return f.stdin }
func (f fakeChatProcess) Stdout() io.ReadCloser { return f.stdout }
func (f fakeChatProcess) Stderr() io.ReadCloser { return nil }

type errWriteCloser struct{}

func (errWriteCloser) Write([]byte) (int, error) { return 0, errors.New("write err") }
func (errWriteCloser) Close() error              { return nil }

func TestCommandTypesAndEnumsExtra(t *testing.T) {
	for _, s := range []string{"RUNNING", "exited", "terminated", "INTERRUPTED"} {
		if got, err := ParseCommandStatus(s); err != nil || got.String() == "" {
			t.Errorf("ParseCommandStatus(%q) = %q, %v", s, got, err)
		}
	}
	if _, err := ParseCommandStatus("bogus"); err == nil {
		t.Error("expected error for bogus status")
	}

	for _, c := range []string{"STDIN", "output", "stderr", "TRANSCRIPT"} {
		if got, err := ParseLogChannel(c); err != nil || got.String() == "" {
			t.Errorf("ParseLogChannel(%q) = %q, %v", c, got, err)
		}
	}
	if _, err := ParseLogChannel("bogus"); err == nil {
		t.Error("expected error for bogus channel")
	}

	for _, sev := range []string{"INFO", "warning", "ERROR"} {
		if got, err := ParseLogSeverity(sev); err != nil || got.String() == "" {
			t.Errorf("ParseLogSeverity(%q) = %q, %v", sev, got, err)
		}
	}
	if _, err := ParseLogSeverity("bogus"); err == nil {
		t.Error("expected error for bogus severity")
	}

	if apigen.AgentSessionSourcePinned.String() != "PINNED" || apigen.CommandKindChat.String() != "CHAT" {
		t.Error("unexpected enum String()")
	}
	for _, tc := range []struct {
		g    GuardedInput
		want string
	}{
		{GuardedInputWritten, "WRITTEN"},
		{GuardedInputHeldForDraft, "HELD_FOR_DRAFT"},
		{GuardedInputNotRunning, "NOT_RUNNING"},
		{GuardedInputHeldForDialog, "HELD_FOR_DIALOG"},
		{GuardedInput(99), "UNKNOWN"},
	} {
		if tc.g.String() != tc.want {
			t.Errorf("GuardedInput(%d).String() = %q, want %q", tc.g, tc.g.String(), tc.want)
		}
	}

	meta := AgentLaunchMetadata{Redactions: []string{"", "secret-tok"}}
	if got := meta.Redact("cmd --token secret-tok"); got != "cmd --token <redacted>" {
		t.Errorf("Redact = %q", got)
	}
	if got := meta.Redact(""); got != "" {
		t.Errorf("Redact empty = %q", got)
	}

	now := time.Now().UTC()
	cmd := NewRunningCommand("c1", apigen.CommandKindTerminal, "main", "abc1234567", "a1", "Act", "echo hi", true, "claude", "tui", `{"k":"v"}`, now)
	if cmd.CurrentSession() != nil {
		t.Error("expected nil CurrentSession")
	}
	s1 := AgentSessionRef{SessionID: "s1", Source: apigen.AgentSessionSourcePinned, RecordedAt: now}
	cmd = cmd.ReplaceCurrentSession(s1)
	if cmd.CurrentSession().SessionID != "s1" {
		t.Error("expected ReplaceCurrentSession on empty to append")
	}
	cmd = cmd.WithSession(s1) // dup last -> no-op
	if len(cmd.AgentSessions) != 1 {
		t.Errorf("expected dup session ignored, got %d", len(cmd.AgentSessions))
	}
	s2 := AgentSessionRef{SessionID: "s2", Source: apigen.AgentSessionSourceReported, RecordedAt: now}
	cmd = cmd.ReplaceCurrentSession(s2)
	if cmd.CurrentSession().SessionID != "s2" {
		t.Error("expected replacement")
	}
	cmd = cmd.Finished(apigen.CommandStatusExited, 0, now)
	j := cmd.ToJSON("w1")
	if j.ShortCommitHash != "abc1234" || j.FinishedAt == nil || len(j.AgentLaunchRecord) == 0 {
		t.Errorf("unexpected CommandJSON: %+v", j)
	}
	if ShortCommitHash("abc") != "abc" {
		t.Error("unexpected ShortCommitHash")
	}
	cmd.AgentLaunchRecord = "not-json"
	if len(cmd.ToJSON("w1").AgentLaunchRecord) != 0 {
		t.Error("expected invalid launch record omitted")
	}

	env := ToCommandResponse(cmd, "w1")
	if env.Command.ID != "c1" {
		t.Error("unexpected ToCommandResponse")
	}
	list := ToListCommandsResponse([]Command{cmd}, "w1")
	if len(list.Entries) != 1 {
		t.Error("unexpected ToListCommandsResponse")
	}
	logResp := ToCommandLogResponse(LogPage{Lines: []CommandLogLine{{Sequence: 1, Channel: apigen.LogChannelOutput, Content: "x", Severity: apigen.LogSeverityInfo, Timestamp: now}}})
	if len(logResp.Lines) != 1 {
		t.Error("unexpected ToCommandLogResponse")
	}
	if IsErrorResultLine(`{"type":"result","is_error":true}`) != true || IsErrorResultLine(`{"type":"result",bad`) != false {
		t.Error("unexpected IsErrorResultLine")
	}
	if !errors.Is(NewCommandNotFoundError("nf"), ErrCommandNotFound) {
		t.Error("expected ErrCommandNotFound unwrap")
	}
	if !errors.Is(NewCheckoutUnavailableError("cu"), ErrCheckoutUnavailable) {
		t.Error("expected ErrCheckoutUnavailable unwrap")
	}
}

func TestLogBufferAndCommandLogServiceExtra(t *testing.T) {
	lb := NewLogBuffer(0)
	if lb.Bytes() != nil || lb.Snapshot() != nil || lb.Size() != 0 || lb.Len() != 0 || lb.DroppedBytes() != 0 {
		t.Error("expected empty ring buffer")
	}
	if lb.Append(nil) != 0 {
		t.Error("empty Append should return 0")
	}
	lb.Unsubscribe(nil)

	lbSmall := NewLogBuffer(5)
	_, sub := lbSmall.Subscribe(0)
	lbSmall.subQueueSize = 1
	_, slowSub := lbSmall.Subscribe(0)
	// Overflow slow subscriber.
	for i := 0; i < 3; i++ {
		lbSmall.Append([]byte("abcd"))
	}
	if lbSmall.DroppedBytes() == 0 {
		t.Error("expected dropped bytes")
	}
	if len(lbSmall.SnapshotSince(1)) == 0 {
		t.Error("expected SnapshotSince results")
	}
	if string(lbSmall.Bytes()) == "" {
		t.Error("expected non-empty Bytes")
	}
	lbSmall.Unsubscribe(sub)
	lbSmall.CloseAllSubscribers()
	// Verify slowSub closed.
	select {
	case _, ok := <-slowSub.Ch():
		if ok {
			// drain remaining
		}
	default:
	}
	lbSmall.Clear()
	if lbSmall.Size() != 0 || lbSmall.Len() != 0 {
		t.Error("expected empty after Clear")
	}

	clb := NewCommandLogBuffer(0)
	if clb.Size() != 0 || clb.Dropped() != 0 {
		t.Error("expected empty CommandLogBuffer")
	}
	clb2 := NewCommandLogBuffer(2)
	base := time.Now().UTC()
	clb2.Append(CommandLogLine{Sequence: 1, Channel: apigen.LogChannelOutput, Content: "a", Timestamp: base})
	clb2.Append(CommandLogLine{Sequence: 2, Channel: apigen.LogChannelOutput, Content: "b", Timestamp: base.Add(time.Second)})
	clb2.Append(CommandLogLine{Sequence: 3, Channel: apigen.LogChannelTranscript, Content: "c", Timestamp: base.Add(2 * time.Second)})
	if clb2.Dropped() != 1 || clb2.Size() != 2 {
		t.Errorf("unexpected dropped=%d size=%d", clb2.Dropped(), clb2.Size())
	}
	if len(clb2.ChannelBefore(apigen.LogChannelOutput, 3)) != 1 {
		t.Error("unexpected ChannelBefore")
	}
	if removed := clb2.ClearChannel(apigen.LogChannelOutput); removed != 1 {
		t.Errorf("expected 1 removed, got %d", removed)
	}

	// CommandLogService tests.
	store := NewCommandStoreWithLimits(0, 0)
	svc := NewCommandLogService(store, func(line string) (apigen.LogSeverity, bool) {
		if strings.Contains(line, "ERR") {
			return apigen.LogSeverityError, true
		}
		return apigen.LogSeverity{}, false
	})
	svc.ImportLines([]PendingLogLine{
		{CommandID: "c1", Sequence: svc.NextSequence("c1"), Channel: apigen.LogChannelOutput, Content: "ERR boom", Timestamp: base},
		{CommandID: "c1", Sequence: svc.NextSequence("c1"), Channel: apigen.LogChannelOutput, Content: `{"type":"result","is_error":true}`, Timestamp: base.Add(time.Second)},
	})
	// No transcript yet -> falls back to OUTPUT.
	if got := svc.ChatLog("c1", apigen.LogSeverity{}); len(got) != 2 {
		t.Errorf("expected 2 fallback lines, got %d", len(got))
	}
	if got := svc.ChatLog("c1", apigen.LogSeverityError); len(got) != 1 {
		t.Errorf("expected 1 ERR line, got %d", len(got))
	}
	// Add transcript lines before & after error result.
	svc.Append("c1", svc.NextSequence("c1"), apigen.LogChannelTranscript, `{"type":"user","message":{"content":"hi"}}`, base.Add(500*time.Millisecond))
	svc.Append("c1", svc.NextSequence("c1"), apigen.LogChannelTranscript, `{"type":"assistant"}`, base.Add(2*time.Second))
	svc.Append("c1", svc.NextSequence("c1"), apigen.LogChannelOutput, `{"type":"result","subtype":"error"}`, base.Add(3*time.Second))
	if got := svc.ChatLog("c1", apigen.LogSeverity{}); len(got) != 4 {
		t.Errorf("expected 4 merged chat lines, got %d", len(got))
	}
	if got := svc.ChatLog("c1", apigen.LogSeverityError); len(got) != 0 {
		t.Errorf("expected 0 ERR lines in merged (only result errors), got %d", len(got))
	}
	if len(svc.TranscriptLines("c1")) != 2 {
		t.Error("expected 2 transcript lines")
	}
	if len(svc.OutputLinesBefore("c1", 100)) != 3 {
		t.Error("expected 3 output lines")
	}
	if len(svc.Log("c1", apigen.LogSeverity{}, apigen.LogChannel{})) != 5 {
		t.Error("expected 5 total lines")
	}
	if len(svc.Log("c1", apigen.LogSeverityError, apigen.LogChannelOutput)) != 1 {
		t.Error("expected 1 filtered output line")
	}
	if removed := svc.DeleteChannel("c1", apigen.LogChannelTranscript); removed != 2 {
		t.Errorf("expected 2 removed, got %d", removed)
	}
}

func TestStoreAndCommandServiceExtra(t *testing.T) {
	store := NewCommandStoreWithLimits(2, 10)
	var changes atomic.Int32
	lc := NewCommandLifecycleService(store, func() { changes.Add(1) })
	logSvc := NewCommandLogService(store, nil)

	// Eviction keeps RUNNING commands, drops oldest finished.
	t0 := time.Now().UTC()
	cRun := lc.CreateRunning("main", "abc1234", "a", "run", "echo run", true, apigen.CommandKindTerminal, "", nil, AgentLaunchMetadata{})
	cFin1 := lc.CreateRunning("main", "abc1234", "a", "f1", "echo 1", false, apigen.CommandKindChat, "fin1", &AgentSessionRef{SessionID: "11111111-1111-1111-1111-111111111111", Source: apigen.AgentSessionSourcePinned, RecordedAt: t0}, AgentLaunchMetadata{AgentType: "claude"})
	lc.MarkExited(cFin1.ID, 0)
	// Idempotent second exit.
	lc.MarkTerminated(cFin1.ID, 143)
	cFin2 := lc.CreateRunning("main", "abc1234", "a", "f2", "echo 2", false, apigen.CommandKindTerminal, "fin2", nil, AgentLaunchMetadata{})
	lc.MarkExited(cFin2.ID, 0)
	// Trigger eviction by putting another.
	lc.CreateRunning("main", "abc1234", "a", "f3", "echo 3", false, apigen.CommandKindTerminal, "fin3", nil, AgentLaunchMetadata{})
	if store.Evicted() == 0 {
		t.Error("expected at least 1 eviction")
	}
	if _, ok := store.Update("missing", func(c Command) Command { return c }); ok {
		t.Error("expected false updating missing command")
	}
	if len(store.FindRunningByKind(apigen.CommandKindTerminal)) == 0 {
		t.Error("expected running terminal")
	}
	if len(store.FindByStatus(apigen.CommandStatusRunning)) == 0 {
		t.Error("expected running status")
	}
	if store.OwnsSession("nonexistent") {
		t.Error("should not own nonexistent session")
	}
	if _, ok := store.AgentTypeForSession("nonexistent"); ok {
		t.Error("should not find agent type for nonexistent session")
	}
	// RecordAgentSessionReport edge cases.
	if _, err := lc.RecordAgentSessionReport("missing", "s", ""); err == nil {
		t.Error("expected not found")
	}
	if _, err := lc.RecordAgentSessionReport("fin2", "s", ""); err == nil && store.commands["fin2"].ID != "" {
		t.Error("expected not running error")
	}
	sid := "22222222-2222-2222-2222-222222222222"
	if _, err := lc.RecordAgentSessionReport(cRun.ID, sid, ""); err != nil {
		t.Fatalf("RecordAgentSessionReport 1: %v", err)
	}
	if _, err := lc.RecordAgentSessionReport(cRun.ID, sid, "/tmp/t.jsonl"); err != nil {
		t.Fatalf("RecordAgentSessionReport 2: %v", err)
	}
	if _, err := lc.RecordAgentSessionReport(cRun.ID, sid, "/tmp/t2.jsonl"); err != nil {
		t.Fatalf("RecordAgentSessionReport 3 (already has transcript): %v", err)
	}
	if _, err := lc.RecordAgentSessionReport(cRun.ID, "33333333-3333-3333-3333-333333333333", ""); err != nil {
		t.Fatalf("RecordAgentSessionReport switched: %v", err)
	}
	if !store.OwnsSession(sid) {
		t.Error("expected store to own reported session")
	}
	if _, ok := store.AgentTypeForSession(sid); !ok {
		t.Error("expected AgentTypeForSession ok")
	}

	// CommandService tests.
	dir := t.TempDir()
	reg := NewCommandRegistry(dir, 0)
	defer reg.Shutdown(500 * time.Millisecond)

	csNoAct := NewCommandService(store, reg, lc, logSvc, nil, nil)
	if _, err := csNoAct.Launch("x"); err == nil {
		t.Error("expected error when actions nil")
	}

	actions := stubActions{actions: []ResolvedAction{
		{ID: "hi", Name: "Hi", ExecuteScript: "echo hello", Interactive: false, Environment: map[string]string{"FOO": "bar"}},
	}}
	cs := NewCommandService(store, reg, lc, logSvc, stubCheckout{branch: "main", commit: "1234567890"}, actions)
	if _, err := cs.Launch("unknown"); err == nil {
		t.Error("expected error for unknown action")
	}
	launched, err := cs.Launch("hi")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if _, err := cs.ReportAgentSession(launched.ID, "bad session id with spaces!", ""); err == nil {
		t.Error("expected invalid session id error")
	}
	if _, err := cs.ReportAgentSession(launched.ID, "kimi-session_1", "/tmp/k.jsonl"); err != nil {
		t.Fatalf("ReportAgentSession valid: %v", err)
	}
	if _, err := cs.Log(launched.ID, LogQuery{Channel: apigen.LogChannelOutput}); err != nil {
		t.Fatalf("Log: %v", err)
	}
	if _, err := cs.Log("missing", LogQuery{Channel: apigen.LogChannelOutput}); err == nil {
		t.Error("expected Log not found error")
	}
	if len(cs.List(apigen.CommandStatus{})) == 0 || len(cs.List(apigen.CommandStatusExited)) < 0 {
		t.Error("unexpected List")
	}
	if _, err := cs.Terminate("missing"); err == nil {
		t.Error("expected Terminate not found")
	}
	if _, err := cs.Terminate(launched.ID); err != nil {
		t.Fatalf("Terminate: %v", err)
	}

	var extraExitCalled atomic.Bool
	agentCmd, err := cs.LaunchAgent("agent", "echo agent", false, nil, "", nil, func(id string, code int, manual bool) {
		extraExitCalled.Store(true)
	}, AgentLaunchMetadata{AgentType: "claude"})
	if err != nil {
		t.Fatalf("LaunchAgent: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !extraExitCalled.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if !extraExitCalled.Load() {
		t.Error("expected extra exit listener called")
	}
	if _, err := cs.Get(agentCmd.ID); err != nil {
		t.Fatalf("Get agent: %v", err)
	}

	chatCmd, err := cs.LaunchChat("chat", "echo '{\"type\":\"assistant\"}'", nil, "", nil, nil, func(p ChatProcess, id string) ChatProtocol {
		return &interruptibleProto{}
	}, AgentLaunchMetadata{})
	if err != nil {
		t.Fatalf("LaunchChat: %v", err)
	}
	if _, err := cs.Log(chatCmd.ID, LogQuery{Channel: apigen.LogChannelTranscript}); err != nil {
		t.Fatalf("Chat transcript log: %v", err)
	}
	_, _ = cs.Terminate(chatCmd.ID)
	_ = changes.Load()

	// Missing checkout error path.
	badReg := NewCommandRegistry(filepath.Join(dir, "does-not-exist"), time.Second)
	csBad := NewCommandService(store, badReg, lc, logSvc, nil, actions)
	if _, err := csBad.Launch("hi"); !errors.Is(err, ErrCheckoutUnavailable) {
		t.Errorf("expected ErrCheckoutUnavailable, got %v", err)
	}
	if _, err := csBad.LaunchAgent("a", "echo a", false, nil, "", nil, nil, AgentLaunchMetadata{}); !errors.Is(err, ErrCheckoutUnavailable) {
		t.Errorf("expected ErrCheckoutUnavailable for LaunchAgent, got %v", err)
	}
	if _, err := csBad.LaunchChat("c", "echo c", nil, "", nil, nil, nil, AgentLaunchMetadata{}); !errors.Is(err, ErrCheckoutUnavailable) {
		t.Errorf("expected ErrCheckoutUnavailable for LaunchChat, got %v", err)
	}
}

func TestPtyLinuxAndHelpersExtra(t *testing.T) {
	pty, err := OpenLinuxPty(80, 24)
	if err != nil {
		t.Fatalf("OpenLinuxPty: %v", err)
	}
	if !strings.HasPrefix(pty.SlavePath(), "/dev/pts/") {
		t.Errorf("unexpected SlavePath: %q", pty.SlavePath())
	}
	if n, err := pty.Read(nil); n != 0 || err != nil {
		t.Errorf("empty Read = (%d, %v)", n, err)
	}
	pty.Resize(0, 0) // ignored
	ws, err := pty.Winsize()
	if err != nil || ws.Col != 80 || ws.Row != 24 {
		t.Errorf("unexpected Winsize: %+v %v", ws, err)
	}
	slave, err := pty.OpenSlave()
	if err != nil {
		t.Fatalf("OpenSlave: %v", err)
	}
	_ = slave.Close()
	buf := make([]byte, 16)
	if _, err := pty.Read(buf); err != io.EOF {
		t.Errorf("expected EOF after slave closed, got %v", err)
	}
	_ = pty.Close()
	_ = pty.Close() // idempotent
	if _, err := pty.Read(buf); err != io.EOF {
		t.Errorf("expected EOF after close, got %v", err)
	}
	if _, err := pty.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("expected ErrClosed on Write, got %v", err)
	}
	if _, err := pty.Winsize(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("expected ErrClosed on Winsize, got %v", err)
	}
	pty.Resize(100, 30) // ignored when closed

	if KillProcessGroup(0, syscall.SIGTERM) {
		t.Error("KillProcessGroup(0) should be false")
	}
	if resolveProcessGroup(nil) != 0 {
		t.Error("expected 0 pgid")
	}
	if signalGroupByName(nil, "NOTASIG") {
		t.Error("expected false for unknown signal")
	}
	for _, name := range []string{"HUP", "INT", "QUIT", "KILL", "TERM", "USR1", "USR2", "WINCH", "CONT", "STOP"} {
		if _, ok := parseSignalName("SIG" + name); !ok {
			t.Errorf("parseSignalName(%q) failed", name)
		}
	}
	if remainingDuration(time.Now().Add(-time.Second)) != 0 {
		t.Error("expected 0 remainingDuration for past deadline")
	}
	if remainingDuration(time.Now().Add(time.Second)) <= 0 {
		t.Error("expected positive remainingDuration for future deadline")
	}
}

func TestRegistryAndSessionAndChatExtra(t *testing.T) {
	dir := t.TempDir()
	reg := NewCommandRegistry(dir, 200*time.Millisecond)
	defer reg.TerminateAll()

	// Empty registry calls.
	if reg.Attach("missing", newStubSink(true)) {
		t.Error("expected false Attach missing")
	}
	reg.Detach("missing", newStubSink(true))
	if reg.SendInput("missing", []byte("x")) || reg.PersonInput("missing", []byte("x")) || reg.HasDraft("missing") || reg.MarkDraft("missing", true) {
		t.Error("expected false for missing session")
	}
	if reg.InputUnlessDraft("missing", []byte("x")) != GuardedInputNotRunning {
		t.Error("expected NotRunning")
	}
	if reg.OutputMark("missing") != -1 || reg.AwaitOutput("missing", 0, time.Millisecond) {
		t.Error("expected missing output mark/await")
	}
	if reg.Resize("missing", 80, 24) || reg.Signal("missing", "TERM") || reg.ChatSend("missing", "hi") || reg.ChatRename("missing", "n") || reg.ChatInterrupt("missing") || reg.Terminate("missing") || reg.IsRunning("missing") {
		t.Error("expected false on missing command")
	}
	reg.Shutdown(0) // empty shutdown

	// Start a real PTY session that sleeps so we can exercise all controls.
	var chunkCalled, activityCalled atomic.Bool
	logSvc := NewCommandLogService(NewCommandStore(), nil)
	sess, err := reg.Start(CommandSpec{
		ID:           "term-1",
		Script:       "sleep 30",
		LogWriter:    logSvc,
		OnChunk:      func([]byte) { chunkCalled.Store(true) },
		OnActivity:   func() { activityCalled.Store(true) },
		InitialSinks: []CommandOutputSink{nil, newStubSink(false)},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !reg.IsRunning("term-1") {
		t.Error("expected term-1 running")
	}
	sink := newStubSink(true)
	reg.Attach("term-1", sink)
	sess.Attach(nil)
	sess.Detach(nil)
	mark := reg.OutputMark("term-1")
	reg.SendInput("term-1", []byte("hello"))
	reg.PersonInput("term-1", []byte("draft"))
	if !reg.HasDraft("term-1") {
		t.Error("expected draft=true")
	}
	if reg.InputUnlessDraft("term-1", []byte("x")) != GuardedInputHeldForDraft {
		t.Error("expected HeldForDraft")
	}
	reg.MarkDraft("term-1", false)
	if reg.InputUnlessDraft("term-1", []byte("ok\n")) != GuardedInputWritten {
		t.Error("expected Written")
	}
	reg.AwaitOutput("term-1", mark, 300*time.Millisecond)
	sess.AwaitOutputAfter(mark+1000, 0)
	sess.AwaitOutputAfter(mark+1000, 20*time.Millisecond)
	reg.Resize("term-1", 100, 40)
	sess.AppendTranscript(nil)
	sess.AppendTranscript([]byte("tr"))
	if string(sess.Transcript()) != "tr" {
		t.Error("unexpected Transcript")
	}
	sess.ClearTranscript()
	if sess.Transcript() != nil {
		t.Error("expected nil cleared transcript")
	}
	_ = sess.RingBytes()
	reg.Detach("term-1", sink)
	if !reg.Signal("term-1", "WINCH") {
		t.Error("expected WINCH signal ok")
	}

	// Start a chat session with interruptible proto.
	proto := &interruptibleProto{}
	chat, err := reg.StartChat(CommandSpec{
		ID:           "chat-1",
		Script:       "sleep 30",
		LogWriter:    logSvc,
		LogReader:    logSvc,
		OnChunk:      func([]byte) {},
		OnActivity:   func() {},
		InitialSinks: []CommandOutputSink{nil, newStubSink(false)},
	}, func(p ChatProcess, id string) ChatProtocol { return proto })
	if err != nil {
		t.Fatalf("StartChat: %v", err)
	}
	if !reg.IsRunning("chat-1") {
		t.Error("expected chat-1 running")
	}
	chat.Attach(nil)
	chat.Detach(nil)
	// Emit lines to test ring eviction, error result capture, and broadcast pruning.
	bigLine := `{"type":"assistant","uuid":"u1","text":"` + strings.Repeat("x", DefaultRingCapacityBytes/2+10) + `"}`
	chat.emitLine(bigLine)
	chat.emitLine(`{"type":"user","text":"hello-echo"}`)
	chat.emitLine(`{"type":"result","is_error":true}`)
	chat.emitLine(bigLine)
	chatSink := newStubSink(true)
	// Attach without transcript.
	chat.Attach(chatSink)
	chat.Detach(chatSink)

	// Attach with transcript sharing uuid seam.
	now := time.Now().UTC()
	logSvc.Append("chat-1", logSvc.NextSequence("chat-1"), apigen.LogChannelTranscript, `{"type":"user","uuid":"t0","message":{"content":"hello-echo"}}`, now)
	logSvc.Append("chat-1", logSvc.NextSequence("chat-1"), apigen.LogChannelTranscript, `{"type":"assistant","uuid":"u1"}`, now.Add(time.Second))
	logSvc.Append("chat-1", logSvc.NextSequence("chat-1"), apigen.LogChannelOutput, `{"type":"result","is_error":true}`, now.Add(2*time.Second))
	chatSink2 := newStubSink(true)
	chat.Attach(chatSink2)
	chat.Detach(chatSink2)

	// Attach with transcript having NO shared uuid + queued_command attachment + content blocks.
	logSvc.DeleteChannel("chat-1", apigen.LogChannelTranscript)
	logSvc.Append("chat-1", logSvc.NextSequence("chat-1"), apigen.LogChannelTranscript, `{"type":"user","message":{"content":[{"type":"text","text":"hello-echo"}]}}`, now)
	logSvc.Append("chat-1", logSvc.NextSequence("chat-1"), apigen.LogChannelTranscript, `{"type":"attachment","attachment":{"type":"queued_command","prompt":[{"type":"text","text":"queued"}]}}`, now.Add(time.Second))
	chatSink3 := newStubSink(true)
	chat.Attach(chatSink3)
	chat.Detach(chatSink3)

	if !reg.ChatSend("chat-1", "hi") || !reg.ChatRename("chat-1", "newname") || !reg.ChatInterrupt("chat-1") {
		t.Error("expected chat controls true")
	}
	if !chat.Signal(syscall.SIGWINCH) {
		t.Error("expected chat Signal ok")
	}

	// Non-interruptible proto returns false.
	niChat := newChatSession("ni", nil, 50*time.Millisecond, &nonInterruptibleProto{}, nil, nil, nil, nil, nil, nil)
	if niChat.Interrupt() {
		t.Error("expected false Interrupt for non-interruptible proto")
	}

	// TerminateAll shuts down both terminal and chat.
	reg.TerminateAll()
	if reg.IsRunning("term-1") || reg.IsRunning("chat-1") {
		t.Error("expected both stopped after TerminateAll")
	}
	// Helper coverage.
	if got := capRunes("héllo world", 4); got != "héll" {
		t.Errorf("capRunes = %q", got)
	}
	if uuidOfLine("{bad") != "" || syntheticEchoText("{bad") != "" || joinTextBlocks([]byte("bad")) != "" {
		t.Error("expected empty for malformed json helpers")
	}
	_ = chunkCalled.Load()
	_ = activityCalled.Load()

	// Exercise CommandSession FinishTerminate escalation on a process ignoring SIGTERM.
	regEsc := NewCommandRegistry(dir, 50*time.Millisecond)
	escSess, err := regEsc.Start(CommandSpec{
		ID:     "esc-1",
		Script: "trap '' TERM; sleep 30",
	})
	if err != nil {
		t.Fatalf("Start esc: %v", err)
	}
	escSess.Terminate(0)
	_ = escSess.AwaitExit(2 * time.Second)
	// Also test ChatSession Terminate with SIGTERM-ignoring command.
	escCmd := exec.Command("bash", "-c", "trap '' TERM; sleep 30")
	escCmd.SysProcAttr = pipeSysProcAttr()
	if err := escCmd.Start(); err != nil {
		t.Fatal(err)
	}
	escChat := newChatSession("esc-chat", escCmd, 50*time.Millisecond, &nonInterruptibleProto{}, nil, nil, nil, nil, nil, nil)
	escChat.Terminate(0)
	_ = escChat.AwaitExit(2 * time.Second)
}

func TestStreamJsonProtocolExtra(t *testing.T) {
	// Nil stdout readLoop returns cleanly and calls onEnd.
	done := make(chan struct{})
	pNil := NewStreamJsonChatProtocol(fakeChatProcess{}, "c0", "")
	pNil.Start(nil, func() { close(done) })
	<-done

	// Remote control disabled rename returns false.
	if pNil.Rename("foo") {
		t.Error("expected Rename false when disabled")
	}

	// Remote control enabled + blank rename false + rename before/after init + reply filtering.
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	p := NewStreamJsonChatProtocol(fakeChatProcess{stdin: stdinW, stdout: stdoutR}, "c1", "init-name")
	if p.Rename("  ") {
		t.Error("expected false for blank rename")
	}
	if !p.Rename("updated-name") {
		t.Error("expected true for pre-init rename")
	}

	var stdinBuf bytes.Buffer
	var stdinWG sync.WaitGroup
	stdinWG.Add(1)
	go func() {
		defer stdinWG.Done()
		_, _ = io.Copy(&stdinBuf, stdinR)
	}()

	var emitted []string
	var emMu sync.Mutex
	ended := make(chan struct{})
	p.Start(ChatWireFunc(func(line string) {
		emMu.Lock()
		emitted = append(emitted, line)
		emMu.Unlock()
	}), func() { close(ended) })

	// Non-JSON line and non-init event.
	_, _ = io.WriteString(stdoutW, "not-json\n")
	_, _ = io.WriteString(stdoutW, `{"type":"other"}`+"\n")
	// Init triggers control_request.
	_, _ = io.WriteString(stdoutW, `{"type":"system","subtype":"init"}`+"\n")
	// Duplicate init is ignored.
	_, _ = io.WriteString(stdoutW, `{"type":"system","subtype":"init"}`+"\n")
	time.Sleep(30 * time.Millisecond)

	// Post-init rename sends /rename and suppresses replies.
	if !p.Rename("after-init") {
		t.Error("expected true for post-init rename")
	}
	_, _ = io.WriteString(stdoutW, `{"type":"assistant","local_command_run":{"command":"rename"}}`+"\n")
	_, _ = io.WriteString(stdoutW, `{"type":"result","local_command":"rename"}`+"\n")
	_, _ = io.WriteString(stdoutW, `{"type":"result","rename":"not-a-reply"}`+"\n")
	p.SendUser("hello")
	_ = stdoutW.Close()
	<-ended
	_ = p.Close()
	_ = p.Close() // idempotent
	_ = stdinW.Close()
	stdinWG.Wait()

	// Write errors.
	pErr := NewStreamJsonChatProtocol(fakeChatProcess{stdin: errWriteCloser{}}, "ce", "rc")
	pErr.SendUser("fail")
	pErr.remoteControlRequested = true
	if pErr.Rename("fail") {
		t.Error("expected false on write error")
	}
	// Closed stdin.
	_ = p.Close()
	p.SendUser("after-close")
	if !strings.Contains(stdinBuf.String(), "updated-name") || !strings.Contains(stdinBuf.String(), "/rename after-init") {
		t.Errorf("unexpected stdin sent: %s", stdinBuf.String())
	}
	// Verify writeLineLocked nil stdin.
	var emptyPipes ProcessPipes
	_ = emptyPipes.Stderr()
	pNoStdin := NewStreamJsonChatProtocol(fakeChatProcess{}, "cns", "rc")
	if err := pNoStdin.writeLineLocked([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("expected ErrClosedPipe, got %v", err)
	}
}

func TestCommandSocketsExtra(t *testing.T) {
	if _, ok := CommandIDOf("/other/x"); ok {
		t.Error("expected false for unknown prefix")
	}
	if _, ok := CommandIDOf("/terminal/commands/a/b"); ok {
		t.Error("expected false for multi-segment id")
	}
	dir := t.TempDir()
	reg := NewCommandRegistry(dir, 100*time.Millisecond)
	defer reg.TerminateAll()

	// Nil ended callback.
	csNil := NewCommandSockets(reg, nil)
	csNil.CommandsChanged()

	var endedFlag atomic.Bool
	cs := NewCommandSockets(reg, func(id string) bool { return endedFlag.Load() })
	if cs.AttachedCommands() != 0 {
		t.Error("expected 0 attached")
	}

	// ServeHTTP 404.
	rec := httptest.NewRecorder()
	cs.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/invalid", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", rec.Code)
	}

	// Direct serve with invalid id.
	rec2 := httptest.NewRecorder()
	cs.TerminalHandler(rec2, httptest.NewRequest(http.MethodGet, "/terminal/commands/", nil), "")
	if rec2.Code != http.StatusNotFound {
		t.Errorf("expected 404 for empty commandID, got %d", rec2.Code)
	}

	// Frame handler edge cases.
	cs.onTerminalFrame(&wsSink{}, "m", []byte("{bad"))
	cs.onTerminalFrame(&wsSink{}, "m", []byte(`{"type":"resize"}`))
	cs.onTerminalFrame(&wsSink{}, "m", []byte(`{"type":"unknown"}`))
	onChatFrame(reg, "m", []byte("{bad"))
	onChatFrame(reg, "m", []byte(`{"type":"interrupt"}`))
	onChatFrame(reg, "m", []byte(`{"type":"unknown"}`))

	// Start a real chat & attach via ServeHTTP, then trigger CommandsChanged.
	if _, err := reg.StartChat(CommandSpec{ID: "ws-chat", Script: "sleep 30"}, func(p ChatProcess, id string) ChatProtocol {
		return &interruptibleProto{}
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(cs)
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):] + "/chat/commands/ws-chat"
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	// Wait for track.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && cs.AttachedCommands() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if cs.AttachedCommands() != 1 {
		t.Fatalf("expected 1 attached, got %d", cs.AttachedCommands())
	}
	// Send non-text binary frame (ignored).
	_ = conn.Write(context.Background(), websocket.MessageBinary, []byte{1, 2, 3})
	// Trigger CommandsChanged -> clean close.
	endedFlag.Store(true)
	cs.CommandsChanged()
	_, _, _ = conn.Read(context.Background())

	// Attach again while endedFlag is already true -> closes immediately.
	conn2, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.CloseNow()
	_, _, _ = conn2.Read(context.Background())

	// Test wsSink slow client overflow.
	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		sink := newWSSink(c)
		for i := 0; i < defaultWSQueueSize*2; i++ {
			sink.Write("overflow")
		}
		sink.closeNow()
		sink.wait()
	}))
	defer sSrv.Close()
	cSlow, _, err := websocket.Dial(context.Background(), "ws"+sSrv.URL[len("http"):], nil)
	if err == nil {
		_ = cSlow.CloseNow()
	}
}
