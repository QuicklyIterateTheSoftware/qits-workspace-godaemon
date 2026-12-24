package commands

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func newPipeEchoProcess(announcements ...string) (ProcessPipes, *io.PipeWriter, func()) {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	outCh := make(chan string, 64)
	for _, a := range announcements {
		outCh <- a + "\n"
	}
	go func() {
		defer stdoutW.Close()
		for line := range outCh {
			if _, err := io.WriteString(stdoutW, line); err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(outCh)
		reader := bufio.NewReader(stdinR)
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				outCh <- line
			}
			if err != nil {
				return
			}
		}
	}()

	cleanup := func() {
		_ = stdinW.Close()
		_ = stdoutR.Close()
	}
	return ProcessPipes{StdinPipe: stdinW, StdoutPipe: stdoutR}, stdinW, cleanup
}

func takeLine(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case line := <-ch:
		return line
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for line on wire")
		return ""
	}
}

func TestStreamJsonRemoteControlOnInitOnce(t *testing.T) {
	const initLine = `{"type":"system","subtype":"init"}`
	proc, _, cleanup := newPipeEchoProcess(initLine, initLine)
	defer cleanup()

	proto := NewStreamJsonChatProtocol(proc, "cmd-1", "refining/some-epic")
	lines := make(chan string, 16)
	proto.Start(ChatWireFunc(func(s string) { lines <- s }), func() {})

	if got := takeLine(t, lines); got != initLine {
		t.Fatalf("first line = %q, want init", got)
	}
	if got := takeLine(t, lines); got != initLine {
		t.Fatalf("second line = %q, want second init", got)
	}
	ctrl := takeLine(t, lines)
	var parsed struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype string `json:"subtype"`
			Enabled bool   `json:"enabled"`
			Name    string `json:"name"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(ctrl), &parsed); err != nil {
		t.Fatalf("invalid control_request %q: %v", ctrl, err)
	}
	if parsed.Type != "control_request" || parsed.Request.Subtype != "remote_control" ||
		!parsed.Request.Enabled || parsed.Request.Name != "refining/some-epic" {
		t.Fatalf("unexpected control_request: %+v", parsed)
	}

	proto.SendUser("ping")
	first := takeLine(t, lines)
	second := takeLine(t, lines)
	if strings.Contains(first, "control_request") || strings.Contains(second, "control_request") {
		t.Fatalf("second init must not trigger a second control_request: %q / %q", first, second)
	}
	_ = proto.Close()
}

func TestStreamJsonRenameBeforeAndAfterInitAndSwallowReply(t *testing.T) {
	const (
		initLine        = `{"type":"system","subtype":"init"}`
		renameAssistant = `{"type":"assistant","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"Session renamed to: probe"}]},"local_command_run":{"command":"rename","args":"probe"}}`
		renameResult    = `{"type":"result","subtype":"success","is_error":false,"num_turns":0,"result":"Session renamed to: probe","local_command":"rename"}`
	)

	// Rename before init swaps the name carried by the enable request.
	proc, _, cleanup := newPipeEchoProcess(initLine)
	defer cleanup()
	proto := NewStreamJsonChatProtocol(proc, "cmd-2", "old-name")
	if !proto.Rename("new-name") {
		t.Fatal("expected Rename before init to return true")
	}
	lines := make(chan string, 16)
	proto.Start(ChatWireFunc(func(s string) { lines <- s }), func() {})
	_ = takeLine(t, lines)
	enable := takeLine(t, lines)
	if !strings.Contains(enable, `"name":"new-name"`) {
		t.Fatalf("expected renamed enable payload, got %q", enable)
	}
	_ = proto.Close()

	// Rename after init sends /rename string turn, swallows reply, does not swallow user's own /rename.
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	go func() {
		defer stdoutW.Close()
		_, _ = io.WriteString(stdoutW, initLine+"\n")
		reader := bufio.NewReader(stdinR)
		for {
			l, err := reader.ReadString('\n')
			if l != "" {
				_, _ = io.WriteString(stdoutW, l)
				if strings.Contains(l, `"/rename `) {
					_, _ = io.WriteString(stdoutW, renameAssistant+"\n"+renameResult+"\n")
				}
			}
			if err != nil {
				return
			}
		}
	}()
	defer stdinW.Close()
	defer stdoutR.Close()

	p2 := NewStreamJsonChatProtocol(ProcessPipes{StdinPipe: stdinW, StdoutPipe: stdoutR}, "cmd-3", "initial")
	l2 := make(chan string, 32)
	p2.Start(ChatWireFunc(func(s string) { l2 <- s }), func() {})
	_ = takeLine(t, l2) // init
	_ = takeLine(t, l2) // control_request echo

	if !p2.Rename(`probe "q"`) {
		t.Fatal("expected Rename after init to return true")
	}
	renameEcho := takeLine(t, l2)
	want := `{"type":"user","message":{"role":"user","content":"/rename probe \"q\""}}`
	if renameEcho != want {
		t.Fatalf("rename turn = %q, want %q", renameEcho, want)
	}

	// Next user turn should see no leaked rename assistant/result lines.
	p2.SendUser("hello")
	got1 := takeLine(t, l2)
	got2 := takeLine(t, l2)
	for _, g := range []string{got1, got2} {
		if strings.Contains(g, "Session renamed") {
			t.Fatalf("harness rename reply leaked onto wire: %q", g)
		}
	}

	// User-typed /rename is NOT swallowed.
	p2.SendUser("/rename probe")
	var seen []string
	for i := 0; i < 4; i++ {
		seen = append(seen, takeLine(t, l2))
	}
	joined := strings.Join(seen, "\n")
	if !strings.Contains(joined, renameAssistant) || !strings.Contains(joined, renameResult) {
		t.Fatalf("expected user's own /rename reply to pass through, got: %s", joined)
	}
	_ = p2.Close()

	// Blank name disables remote control and refuses Rename.
	procOff, _, cleanOff := newPipeEchoProcess(initLine)
	defer cleanOff()
	pOff := NewStreamJsonChatProtocol(procOff, "cmd-4", "  ")
	if pOff.Rename("x") {
		t.Fatal("expected Rename to return false when remote control is off")
	}
	_ = pOff.Close()
}

