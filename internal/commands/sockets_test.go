//go:build linux

package commands

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCommandSocketsPathParsing(t *testing.T) {
	if !IsCommandSocket("/terminal/commands/abc") || !IsCommandSocket("/chat/commands/abc") {
		t.Fatal("expected valid command socket paths")
	}
	if id, ok := CommandIDOf("/terminal/commands/abc"); !ok || id != "abc" {
		t.Fatalf("got (%q, %v), want (abc, true)", id, ok)
	}
	if id, ok := CommandIDOf("/chat/commands/xyz"); !ok || id != "xyz" {
		t.Fatalf("got (%q, %v), want (xyz, true)", id, ok)
	}
	for _, bad := range []string{"/terminal/commands/", "/terminal/commands/a/b", "/commands", ""} {
		if _, ok := CommandIDOf(bad); ok {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestCommandSocketsTerminalEndToEnd(t *testing.T) {
	workspace := t.TempDir()
	store := NewCommandStore()
	reg := NewCommandRegistry(workspace, 2*time.Second)
	var sockets *CommandSockets
	lifecycle := NewCommandLifecycleService(store, func() {
		if sockets != nil {
			sockets.CommandsChanged()
		}
	})
	svc := NewCommandService(store, reg, lifecycle, NewCommandLogService(store, nil),
		testCheckout{branch: "main", commit: "0123456"},
		testActions{list: []ResolvedAction{
			{ID: "echo", Name: "Echo", ExecuteScript: "cat", Interactive: true},
			{ID: "last", Name: "Last", ExecuteScript: "read line; printf 'last words\\n'; exit 0", Interactive: true},
		}},
	)
	sockets = NewCommandSockets(reg, func(id string) bool {
		cmd, err := svc.Get(id)
		return err != nil || !cmd.IsRunning()
	})

	srv := httptest.NewServer(sockets)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Attaching to a missing/finished command emits exact dialect refusal and closes cleanly (1000).
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/terminal/commands/missing", TerminalGone},
		{"/chat/commands/missing", ChatGone},
	} {
		conn, _, err := websocket.Dial(ctx, wsBase+tc.path, nil)
		if err != nil {
			t.Fatalf("Dial %s: %v", tc.path, err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("Read %s: %v", tc.path, err)
		}
		if string(data) != tc.want {
			t.Fatalf("%s refusal = %q, want %q", tc.path, string(data), tc.want)
		}
		_, _, err = conn.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("%s close status = %v, want 1000", tc.path, websocket.CloseStatus(err))
		}
		_ = conn.CloseNow()
	}

	// Live terminal: keystrokes reach PTY, move draft flag, resize works, bad frames ignored, close detaches only.
	echoCmd, err := svc.Launch("echo")
	if err != nil {
		t.Fatalf("Launch echo: %v", err)
	}
	defer reg.Terminate(echoCmd.ID)

	conn, _, err := websocket.Dial(ctx, wsBase+"/terminal/commands/"+echoCmd.ID, nil)
	if err != nil {
		t.Fatalf("Dial echo: %v", err)
	}
	_ = conn.Write(ctx, websocket.MessageText, []byte("not json"))
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"unknown"}`))
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`))
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"data","data":"half typ"}`))

	awaitWSContains(t, ctx, conn, "half typ")
	if !reg.HasDraft(echoCmd.ID) {
		t.Fatal("expected draft=true from browser data frame")
	}
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"data","data":"ed\r"}`))
	waitUntil(t, func() bool { return !reg.HasDraft(echoCmd.ID) }, 5*time.Second)

	// Closing detaches without killing the command.
	_ = conn.Close(websocket.StatusNormalClosure, "")
	time.Sleep(100 * time.Millisecond)
	if !reg.IsRunning(echoCmd.ID) {
		t.Fatal("closing WS must detach, not terminate")
	}

	// Command ending closes attached socket cleanly with 1000 after final output.
	lastCmd, err := svc.Launch("last")
	if err != nil {
		t.Fatalf("Launch last: %v", err)
	}
	conn2, _, err := websocket.Dial(ctx, wsBase+"/terminal/commands/"+lastCmd.ID, nil)
	if err != nil {
		t.Fatalf("Dial last: %v", err)
	}
	_ = conn2.Write(ctx, websocket.MessageText, []byte(`{"type":"data","data":"go\n"}`))

	var combined strings.Builder
	var closeStatus websocket.StatusCode
	for {
		_, data, rerr := conn2.Read(ctx)
		if rerr != nil {
			closeStatus = websocket.CloseStatus(rerr)
			break
		}
		combined.Write(data)
	}
	if closeStatus != websocket.StatusNormalClosure {
		t.Fatalf("expected clean close 1000 on command exit, got %v", closeStatus)
	}
	if !strings.Contains(combined.String(), "last words") {
		t.Fatalf("final output missing before close: %q", combined.String())
	}
	if sockets.AttachedCommands() != 0 {
		t.Fatalf("expected 0 attached commands after close, got %d", sockets.AttachedCommands())
	}
}

type mockChatProtocol struct {
	mu          sync.Mutex
	wire        ChatWire
	onEnd       func()
	interrupted atomic.Bool
	closed      atomic.Bool
}

func (m *mockChatProtocol) Start(wire ChatWire, onEnd func()) {
	m.mu.Lock()
	m.wire = wire
	m.onEnd = onEnd
	m.mu.Unlock()
}

func (m *mockChatProtocol) SendUser(text string) {
	m.mu.Lock()
	w := m.wire
	m.mu.Unlock()
	if w != nil {
		w.Emit(`{"type":"user","text":"` + text + `"}`)
		w.Emit(`{"type":"assistant","text":"echo:` + text + `"}`)
	}
}

func (m *mockChatProtocol) Rename(string) bool { return false }

func (m *mockChatProtocol) Interrupt() bool {
	m.interrupted.Store(true)
	return true
}

func (m *mockChatProtocol) Close() error {
	m.closed.Store(true)
	return nil
}

func TestCommandSocketsChatFramesAndInterrupt(t *testing.T) {
	workspace := t.TempDir()
	reg := NewCommandRegistry(workspace, 300*time.Millisecond)
	var mock *mockChatProtocol
	_, err := reg.StartChat(CommandSpec{
		ID:     "chat-ws-1",
		Script: "exec sleep 30",
	}, func(_ ChatProcess, _ string) ChatProtocol {
		mock = &mockChatProtocol{}
		return mock
	})
	if err != nil {
		t.Fatalf("StartChat: %v", err)
	}
	defer reg.Terminate("chat-ws-1")

	sockets := NewCommandSockets(reg, nil)
	srv := httptest.NewServer(sockets)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsBase+"/chat/commands/chat-ws-1", nil)
	if err != nil {
		t.Fatalf("Dial chat: %v", err)
	}
	defer conn.CloseNow()

	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"user","text":"hello"}`))
	awaitWSContains(t, ctx, conn, "echo:hello")

	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"interrupt"}`))
	waitUntil(t, func() bool { return mock != nil && mock.interrupted.Load() }, 5*time.Second)
}

// awaitWSContains reads until needle came, at most 20 s, and returns all it
// read. One message may carry more than needle: what came with it is not read
// again by the next call.
func awaitWSContains(t *testing.T, ctx context.Context, conn *websocket.Conn, needle string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var buf strings.Builder
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timed out waiting for %q; got %q", needle, buf.String())
			}
			t.Fatalf("Read error waiting for %q: %v (got %q)", needle, err, buf.String())
		}
		buf.Write(data)
		if strings.Contains(buf.String(), needle) {
			return buf.String()
		}
	}
}

func waitUntil(t *testing.T, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}
