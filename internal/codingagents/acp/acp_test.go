package acp

import (
	"bufio"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestKimiChatUUIDMatchesJavaNameUUIDFromBytes(t *testing.T) {
	// Independent computation of Java UUID.nameUUIDFromBytes("qits-kimi:tool:call-1").
	sum := md5.Sum([]byte("qits-kimi:tool:call-1"))
	sum[6] = (sum[6] & 0x0f) | 0x30
	sum[8] = (sum[8] & 0x3f) | 0x80
	expected := hex.EncodeToString(sum[0:4]) + "-" +
		hex.EncodeToString(sum[4:6]) + "-" +
		hex.EncodeToString(sum[6:8]) + "-" +
		hex.EncodeToString(sum[8:10]) + "-" +
		hex.EncodeToString(sum[10:16])

	got := KimiChatUUIDForToolCall("call-1")
	if got != expected {
		t.Fatalf("got %q, want %q", got, expected)
	}
	if got2 := KimiChatUUIDForToolCall("call-1"); got2 != got {
		t.Fatalf("expected deterministic uuid, got %q != %q", got2, got)
	}
	if res := KimiChatUUIDForToolResult("call-1"); res == got {
		t.Fatalf("tool result uuid must differ from tool call uuid")
	}
}

func TestAcpMcpServerStringRedactsHeaders(t *testing.T) {
	srv := NewAcpMcpServer("ext", "https://example.com/mcp", []string{"read"}, map[string]string{
		"Authorization": "Bearer super-secret-value",
		"X-Api-Key":     "top-secret",
	})
	out := srv.String()
	if strings.Contains(out, "super-secret-value") || strings.Contains(out, "top-secret") {
		t.Fatalf("String() leaked header values: %s", out)
	}
	if !strings.Contains(out, "Authorization") || !strings.Contains(out, "X-Api-Key") {
		t.Fatalf("String() missing header keys: %s", out)
	}
}

func TestKimiEventNormalizerCoalescesAndMatchesWire(t *testing.T) {
	live := NewKimiEventNormalizer("session_abc")
	var liveLines []string
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "agent_thought_chunk",
		"content":       map[string]any{"type": "text", "text": "Think "},
	})...)
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "agent_thought_chunk",
		"content":       map[string]any{"type": "text", "text": "more"},
	})...)
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "Hello "},
	})...)
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "world"},
	})...)
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "tc-1",
		"title":         "read_file",
	})...)
	// Streamed tool_call_update emits only once per toolCallId.
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-1",
		"content":       []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "first"}}},
	})...)
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-1",
		"content":       []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "second"}}},
	})...)
	liveLines = append(liveLines, live.OnAcpUpdate(map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-fail",
		"status":        "failed",
		"content":       "boom",
	})...)
	liveLines = append(liveLines, live.FinishTurn()...)

	// 1 thought, 1 text, 1 tool_use, 1 tool_result (deduped), 1 failed tool_result, 1 result end_turn
	if len(liveLines) != 6 {
		t.Fatalf("expected 6 normalized lines, got %d: %v", len(liveLines), liveLines)
	}
	if !strings.Contains(liveLines[0], `"thinking":"Think more"`) {
		t.Fatalf("unexpected thought line: %s", liveLines[0])
	}
	if !strings.Contains(liveLines[1], `"text":"Hello world"`) {
		t.Fatalf("unexpected assistant line: %s", liveLines[1])
	}
	if !strings.Contains(liveLines[4], `"is_error":true`) {
		t.Fatalf("expected error tool_result: %s", liveLines[4])
	}
	if !strings.Contains(liveLines[5], `"type":"result","subtype":"end_turn"`) {
		t.Fatalf("expected end_turn result: %s", liveLines[5])
	}

	// wire.jsonl produces identical uuids for matching assistant/thinking/tool events.
	wire := NewKimiEventNormalizer("session_abc")
	if got := wire.OnWireLine(`{"metadata":{"version":1}}`); len(got) != 0 {
		t.Fatalf("expected metadata dropped, got %v", got)
	}
	wireLines := wire.OnWireLine(`{"role":"assistant","content":[{"type":"thinking","thinking":"Think more"},{"type":"text","text":"Hello world"},{"type":"tool_use","id":"tc-1","name":"read_file"}]}`)
	if len(wireLines) != 3 {
		t.Fatalf("expected 3 wire lines, got %d", len(wireLines))
	}
	for i := 0; i < 3; i++ {
		if extractUUID(liveLines[i]) != extractUUID(wireLines[i]) {
			t.Fatalf("uuid mismatch at %d: live=%s wire=%s", i, liveLines[i], wireLines[i])
		}
	}

	// Sidechain normalizer tags envelopes and isolates uuid scope.
	sc := NewKimiEventNormalizer("session_abc").AsSidechain("sub-1")
	scLines := sc.OnWireLine(`{"role":"assistant","content":"hi"}`)
	if len(scLines) != 1 || !strings.Contains(scLines[0], `"isSidechain":true`) || !strings.Contains(scLines[0], `"agentId":"sub-1"`) {
		t.Fatalf("expected sidechain envelope, got %v", scLines)
	}
	sc.Reset()
	scLinesAgain := sc.OnWireLine(`{"role":"assistant","content":"hi"}`)
	if extractUUID(scLines[0]) != extractUUID(scLinesAgain[0]) {
		t.Fatalf("expected Reset to restore message index uuids")
	}
}

