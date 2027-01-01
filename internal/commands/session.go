package commands

import (
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/termscreen"
)

const (
	// maxLogLineRunes caps a runaway no-newline line captured to the audit log.
	maxLogLineRunes = 16 * 1024
)

// CommandSession represents one live PTY process decoupled from any client
// connection. A single reader goroutine drains the PTY master, appends chunks
// to a 256 KiB replay ring buffer, and fans them out to all attached sinks.
//
// 1:1 port of Java's CommandSession.
type CommandSession struct {
	commandID    string
	cmd          *exec.Cmd
	pty          Pty
	grace        time.Duration
	exitListener CommandExitListener
	onComplete   func()
	logWriter    CommandLogWriter
	onActivity   func()
	onChunk      func([]byte)

	mu          sync.Mutex
	cond        *sync.Cond
	ring        [][]byte
	ringBytes   int
	sinks       []CommandOutputSink
	outputReads int64
	readerDone  bool
	alive       bool
	cols, rows        int
	resized           bool
	screen            *termscreen.Screen // while someone looks at it
	titles            titleTracker
	title             string
	titleSeq          uint64
	interruptTitleSeq uint64

	logSeq  atomic.Int64
	outLine strings.Builder // reader goroutine only

	// Lock order: typing, person, stdin.
	typing     chan struct{} // holds one value while a server turn has the input line for itself
	personLock sync.Mutex    // held while the person's keystrokes have to wait
	stdinLock  sync.Mutex
	inLine     strings.Builder // guarded by stdinLock
	draft      DraftTracker

	transcriptMu sync.Mutex
	transcript   []byte

	terminatedManually atomic.Bool
	ended              chan struct{} // closed when the terminal gives no more output
	finished           chan struct{}
	exitCode           atomic.Int32
}

func newCommandSession(
	commandID string,
	cmd *exec.Cmd,
	pty Pty,
	grace time.Duration,
	exitListener CommandExitListener,
	onComplete func(),
	logWriter CommandLogWriter,
	onActivity func(),
	onChunk func([]byte),
) *CommandSession {
	s := &CommandSession{
		commandID:    commandID,
		cmd:          cmd,
		pty:          pty,
		grace:        grace,
		exitListener: exitListener,
		onComplete:   onComplete,
		logWriter:    logWriter,
		onActivity:   onActivity,
		onChunk:      onChunk,
		alive:        true,
		typing:       make(chan struct{}, 1),
		ended:        make(chan struct{}),
		finished:     make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	s.exitCode.Store(-1)
	return s
}

func (s *CommandSession) addInitialSink(sink CommandOutputSink) {
	if sink == nil {
		return
	}
	s.mu.Lock()
	s.sinks = append(s.sinks, sink)
	s.mu.Unlock()
}

func (s *CommandSession) startReader() {
	go s.readLoop()
}

func (s *CommandSession) readLoop() {
	buf := make([]byte, 4096)
	defer func() {
		s.mu.Lock()
		s.readerDone = true
		s.cond.Broadcast()
		s.mu.Unlock()
		close(s.ended)
		s.finish()
	}()

	for {
		n, err := s.pty.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			text := string(chunk)

			s.mu.Lock()
			s.appendToRingLocked(chunk)
			s.broadcastLocked(text)
			s.outputReads++
			if s.screen != nil {
				s.screen.Write(chunk)
			}
			s.titles.Write(chunk, func(title string) {
				s.title = title
				s.titleSeq++
			})
			s.cond.Broadcast()
			s.mu.Unlock()

			if s.onChunk != nil {
				s.onChunk(chunk)
			}
			if s.onActivity != nil {
				s.onActivity()
			}
			s.frameOutput(text)
		}
		if err != nil {
			return
		}
	}
}

// CommandID returns the command's identifier.
func (s *CommandSession) CommandID() string {
	return s.commandID
}

// OutputMark returns the reader's output count now, for AwaitOutputAfter.
func (s *CommandSession) OutputMark() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outputReads
}

