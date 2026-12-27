package commands

import (
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

type chatRingLine struct {
	seq  int64
	line string
}

// ChatSession drives one live coding-agent CHAT process on plain pipes through
// a pluggable ChatProtocol. It keeps a 256 KiB replay ring of normalized JSONL
// lines, fans live events out to attached sinks, records error-result lines on
// LogChannelOutput, and stitches imported transcript history with the live ring
// tail on re-attach so every event replays exactly once.
//
// 1:1 port of Java's ChatSession.
type ChatSession struct {
	commandID    string
	cmd          *exec.Cmd
	grace        time.Duration
	protocol     ChatProtocol
	exitListener CommandExitListener
	onComplete   func()
	logWriter    CommandLogWriter
	logReader    CommandLogReader
	onActivity   func()
	onChunk      func([]byte)

	mu        sync.Mutex
	logSeq    atomic.Int64
	ring      []chatRingLine
	ringBytes int
	sinks     []CommandOutputSink
	alive     bool

	terminatedManually atomic.Bool
	finished           chan struct{}
	finishOnce         sync.Once
	exitCode           atomic.Int32

	personLock sync.Mutex   // held while the person's messages have to wait
	sentAt     atomic.Int64 // when the last message was sent, in nanoseconds
}

func newChatSession(
	commandID string,
	cmd *exec.Cmd,
	grace time.Duration,
	protocol ChatProtocol,
	exitListener CommandExitListener,
	onComplete func(),
	logWriter CommandLogWriter,
	logReader CommandLogReader,
	onActivity func(),
	onChunk func([]byte),
) *ChatSession {
	s := &ChatSession{
		commandID:    commandID,
		cmd:          cmd,
		grace:        grace,
		protocol:     protocol,
		exitListener: exitListener,
		onComplete:   onComplete,
		logWriter:    logWriter,
		logReader:    logReader,
		onActivity:   onActivity,
		onChunk:      onChunk,
		alive:        true,
		finished:     make(chan struct{}),
	}
	s.exitCode.Store(-1)
	return s
}

func (s *ChatSession) addInitialSink(sink CommandOutputSink) {
	if sink == nil {
		return
	}
	s.mu.Lock()
	s.sinks = append(s.sinks, sink)
	s.mu.Unlock()
}

func (s *ChatSession) startReader() {
	s.protocol.Start(ChatWireFunc(s.emitLine), s.finish)
}

// CommandID returns the command's identifier.
func (s *ChatSession) CommandID() string {
	return s.commandID
}

// SendUser delivers a user turn through the protocol.
func (s *ChatSession) SendUser(text string) {
	s.sentAt.Store(time.Now().UnixNano())
	s.protocol.SendUser(text)
}

// PersonSend is SendUser for a message that a person sends.
func (s *ChatSession) PersonSend(text string) {
	s.personLock.Lock()
	defer s.personLock.Unlock()
	s.SendUser(text)
}

// Rename renames the session through the protocol. Returns false if unsupported.
func (s *ChatSession) Rename(name string) bool {
	return s.protocol.Rename(name)
}

// Interrupt cancels the active turn if the underlying protocol implements ChatInterrupter.
func (s *ChatSession) Interrupt() bool {
	if interrupter, ok := s.protocol.(ChatInterrupter); ok {
		return interrupter.Interrupt()
	}
	return false
}

// emitLine rings and broadcasts one normalized JSON line of the conversation stream.
// Only failure result events are captured to LogChannelOutput (everything else is
// covered by the harness transcript import).
func (s *ChatSession) emitLine(line string) {
	s.mu.Lock()
	seq := s.logSeq.Add(1) - 1
	s.appendToRingLocked(seq, line)
	s.broadcastLocked(line + "\n")
	s.mu.Unlock()

	if s.onChunk != nil {
		s.onChunk([]byte(line + "\n"))
	}
	if s.onActivity != nil {
		s.onActivity()
	}
	if s.logWriter != nil && IsErrorResultLine(line) {
		s.logWriter.Append(s.commandID, seq, apigen.LogChannelOutput, line, time.Now().UTC())
	}
}

func (s *ChatSession) appendToRingLocked(seq int64, line string) {
	s.ring = append(s.ring, chatRingLine{seq: seq, line: line})
	s.ringBytes += len(line)
	for s.ringBytes > DefaultRingCapacityBytes && len(s.ring) > 1 {
		s.ringBytes -= len(s.ring[0].line)
		s.ring = s.ring[1:]
	}
}

func (s *ChatSession) broadcastLocked(text string) {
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

// Attach replays the stitched conversation (imported transcript head + error
// results + ring tail) to sink and subscribes it for live lines under one lock.
func (s *ChatSession) Attach(sink CommandOutputSink) {
	if sink == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var replay strings.Builder
	var transcript []TimedLine
	if s.logReader != nil {
		transcript = s.logReader.TranscriptLines(s.commandID)
	}

	if len(transcript) == 0 {
		if len(s.ring) > 0 {
			firstRingSeq := s.ring[0].seq
			if s.logReader != nil && firstRingSeq > 0 {
				for _, errLine := range s.logReader.OutputLinesBefore(s.commandID, firstRingSeq) {
					replay.WriteString(errLine.Content)
					replay.WriteByte('\n')
				}
			}
			for _, entry := range s.ring {
				replay.WriteString(entry.line)
				replay.WriteByte('\n')
			}
		}
	} else {
		s.appendStitchedLocked(&replay, transcript)
	}

	if replay.Len() > 0 {
		sink.Write(replay.String())
	}
	s.sinks = append(s.sinks, sink)
}

func (s *ChatSession) appendStitchedLocked(replay *strings.Builder, transcript []TimedLine) {
	indexByUUID := make(map[string]int, len(transcript))
	for i, line := range transcript {
		if id := uuidOfLine(line.Content); id != "" {
			if _, exists := indexByUUID[id]; !exists {
				indexByUUID[id] = i
			}
		}
	}

	seamIndex := -1
	seamSeq := int64(-1)
	seamRingPos := -1
	for pos, entry := range s.ring {
		id := uuidOfLine(entry.line)
		if id == "" {
			continue
		}
		if idx, ok := indexByUUID[id]; ok {
			seamIndex = idx
			seamSeq = entry.seq
			seamRingPos = pos
			break
		}
	}

	if seamIndex >= 0 {
		appendMergedTimed(replay, transcript[:seamIndex], s.errorResultsBefore(seamSeq))
		for i := seamRingPos; i < len(s.ring); i++ {
			replay.WriteString(s.ring[i].line)
			replay.WriteByte('\n')
		}
		return
	}

	// No shared uuid (tail lag or ring holds only echoes/noise): serve both,
	// skipping synthetic user echoes already represented in the transcript head.
	bound := int64(1<<63 - 1)
	if len(s.ring) > 0 {
		bound = s.ring[0].seq
	}
	appendMergedTimed(replay, transcript, s.errorResultsBefore(bound))
	servedUsers := userTextsOf(transcript)
	for _, entry := range s.ring {
		if echo := syntheticEchoText(entry.line); echo != "" {
			if _, dup := servedUsers[echo]; dup {
				continue
			}
		}
		replay.WriteString(entry.line)
		replay.WriteByte('\n')
	}
}

func (s *ChatSession) errorResultsBefore(sequenceExclusive int64) []TimedLine {
	if sequenceExclusive <= 0 || s.logReader == nil {
		return nil
	}
	return s.logReader.OutputLinesBefore(s.commandID, sequenceExclusive)
}

func appendMergedTimed(replay *strings.Builder, head []TimedLine, errs []TimedLine) {
	e := 0
	for _, line := range head {
		for e < len(errs) && !errs[e].Timestamp.After(line.Timestamp) {
			replay.WriteString(errs[e].Content)
			replay.WriteByte('\n')
			e++
		}
		replay.WriteString(line.Content)
		replay.WriteByte('\n')
	}
	for e < len(errs) {
		replay.WriteString(errs[e].Content)
		replay.WriteByte('\n')
		e++
	}
}

func uuidOfLine(line string) string {
	if line == "" || !strings.Contains(line, `"uuid"`) {
		return ""
	}
	var node struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal([]byte(line), &node); err != nil {
		return ""
	}
	return node.UUID
}

func syntheticEchoText(line string) string {
	if line == "" || !strings.Contains(line, `"user"`) {
		return ""
	}
	var node struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(line), &node); err != nil || node.Type != "user" {
		return ""
	}
	return node.Text
}

func userTextsOf(transcript []TimedLine) map[string]struct{} {
	texts := make(map[string]struct{})
	for _, line := range transcript {
		var node struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Attachment struct {
				Type   string          `json:"type"`
				Prompt json.RawMessage `json:"prompt"`
			} `json:"attachment"`
		}
		if err := json.Unmarshal([]byte(line.Content), &node); err != nil {
			continue
		}
		switch node.Type {
		case "user":
			if len(node.Message.Content) == 0 {
				continue
			}
			var asStr string
			if err := json.Unmarshal(node.Message.Content, &asStr); err == nil {
				texts[asStr] = struct{}{}
				continue
			}
			if joined := joinTextBlocks(node.Message.Content); joined != "" {
				texts[joined] = struct{}{}
			}
		case "attachment":
			if node.Attachment.Type == "queued_command" && len(node.Attachment.Prompt) > 0 {
				if joined := joinTextBlocks(node.Attachment.Prompt); joined != "" {
					texts[joined] = struct{}{}
				}
			}
		}
	}
	return texts
}

