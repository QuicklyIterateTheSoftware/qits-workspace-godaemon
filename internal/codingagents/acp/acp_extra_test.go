package acp

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestItoaEdgeCases(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{7, "7"},
		{42, "42"},
		{-1, "-1"},
		{-12345, "-12345"},
	}
	for _, tc := range cases {
		if got := itoa(tc.in); got != tc.want {
			t.Errorf("itoa(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if u1, u2 := KimiChatUUIDForMessage("s", "a", 0), KimiChatUUIDForMessage("s", "a", -1); u1 == u2 {
		t.Fatalf("expected distinct uuids for index 0 and -1")
	}
}

func TestKimiEventNormalizerAdditionalBranches(t *testing.T) {
	n := NewKimiEventNormalizer("")
	if got := n.OnAcpUpdateJSON(json.RawMessage(`{invalid`)); len(got) != 0 {
		t.Fatalf("expected nil for invalid JSON, got %v", got)
	}
	if got := n.OnAcpUpdate(nil); len(got) != 0 {
		t.Fatalf("expected nil for nil update, got %v", got)
	}
	// Empty tool_call_update without failure emits nothing.
	if got := n.OnAcpUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-empty",
		"content":       "   ",
	}); len(got) != 0 {
		t.Fatalf("expected no emit for blank tool_call_update, got %v", got)
	}

	// message_chunk flushes thought; thought_chunk flushes assistant; tool_call flushes thought and defaults blank title.
	var out []string
	out = append(out, n.OnAcpUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": "t1"})...)
	out = append(out, n.OnAcpUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": "a1"})...)
	out = append(out, n.OnAcpUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"text": "t2"}})...)
	out = append(out, n.OnAcpUpdate(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-2", "title": "  "})...)
	out = append(out, n.OnAcpUpdate(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": "t3"})...)
	out = append(out, n.FinishTurn()...)
	if len(out) != 6 {
		t.Fatalf("expected 6 lines, got %d: %v", len(out), out)
	}
	if !strings.Contains(out[3], `"name":"tool"`) {
		t.Fatalf("expected default tool name, got %s", out[3])
	}
	if !strings.Contains(out[4], `"thinking":"t3"`) {
		t.Fatalf("expected flushed thought on FinishTurn, got %s", out[4])
	}

	// OnWireLine / OnWireObject edge cases.
	for _, line := range []string{"", "   ", "{bad", `{"config":{}}`, `{"session":{}}`} {
		if got := n.OnWireLine(line); len(got) != 0 {
			t.Fatalf("expected empty for %q, got %v", line, got)
		}
	}
	if got := n.OnWireObject(nil); len(got) != 0 {
		t.Fatalf("expected nil for nil wire object, got %v", got)
	}

	// User role with string, array, and blank.
	userLines := n.OnWireObject(map[string]any{"role": "user", "content": "hello"})
	if len(userLines) != 1 || !strings.Contains(userLines[0], `"text":"hello"`) {
		t.Fatalf("unexpected user line: %v", userLines)
	}
	userArr := n.OnWireObject(map[string]any{
		"role": "user",
		"content": []any{
			"hi ",
			map[string]any{"type": "text", "text": "there"},
			map[string]any{"type": "image", "data": "ignored"},
		},
	})
	if len(userArr) != 1 || !strings.Contains(userArr[0], `"text":"hi there"`) {
		t.Fatalf("unexpected user array line: %v", userArr)
	}
	if got := n.OnWireObject(map[string]any{"role": "user", "content": "   "}); len(got) != 0 {
		t.Fatalf("expected blank user dropped, got %v", got)
	}

	// Assistant role edge cases.
	if got := n.OnWireObject(map[string]any{"role": "assistant", "content": 123}); len(got) != 0 {
		t.Fatalf("expected non-string/slice assistant dropped, got %v", got)
	}
	asstLines := n.OnWireObject(map[string]any{
		"role": "assistant",
		"content": []any{
			"not-a-map",
			map[string]any{"type": "text", "text": "a"},
			map[string]any{"type": "thinking", "text": "think-fallback"},
			map[string]any{"type": "text", "text": "b"},
			map[string]any{"type": "tool_call", "toolCallId": "tc-9"},
			map[string]any{"type": "thinking", "thinking": "end-think"},
		},
	})
	if len(asstLines) != 5 {
		t.Fatalf("expected 5 assistant lines, got %d: %v", len(asstLines), asstLines)
	}
	if !strings.Contains(asstLines[1], `"thinking":"think-fallback"`) {
		t.Fatalf("expected thinking fallback from text field: %s", asstLines[1])
	}
	if !strings.Contains(asstLines[3], `"id":"tc-9","name":"tool"`) {
		t.Fatalf("expected tool_call with default name: %s", asstLines[3])
	}
	if !strings.Contains(asstLines[4], `"thinking":"end-think"`) {
		t.Fatalf("expected trailing thinking flushed: %s", asstLines[4])
	}

	// Tool role with content and blank content.
	toolLines := n.OnWireObject(map[string]any{"role": "tool", "tool_call_id": "tc-9", "content": "ok"})
	if len(toolLines) != 1 || !strings.Contains(toolLines[0], `"content":"ok"`) {
		t.Fatalf("unexpected tool line: %v", toolLines)
	}
	if got := n.OnWireObject(map[string]any{"role": "tool", "tool_call_id": "tc-9", "content": ""}); len(got) != 0 {
		t.Fatalf("expected blank tool line dropped, got %v", got)
	}

	// Helper edge cases.
	if got := textOf(nil); got != "" {
		t.Fatalf("textOf(nil) = %q", got)
	}
	if got := textOf(123); got != "" {
		t.Fatalf("textOf(123) = %q", got)
	}
	if got := plainText(nil); got != "" {
		t.Fatalf("plainText(nil) = %q", got)
	}
	if got := plainText(123); got != "" {
		t.Fatalf("plainText(123) = %q", got)
	}
	if got := toolContentText(nil); got != "" {
		t.Fatalf("toolContentText(nil) = %q", got)
	}
	if got := toolContentText(123); got != "" {
		t.Fatalf("toolContentText(123) = %q", got)
	}
	if got := toolContentText(map[string]any{"content": "inner"}); got != "inner" {
		t.Fatalf("toolContentText(map.content) = %q", got)
	}
	if got := toolContentText(map[string]any{"text": "direct"}); got != "direct" {
		t.Fatalf("toolContentText(map.text) = %q", got)
	}
	if got := toolContentText([]any{"x", map[string]any{"text": "y"}, map[string]any{"content": "z"}}); got != "xyz" {
		t.Fatalf("toolContentText(slice) = %q", got)
	}
}

func TestAcpChatProtocolEdgeCases(t *testing.T) {
	// Nil pipes: readLoop exits cleanly, Close is idempotent, Interrupt returns false, write fails.
	protoNil := NewAcpChatProtocol(commands.ProcessPipes{}, AcpSessionConfig{})
	if protoNil.Interrupt() {
		t.Fatal("Interrupt must return false with no session")
	}
	if err := protoNil.writeMessage(map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("expected marshal error")
	}
	if err := protoNil.writeMessage(map[string]any{"ok": true}); err == nil {
		t.Fatal("expected closed pipe error for nil stdin")
	}
	// Direct emit before Start (nil wire) must not panic.
	protoNil.emit(`{}`)
	ended := make(chan struct{})
	protoNil.Start(commands.ChatWireFunc(func(string) {}), func() { close(ended) })
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for nil-stdout readLoop to finish")
	}
	if err := protoNil.Close(); err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}
	if err := protoNil.Close(); err != nil {
		t.Fatalf("second Close must be idempotent, got %v", err)
	}

	// Test initialize failure, prompt with no session, malformed JSON, unknown notification,
	// non-numeric/unknown response id, permission fallback/cancel, and callback panic recovery.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var mu sync.Mutex
	var emitted []string
	wire := commands.ChatWireFunc(func(line string) {
		mu.Lock()
		emitted = append(emitted, line)
		mu.Unlock()
	})
	proto := NewAcpChatProtocol(commands.ProcessPipes{StdinPipe: inW, StdoutPipe: outR}, AcpSessionConfig{
		Cwd: "/tmp",
		OnSessionID: func(string) {
			panic("boom")
		},
	})
	clientMsgs := make(chan map[string]any, 16)
	go func() {
		r := bufio.NewReader(inR)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				close(clientMsgs)
				return
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				clientMsgs <- m
			}
		}
	}()
	readMsg := func() map[string]any {
		t.Helper()
		select {
		case m := <-clientMsgs:
			return m
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for client msg")
			return nil
		}
	}
	writeServer := func(s string) {
		t.Helper()
		if _, err := io.WriteString(outW, s+"\n"); err != nil {
			t.Fatalf("writeServer failed: %v", err)
		}
	}

	ended2 := make(chan struct{})
	proto.Start(wire, func() { close(ended2) })
	initMsg := readMsg()
	if initMsg["method"] != "initialize" {
		t.Fatalf("expected initialize, got %v", initMsg)
	}
	// Fail initialize so session is never established.
	writeServer(`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"nope"}}`)
	// Prompt without session emits error envelope.
	proto.SendUser("unsent")

	// Malformed JSON, unknown notification (no id), bad response id, unknown response id.
	writeServer(`not-json`)
	writeServer(`{"jsonrpc":"2.0","method":"unknown/notification","params":{}}`)
	writeServer(`{"jsonrpc":"2.0","id":"not-int","result":{}}`)
	writeServer(`{"jsonrpc":"2.0","id":999,"result":{}}`)

	// Permission fallback (first option when no allow*), then empty options (cancelled).
	writeServer(`{"jsonrpc":"2.0","id":10,"method":"session/request_permission","params":{"options":[{"optionId":"opt0","kind":"reject_once"}]}}`)
	p1 := readMsg()
	b1, _ := json.Marshal(p1["result"])
	if !strings.Contains(string(b1), `"optionId":"opt0"`) {
		t.Fatalf("expected fallback opt0, got %s", b1)
	}
	writeServer(`{"jsonrpc":"2.0","id":11,"method":"session/request_permission","params":{"options":[]}}`)
	p2 := readMsg()
	b2, _ := json.Marshal(p2["result"])
	if !strings.Contains(string(b2), `"outcome":"cancelled"`) {
		t.Fatalf("expected cancelled outcome, got %s", b2)
	}

	// Also exercise direct onResponse panic recovery.
	pc := &pendingCall{ch: make(chan callOutcome, 1), onResult: func(json.RawMessage) { panic("cb boom") }}
	proto.pendingMu.Lock()
	proto.pending[555] = pc
	proto.pendingMu.Unlock()
	proto.onResponse(json.RawMessage(`555`), json.RawMessage(`{}`), nil)
	<-pc.ch

	// Wait for unsent error envelope.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := strings.Contains(strings.Join(emitted, "\n"), "was not delivered")
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = proto.Close()
	_ = outW.Close()
	<-ended2

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(emitted, "\n"), "was not delivered") {
		t.Fatalf("expected undelivered error envelope, got %v", emitted)
	}
}

func TestAcpChatProtocolOnSessionIDPanicRecovered(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	proto := NewAcpChatProtocol(commands.ProcessPipes{StdinPipe: inW, StdoutPipe: outR}, AcpSessionConfig{
		Cwd: "/tmp",
		OnSessionID: func(string) {
			panic("callback panic")
		},
	})
	ended := make(chan struct{})
	proto.Start(commands.ChatWireFunc(func(string) {}), func() { close(ended) })

	r := bufio.NewReader(inR)
	_, _ = r.ReadString('\n') // initialize
	_, _ = io.WriteString(outW, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`+"\n")
	_, _ = r.ReadString('\n') // session/new
	_, _ = io.WriteString(outW, `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"sid-panic"}}`+"\n")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && proto.getSessionID() == "" {
		time.Sleep(5 * time.Millisecond)
	}
	if proto.getSessionID() != "sid-panic" {
		t.Fatalf("expected sid-panic, got %q", proto.getSessionID())
	}
	// Drain client writes while closing.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, inR)
	}()
	_ = proto.Close()
	_ = outW.Close()
	<-ended
	<-done
}
