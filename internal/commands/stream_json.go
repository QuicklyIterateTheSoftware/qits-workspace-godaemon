package commands

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

// StreamJsonChatProtocol is the Claude Code chat transport: stdout lines are
// emitted verbatim onto the ChatWire, user turns are written as stream-json
// user messages and echoed as synthetic {"type":"user","text":...} lines, and
// Remote Control is enabled via a control_request once system/init arrives.
//
// 1:1 port of Java's StreamJsonChatProtocol.
type StreamJsonChatProtocol struct {
	proc                ChatProcess
	commandID           string
	remoteControlWanted bool

	stdinLock              sync.Mutex
	stdinClosed            bool
	remoteControlName      string
	remoteControlRequested bool

	pendingRenames atomic.Int32
	wirePtr        atomic.Pointer[ChatWire]
}

// NewStreamJsonChatProtocol constructs a StreamJsonChatProtocol.
// Pass a non-blank remoteControlName to enable Remote Control on system/init,
// or "" to leave Remote Control off.
func NewStreamJsonChatProtocol(proc ChatProcess, commandID, remoteControlName string) *StreamJsonChatProtocol {
	trimmed := strings.TrimSpace(remoteControlName)
	return &StreamJsonChatProtocol{
		proc:                proc,
		commandID:           commandID,
		remoteControlName:   trimmed,
		remoteControlWanted: trimmed != "",
	}
}

// Start begins reading stdout lines in a goroutine, forwarding them to wire,
// and calls onEnd exactly once when stdout closes.
func (p *StreamJsonChatProtocol) Start(wire ChatWire, onEnd func()) {
	p.wirePtr.Store(&wire)
	go p.readLoop(wire, onEnd)
}

func (p *StreamJsonChatProtocol) readLoop(wire ChatWire, onEnd func()) {
	var once sync.Once
	finish := func() {
		if onEnd != nil {
			once.Do(onEnd)
		}
	}
	defer finish()

	stdout := p.proc.Stdout()
	if stdout == nil {
		return
	}
	defer func() { _ = stdout.Close() }()

	// bufio.Reader handles arbitrarily long JSONL lines (unlike bufio.Scanner's 64 KiB cap).
	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line != "" {
			p.enableRemoteControlOnInit(line)
			if !p.isRenameReply(line) && wire != nil {
				wire.Emit(line)
			}
		}
		if err != nil {
			if err != io.EOF {
				// Best effort pump end.
			}
			return
		}
	}
}

func (p *StreamJsonChatProtocol) enableRemoteControlOnInit(line string) {
	if !p.remoteControlWanted {
		return
	}
	p.stdinLock.Lock()
	already := p.remoteControlRequested
	p.stdinLock.Unlock()
	if already {
		return
	}

	var event struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		return
	}
	if event.Type != "system" || event.Subtype != "init" {
		return
	}

	p.stdinLock.Lock()
	defer p.stdinLock.Unlock()
	if p.remoteControlRequested || p.stdinClosed {
		return
	}
	p.remoteControlRequested = true

	payload := struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
			Enabled bool   `json:"enabled"`
			Name    string `json:"name"`
		} `json:"request"`
	}{
		Type:      "control_request",
		RequestID: "qits-remote-control-" + p.commandID,
	}
	payload.Request.Subtype = "remote_control"
	payload.Request.Enabled = true
	payload.Request.Name = p.remoteControlName

	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = p.writeLineLocked(raw)
}

// SendUser writes a stream-json user turn to stdin and echoes a synthetic
// {"type":"user","text":...} event onto the wire.
func (p *StreamJsonChatProtocol) SendUser(text string) {
	msg := struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}{
		Type: "user",
	}
	msg.Message.Role = "user"
	msg.Message.Content = []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "text", Text: text}}

	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}

	p.stdinLock.Lock()
	writeErr := p.writeLineLocked(raw)
	p.stdinLock.Unlock()
	if writeErr != nil {
		return
	}

	wp := p.wirePtr.Load()
	if wp == nil || *wp == nil {
		return
	}
	echo, err := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{Type: "user", Text: text})
	if err != nil {
		return
	}
	(*wp).Emit(string(echo))
}

// Rename renames the session in the remote list without echoing a user turn.
// Before system/init it simply swaps the pending name used in the enable request.
// After system/init it writes a /rename slash command as a plain string content turn.
func (p *StreamJsonChatProtocol) Rename(name string) bool {
	if !p.remoteControlWanted || strings.TrimSpace(name) == "" {
		return false
	}
	trimmed := strings.TrimSpace(name)

	p.stdinLock.Lock()
	defer p.stdinLock.Unlock()

	if !p.remoteControlRequested {
		p.remoteControlName = trimmed
		return true
	}
	p.remoteControlName = trimmed

	turn := struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}{
		Type: "user",
	}
	turn.Message.Role = "user"
	turn.Message.Content = "/rename " + trimmed

	raw, err := json.Marshal(turn)
	if err != nil {
		return false
	}

	// Counted before the write so a fast reply still finds it expected.
	p.pendingRenames.Add(1)
	if err := p.writeLineLocked(raw); err != nil {
		p.pendingRenames.Add(-1)
		return false
	}
	return true
}

// isRenameReply returns true for the harness's synthetic assistant + result
// reply to a /rename written by this protocol.
func (p *StreamJsonChatProtocol) isRenameReply(line string) bool {
	if p.pendingRenames.Load() <= 0 || !strings.Contains(line, "rename") {
		return false
	}
	var event struct {
		Type            string `json:"type"`
		LocalCommand    string `json:"local_command"`
		LocalCommandRun *struct {
			Command string `json:"command"`
		} `json:"local_command_run"`
	}
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		return false
	}
	if event.Type == "assistant" {
		return event.LocalCommandRun != nil && event.LocalCommandRun.Command == "rename"
	}
	if event.Type == "result" && event.LocalCommand == "rename" {
		for {
			cur := p.pendingRenames.Load()
			next := cur - 1
			if next < 0 {
				next = 0
			}
			if p.pendingRenames.CompareAndSwap(cur, next) {
				break
			}
		}
		return true
	}
	return false
}

func (p *StreamJsonChatProtocol) writeLineLocked(raw []byte) error {
	if p.stdinClosed {
		return io.ErrClosedPipe
	}
	stdin := p.proc.Stdin()
	if stdin == nil {
		return io.ErrClosedPipe
	}
	buf := make([]byte, len(raw)+1)
	copy(buf, raw)
	buf[len(raw)] = '\n'
	_, err := stdin.Write(buf)
	return err
}

// Close closes the process stdin pipe.
func (p *StreamJsonChatProtocol) Close() error {
	p.stdinLock.Lock()
	defer p.stdinLock.Unlock()
	if p.stdinClosed {
		return nil
	}
	p.stdinClosed = true
	if stdin := p.proc.Stdin(); stdin != nil {
		return stdin.Close()
	}
	return nil
}