// DrawScreen keeps the terminal's screen for LookAtScreen until end is called. One caller at a time.
func (s *CommandSession) DrawScreen() (end func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.screen = termscreen.New(s.cols, s.rows)
	for _, chunk := range s.ring {
		s.screen.Write(chunk)
	}
	if s.resized || int64(len(s.ring)) != s.outputReads { // the output so far was for another size, or is cut
		s.screen.Doubt()
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.screen = nil
	}
}

// LookAtScreen runs look on the screen as it is now, if it is drawn. The terminal's output waits.
func (s *CommandSession) LookAtScreen(look func(*termscreen.Screen)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.screen == nil {
		return false
	}
	look(s.screen)
	return true
}

// AwaitOutputAfter blocks until the terminal produces output after mark, the
// process ends, or timeout elapses.
func (s *CommandSession) AwaitOutputAfter(mark int64, timeout time.Duration) bool {
	if timeout <= 0 {
		s.mu.Lock()
		ok := s.outputReads > mark
		s.mu.Unlock()
		return ok
	}

	done := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		s.mu.Lock()
		close(done)
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer timer.Stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	for s.outputReads <= mark && !s.readerDone {
		select {
		case <-done:
			return false
		default:
		}
		s.cond.Wait()
	}
	return s.outputReads > mark
}

// Attach replays the buffered scrollback and subscribes sink for live output
// atomically under the session lock so replay and live chunks never interleave.
func (s *CommandSession) Attach(sink CommandOutputSink) {
	if sink == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ringBytes > 0 {
		snapshot := make([]byte, 0, s.ringBytes)
		for _, chunk := range s.ring {
			snapshot = append(snapshot, chunk...)
		}
		sink.Write(string(snapshot))
	}
	s.sinks = append(s.sinks, sink)
}

// Detach removes sink from live broadcasts.
func (s *CommandSession) Detach(sink CommandOutputSink) {
	if sink == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.sinks[:0]
	for _, cur := range s.sinks {
		if cur != sink {
			kept = append(kept, cur)
		}
	}
	s.sinks = kept
}

// tryTyping claims the input line, unless another server turn has it.
func (s *CommandSession) tryTyping() bool {
	select {
	case s.typing <- struct{}{}:
		return true
	default:
		return false
	}
}

// waitTyping claims the input line once it is free. It gives up when the terminal ends, or after timeout.
func (s *CommandSession) waitTyping(timeout time.Duration) GuardedInput {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case s.typing <- struct{}{}:
	case <-s.ended:
		return GuardedInputNotRunning
	case <-timer.C:
		return GuardedInputLineBusy
	}
	select {
	case <-s.ended: // both were ready
		s.endTyping()
		return GuardedInputNotRunning
	default:
		return GuardedInputWritten
	}
}

func (s *CommandSession) endTyping() { <-s.typing }

// WriteInput forwards server-originated bytes to the PTY without updating the
// draft flag.
func (s *CommandSession) WriteInput(data []byte) error {
	s.stdinLock.Lock()
	defer s.stdinLock.Unlock()
	return s.writeLocked(data)
}

// Input is an alias for WriteInput matching Java's CommandSession.input.
func (s *CommandSession) Input(data []byte) {
	_ = s.WriteInput(data)
}

// PersonInput forwards keystrokes typed in an attached browser terminal and
// updates the draft tracker from them. The tracker comes first: once the
// terminal has the text, nobody may read that the input line is empty.
func (s *CommandSession) PersonInput(data []byte) error {
	return s.personInput(data, nil)
}

func (s *CommandSession) personInput(data []byte, before func()) error {
	s.personLock.Lock()
	defer s.personLock.Unlock()
	if before != nil {
		before()
	}
	s.stdinLock.Lock()
	defer s.stdinLock.Unlock()
	beforeInterrupts := s.draft.Interrupts()
	s.draft.ObservePersonInput(data)
	if s.draft.Interrupts() != beforeInterrupts {
		s.recordInterruptTitleSeq()
	}
	return s.writeLocked(data)
}