func extractUUID(line string) string {
	var obj struct {
		UUID string `json:"uuid"`
	}
	_ = json.Unmarshal([]byte(line), &obj)
	return obj.UUID
}

func TestAcpChatProtocolHandshakePromptPermissionsAndCancel(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	proc := commands.ProcessPipes{StdinPipe: inW, StdoutPipe: outR}

	var mu sync.Mutex
	var emitted []string
	wire := commands.ChatWireFunc(func(line string) {
		mu.Lock()
		emitted = append(emitted, line)
		mu.Unlock()
	})
	sessionIDCh := make(chan string, 1)
	ended := make(chan struct{})

	proto := NewAcpChatProtocol(proc, AcpSessionConfig{
		Cwd: "/workspace",
		McpServers: []AcpMcpServer{
			NewAcpMcpServer("qits", "http://mcp.local/mcp", []string{"work_details"}, map[string]string{
				"Z-Key":         "z-val",
				"Authorization": "Bearer tok",
			}),
		},
		OnSessionID: func(id string) { sessionIDCh <- id },
	})
	if proto.Rename("ignored") {
		t.Fatalf("Rename must return false for ACP")
	}

	proto.Start(wire, func() { close(ended) })

	// Queue a prompt right after Start — must wait until handshake finishes.
	proto.SendUser("hello kimi")

	// Read client writes continuously so synchronous io.Pipe writes (e.g. Interrupt/Close) never deadlock.
	clientMsgs := make(chan map[string]any, 16)
	go func() {
		reader := bufio.NewReader(inR)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				close(clientMsgs)
				return
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err == nil {
				clientMsgs <- m
			}
		}
	}()
	readMsg := func() map[string]any {
		t.Helper()
		select {
		case m, ok := <-clientMsgs:
			if !ok {
				t.Fatal("client pipe closed unexpectedly")
			}
			return m
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for client message")
			return nil
		}
	}
	writeServer := func(msg string) {
		t.Helper()
		if _, err := io.WriteString(outW, msg+"\n"); err != nil {
			t.Fatalf("failed writing server message: %v", err)
		}
	}

	// 1. initialize
	initMsg := readMsg()
	if initMsg["method"] != "initialize" {
		t.Fatalf("expected initialize, got %v", initMsg)
	}
	writeServer(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`)

	// 2. session/new with MCP servers & sorted headers
	newMsg := readMsg()
	if newMsg["method"] != "session/new" {
		t.Fatalf("expected session/new, got %v", newMsg)
	}
	rawParams, _ := json.Marshal(newMsg["params"])
	if !strings.Contains(string(rawParams), `"Authorization":"Bearer tok","Z-Key":"z-val"`) &&
		!strings.Contains(string(rawParams), `"Authorization":"Bearer tok"`) {
		t.Fatalf("expected MCP server headers in session/new, got %s", string(rawParams))
	}
	writeServer(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"session_test_1"}}`)

	select {
	case sid := <-sessionIDCh:
		if sid != "session_test_1" {
			t.Fatalf("got sessionId %q, want session_test_1", sid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnSessionID")
	}

	// 3. session/prompt
	promptMsg := readMsg()
	if promptMsg["method"] != "session/prompt" {
		t.Fatalf("expected session/prompt, got %v", promptMsg)
	}

	// Incoming permission request: pick allow_once over reject_once.
	writeServer(`{"jsonrpc":"2.0","id":"perm-1","method":"session/request_permission","params":{"options":[{"optionId":"no","kind":"reject_once"},{"optionId":"yes","kind":"allow_once"}]}}`)
	permReply := readMsg()
	if permReply["id"] != "perm-1" {
		t.Fatalf("expected echoed string id perm-1, got %v", permReply["id"])
	}
	replyJSON, _ := json.Marshal(permReply["result"])
	if !strings.Contains(string(replyJSON), `"outcome":"selected"`) || !strings.Contains(string(replyJSON), `"optionId":"yes"`) {
		t.Fatalf("expected auto-approved optionId yes, got %s", string(replyJSON))
	}

	// Unknown method returns -32601.
	writeServer(`{"jsonrpc":"2.0","id":99,"method":"fs/readTextFile","params":{}}`)
	errReply := readMsg()
	if errReply["error"] == nil {
		t.Fatalf("expected error response for unknown method, got %v", errReply)
	}

	// Streaming update + prompt completion.
	writeServer(`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi back"}}}}`)
	writeServer(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`)

	// Interrupt sends session/cancel.
	if !proto.Interrupt() {
		t.Fatal("expected Interrupt to return true")
	}
	cancelMsg := readMsg()
	if cancelMsg["method"] != "session/cancel" {
		t.Fatalf("expected session/cancel, got %v", cancelMsg)
	}

	// Wait for the reader goroutine to emit end_turn before closing the stream.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := strings.Contains(strings.Join(emitted, "\n"), `"type":"result","subtype":"end_turn"`)
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	_ = proto.Close()
	_ = outW.Close()

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onEnd")
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(emitted, "\n")
	if !strings.Contains(joined, `"type":"user","text":"hello kimi"`) {
		t.Fatalf("missing user echo: %s", joined)
	}
	if !strings.Contains(joined, `"text":"hi back"`) {
		t.Fatalf("missing coalesced assistant message: %s", joined)
	}
	if !strings.Contains(joined, `"type":"result","subtype":"end_turn"`) {
		t.Fatalf("missing end_turn result: %s", joined)
	}
}

func TestAcpChatProtocolResumeUsesSessionResume(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	proc := commands.ProcessPipes{StdinPipe: inW, StdoutPipe: outR}
	proto := NewAcpChatProtocol(proc, AcpSessionConfig{
		Cwd:             "/workspace",
		ResumeSessionID: "session_prev",
	})
	ended := make(chan struct{})
	proto.Start(commands.ChatWireFunc(func(string) {}), func() { close(ended) })

	reader := bufio.NewReader(inR)
	_, _ = reader.ReadString('\n') // initialize
	_, _ = io.WriteString(outW, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`+"\n")
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading session/resume: %v", err)
	}
	if !strings.Contains(line, `"method":"session/resume"`) || !strings.Contains(line, `"sessionId":"session_prev"`) {
		t.Fatalf("expected session/resume, got %s", line)
	}
	_ = proto.Close()
	_ = outW.Close()
	<-ended
}