type recordingSink struct {
	mu   sync.Mutex
	buf  strings.Builder
	open bool
}

func newRecordingSink() *recordingSink {
	return &recordingSink{open: true}
}

func (s *recordingSink) Write(data string) {
	s.mu.Lock()
	s.buf.WriteString(data)
	s.mu.Unlock()
}

func (s *recordingSink) IsOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}

func (s *recordingSink) Text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *recordingSink) Reset() {
	s.mu.Lock()
	s.buf.Reset()
	s.mu.Unlock()
}

func TestChatSessionStitchingAndErrorResults(t *testing.T) {
	store := NewCommandStore()
	logs := NewCommandLogService(store, nil)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Imported transcript contains u1 and u2.
	logs.ImportLines([]PendingLogLine{
		{CommandID: "chat-1", Sequence: 10, Channel: apigen.LogChannelTranscript, Content: `{"uuid":"u1","type":"user","message":{"role":"user","content":"first"}}`, Timestamp: t0},
		{CommandID: "chat-1", Sequence: 11, Channel: apigen.LogChannelTranscript, Content: `{"uuid":"u2","type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"answer"}]}}`, Timestamp: t0.Add(time.Second)},
	})

	sess := newChatSession("chat-1", nil, time.Second, nil, nil, nil, logs, logs, nil, nil)
	sess.emitLine(`{"type":"user","text":"first"}`)
	sess.emitLine(`{"uuid":"u2","type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"answer"}]}}`)
	sess.emitLine(`{"type":"result","subtype":"error","is_error":true,"result":"boom"}`)

	sink := newRecordingSink()
	sess.Attach(sink)
	got := sink.Text()
	if strings.Count(got, `"uuid":"u2"`) != 1 {
		t.Fatalf("expected u2 replayed exactly once, got:\n%s", got)
	}
	if !strings.Contains(got, `"uuid":"u1"`) || !strings.Contains(got, `"result":"boom"`) {
		t.Fatalf("expected transcript head + error result tail, got:\n%s", got)
	}
	// Synthetic echo before seam should not be duplicated.
	if strings.Contains(got, `{"type":"user","text":"first"}`) {
		t.Fatalf("unexpected pre-seam synthetic echo in stitched replay:\n%s", got)
	}
	// Error result must be recorded on OUTPUT.
	if out := logs.Log("chat-1", apigen.LogSeverity{}, apigen.LogChannelOutput); len(out) != 1 || !IsErrorResultLine(out[0].Content) {
		t.Fatalf("expected error result logged to OUTPUT, got %+v", out)
	}
}

func TestIsErrorResultLine(t *testing.T) {
	if !IsErrorResultLine(`{"type":"result","is_error":true}`) {
		t.Fatal("expected is_error:true to match")
	}
	if !IsErrorResultLine(`{"type":"result","subtype":"error"}`) {
		t.Fatal("expected subtype:error to match")
	}
	if IsErrorResultLine(`{"type":"result","subtype":"success","is_error":false}`) {
		t.Fatal("success result must not match")
	}
	if IsErrorResultLine(`not json`) {
		t.Fatal("non-JSON must not match")
	}
}