// Interrupt sends an Esc.
func (s *CommandSession) Interrupt() {
	s.stdinLock.Lock()
	defer s.stdinLock.Unlock()
	s.recordInterruptTitleSeq()
	s.draft.Interrupt()
	_ = s.writeLocked([]byte{0x1b})
}

func (s *CommandSession) recordInterruptTitleSeq() {
	s.mu.Lock()
	s.interruptTitleSeq = s.titleSeq
	s.mu.Unlock()
}

// TerminalTitle returns the last OSC 0/2 title seen from the PTY and its monotonic sequence.
func (s *CommandSession) TerminalTitle() (string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.title, s.titleSeq
}

// InterruptTitleSeq returns the title sequence recorded right before the most recent Esc/Ctrl-C write.
func (s *CommandSession) InterruptTitleSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interruptTitleSeq
}

// InputUnlessDraft writes data only when the person has nothing unsent in the
// input line. Check and write happen atomically under stdinLock.
func (s *CommandSession) InputUnlessDraft(data []byte) bool {
	s.stdinLock.Lock()
	defer s.stdinLock.Unlock()
	if s.draft.HasDraft() {
		return false
	}
	_ = s.writeLocked(data)
	return true
}

// HasDraft reports whether the browser terminal has an unsent draft.
func (s *CommandSession) HasDraft() bool {
	return s.draft.HasDraft()
}

// MarkDraft explicitly sets the draft state.
func (s *CommandSession) MarkDraft(hasDraft bool) {
	s.stdinLock.Lock()
	defer s.stdinLock.Unlock()
	s.draft.SetDraft(hasDraft)
}

func (s *CommandSession) writeLocked(data []byte) error {
	_, err := s.pty.Write(data)
	s.frameInput(string(data))
	return err
}

// Resize sets the PTY window size (raising SIGWINCH in the foreground group).
func (s *CommandSession) Resize(cols, rows int) {
	if cols > 0 && rows > 0 {
		s.mu.Lock()
		s.resized = s.resized || (s.outputReads > 0 && (cols != s.cols || rows != s.rows))
		s.cols, s.rows = cols, rows
		if s.screen != nil {
			s.screen.Resize(cols, rows)
		}
		s.mu.Unlock()
	}
	s.pty.Resize(cols, rows)
}

// Signal delivers a named signal (e.g. "TERM", "INT") to the command's process group.
func (s *CommandSession) Signal(signalName string) bool {
	return signalGroupByName(s.cmd, signalName)
}

// AppendTranscript appends raw transcript bytes retained for this session.
func (s *CommandSession) AppendTranscript(data []byte) {
	if len(data) == 0 {
		return
	}
	s.transcriptMu.Lock()
	s.transcript = append(s.transcript, data...)
	s.transcriptMu.Unlock()
}

// ClearTranscript clears retained transcript bytes (for full re-import on exit).
func (s *CommandSession) ClearTranscript() {
	s.transcriptMu.Lock()
	s.transcript = nil
	s.transcriptMu.Unlock()
}

// Transcript returns a copy of retained transcript bytes.
func (s *CommandSession) Transcript() []byte {
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	if len(s.transcript) == 0 {
		return nil
	}
	out := make([]byte, len(s.transcript))
	copy(out, s.transcript)
	return out
}

// Terminate stops the process: SIGTERM the process group, wait up to grace,
// escalate to SIGKILL, close the PTY, and wait for the reader to finish.
func (s *CommandSession) Terminate(grace time.Duration) {
	if grace <= 0 {
		grace = s.grace
	}
	s.BeginTerminate()
	s.FinishTerminate(time.Now().Add(grace))
}

// BeginTerminate marks the exit as manual and sends SIGTERM to the process group.
func (s *CommandSession) BeginTerminate() {
	s.terminatedManually.Store(true)
	signalGroupByName(s.cmd, "TERM")
}

// FinishTerminate waits until deadline, escalates to SIGKILL if still running,
// closes the PTY to unblock the reader, and waits briefly for cleanup.
func (s *CommandSession) FinishTerminate(deadline time.Time) {
	if s.AwaitExit(remainingDuration(deadline)) < 0 {
		signalGroupByName(s.cmd, "KILL")
		if s.AwaitExit(2*time.Second) < 0 && s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	_ = s.pty.Close()
	s.AwaitExit(2 * time.Second)
}

// IsAlive reports whether the process has not finished yet.
func (s *CommandSession) IsAlive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive
}