func joinTextBlocks(raw json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// Detach removes sink from live broadcasts.
func (s *ChatSession) Detach(sink CommandOutputSink) {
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

// Terminate stops the chat session: SIGTERM the process group first, wait up
// to grace, then close the protocol and escalate to SIGKILL.
func (s *ChatSession) Terminate(grace time.Duration) {
	if grace <= 0 {
		grace = s.grace
	}
	s.BeginTerminate()
	s.FinishTerminate(time.Now().Add(grace))
}

// BeginTerminate marks the exit as manual and sends SIGTERM to the process
// group before closing stdin (so claude --remote-control can archive cleanly).
func (s *ChatSession) BeginTerminate() {
	s.terminatedManually.Store(true)
	signalGroupByName(s.cmd, "TERM")
}

// FinishTerminate waits until deadline for SIGTERM exit, closes stdin and gives
// the process a brief grace window to exit cleanly on EOF, and only then
// escalates to SIGKILL.
func (s *ChatSession) FinishTerminate(deadline time.Time) {
	if !s.awaitFinished(remainingDuration(deadline)) {
		_ = s.protocol.Close()
		eofWait := remainingDuration(deadline)
		if eofWait < 500*time.Millisecond {
			eofWait = 500 * time.Millisecond
		}
		if !s.awaitFinished(eofWait) {
			signalGroupByName(s.cmd, "KILL")
			if s.cmd != nil && s.cmd.Process != nil {
				_ = s.cmd.Process.Kill()
			}
		}
	}
	_ = s.protocol.Close()
	s.awaitFinished(2 * time.Second)
}

func (s *ChatSession) awaitFinished(timeout time.Duration) bool {
	if timeout < 0 {
		timeout = 0
	}
	select {
	case <-s.finished:
		return true
	case <-time.After(timeout):
		return false
	}
}

// IsAlive reports whether the chat process has not finished yet.
func (s *ChatSession) IsAlive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive
}

// AwaitExit blocks until the chat has finished and its exit listener has run,
// returning the exit code or -1 on timeout.
func (s *ChatSession) AwaitExit(timeout time.Duration) int {
	select {
	case <-s.finished:
		return int(s.exitCode.Load())
	case <-time.After(timeout):
		return -1
	}
}

// Signal sends sig to the chat process group.
func (s *ChatSession) Signal(sig syscall.Signal) bool {
	return KillProcessGroup(resolveProcessGroup(s.cmd), sig)
}

func (s *ChatSession) finish() {
	s.finishOnce.Do(func() {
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
	})
}