// AwaitExit blocks until the reader has finished and computed the authoritative
// exit code, or timeout elapses (returning -1 on timeout).
func (s *CommandSession) AwaitExit(timeout time.Duration) int {
	select {
	case <-s.finished:
		return int(s.exitCode.Load())
	case <-time.After(timeout):
		return -1
	}
}

// RingBytes returns a snapshot of the raw replay ring buffer.
func (s *CommandSession) RingBytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ringBytes == 0 {
		return nil
	}
	out := make([]byte, 0, s.ringBytes)
	for _, chunk := range s.ring {
		out = append(out, chunk...)
	}
	return out
}

func (s *CommandSession) appendToRingLocked(chunk []byte) {
	s.ring = append(s.ring, chunk)
	s.ringBytes += len(chunk)
	for s.ringBytes > DefaultRingCapacityBytes && len(s.ring) > 1 {
		s.ringBytes -= len(s.ring[0])
		s.ring = s.ring[1:]
	}
}

func (s *CommandSession) broadcastLocked(text string) {
	kept := s.sinks[:0]
	for _, sink := range s.sinks {
		if sink == nil || !sink.IsOpen() {
			continue
		}
		sink.Write(text)
		kept = append(kept, sink)
	}
	s.sinks = kept
}

func (s *CommandSession) finish() {
	s.flushPartialLines()
	code := -1
	if s.cmd != nil {
		err := s.cmd.Wait()
		if s.cmd.ProcessState != nil {
			code = s.cmd.ProcessState.ExitCode()
		} else if err == nil {
			code = 0
		}
	}
	s.exitCode.Store(int32(code))
	_ = s.pty.Close()

	s.mu.Lock()
	s.alive = false
	s.mu.Unlock()

	if s.exitListener != nil {
		s.exitListener(s.commandID, code, s.terminatedManually.Load())
	}
	if s.onComplete != nil {
		s.onComplete()
	}
	close(s.finished)
}

// --- Line framing for the audit log (1:1 port of Java's CommandSession) --------

func (s *CommandSession) frameOutput(text string) {
	if s.logWriter == nil {
		return
	}
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch == '\n' {
			line := strings.TrimSuffix(s.outLine.String(), "\r")
			s.emitLog(apigen.LogChannelOutput, line)
			s.outLine.Reset()
		} else {
			s.outLine.WriteByte(ch)
		}
	}
}

// frameInput is called under stdinLock.
func (s *CommandSession) frameInput(text string) {
	if s.logWriter == nil {
		return
	}
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch == '\r' || ch == '\n' {
			if s.inLine.Len() > 0 {
				s.emitLog(apigen.LogChannelStdin, s.inLine.String())
				s.inLine.Reset()
			}
		} else {
			s.inLine.WriteByte(ch)
		}
	}
}

func (s *CommandSession) flushPartialLines() {
	if s.logWriter == nil {
		return
	}
	if s.outLine.Len() > 0 {
		line := strings.TrimSuffix(s.outLine.String(), "\r")
		s.emitLog(apigen.LogChannelOutput, line)
		s.outLine.Reset()
	}
	s.stdinLock.Lock()
	if s.inLine.Len() > 0 {
		s.emitLog(apigen.LogChannelStdin, s.inLine.String())
		s.inLine.Reset()
	}
	s.stdinLock.Unlock()
}

func (s *CommandSession) emitLog(channel apigen.LogChannel, content string) {
	capped := capRunes(content, maxLogLineRunes)
	seq := s.logSeq.Add(1) - 1
	s.logWriter.Append(s.commandID, seq, channel, capped, time.Now().UTC())
}

func capRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	count := 0
	for i := range s {
		if count == max {
			return s[:i]
		}
		count++
	}
	return s
}

// Ensure syscall import stays referenced across build configs.
var _ = syscall.SIGTERM
