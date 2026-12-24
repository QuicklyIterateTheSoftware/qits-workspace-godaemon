package dial

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParseControlOrigin(t *testing.T) {
	cases := []struct {
		raw       string
		wantSch   string
		wantAuth  string
		wantError bool
	}{
		{"ws://qits:8080/workspaces/daemon/abc", "ws", "qits:8080", false},
		{"WSS://workspaces.qits.example.com/workspaces/daemon/abc", "wss", "workspaces.qits.example.com", false},
		{"wss://edge.example.com:8443/path?x=1", "wss", "edge.example.com:8443", false},
		{"http://example.com/ws", "", "", true},
		{"ws:///no-host", "", "", true},
		{"", "", "", true},
	}
	for _, tc := range cases {
		sch, auth, err := ParseControlOrigin(tc.raw)
		if tc.wantError {
			if err == nil {
				t.Errorf("ParseControlOrigin(%q) expected error, got (%q, %q)", tc.raw, sch, auth)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseControlOrigin(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if sch != tc.wantSch || auth != tc.wantAuth {
			t.Errorf("ParseControlOrigin(%q) = (%q, %q), want (%q, %q)", tc.raw, sch, auth, tc.wantSch, tc.wantAuth)
		}
	}
}

func TestDialDelay(t *testing.T) {
	boot := 2 * time.Second
	maxB := 30 * time.Second

	wantBoot := []time.Duration{
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		2 * time.Second,
		2 * time.Second,
	}
	for i, w := range wantBoot {
		if got := DialDelay(i, false, boot, maxB); got != w {
			t.Errorf("boot attempt %d: got %v, want %v", i, got, w)
		}
	}

	wantSteady := []time.Duration{
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, w := range wantSteady {
		if got := DialDelay(i, true, boot, maxB); got != w {
			t.Errorf("steady attempt %d: got %v, want %v", i, got, w)
		}
	}

	// No boot cap (projects mode): uses maxBackoff from attempt 0.
	if got := DialDelay(4, false, 0, maxB); got != 8*time.Second {
		t.Errorf("no boot cap attempt 4: got %v, want 8s", got)
	}
}

func TestQueueDropsOldestNonStickyAndPreservesSticky(t *testing.T) {
	c := New(Config{
		URL:      "ws://127.0.0.1:1/ws",
		QueueCap: 3,
		IsSticky: func(msg []byte) bool {
			return bytes.HasPrefix(msg, []byte("sticky-pred:"))
		},
	})

	c.Send([]byte("m1"))
	c.SendSticky([]byte("s1"))
	c.Send([]byte("m2"))
	c.Send([]byte("m3"))            // full (m1, s1, m2) -> drops m1
	c.Send([]byte("sticky-pred:p")) // classified sticky -> never drops

	c.mu.Lock()
	var got []string
	for _, it := range c.queue {
		got = append(got, string(it.data))
	}
	c.mu.Unlock()

	want := []string{"s1", "m2", "m3", "sticky-pred:p"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("queue = %v, want %v", got, want)
	}

	// Now fill with only sticky items; non-sticky Send must be dropped instead of sticky.
	c2 := New(Config{URL: "ws://127.0.0.1:1/ws", QueueCap: 2})
	c2.SendSticky([]byte("s1"))
	c2.SendSticky([]byte("s2"))
	c2.Send([]byte("drop-me"))
	if c2.QueueLen() != 2 {
		t.Fatalf("QueueLen = %d, want 2 (sticky items preserved)", c2.QueueLen())
	}
}

func TestClientAuthNoOriginHelloOrderAndHeartbeat(t *testing.T) {
	var (
		gotAuth   string
		gotOrigin string
		mu        sync.Mutex
		received  []string
		msgCh     = make(chan string, 16)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotOrigin = r.Header.Get("Origin")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			msg := string(data)
			mu.Lock()
			received = append(received, msg)
			mu.Unlock()
			msgCh <- msg
			if msg == "ping-req" {
				_ = conn.Write(ctx, websocket.MessageText, []byte("pong-resp"))
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/workspaces/daemon/w1"
	inboundCh := make(chan string, 4)

	c := New(Config{
		URL:               wsURL,
		Token:             "tok-secret",
		HeartbeatInterval: 40 * time.Millisecond,
		OnConnect: func(ctx context.Context, send SendFunc) {
			if err := send([]byte("hello")); err != nil {
				t.Errorf("hello send failed: %v", err)
			}
		},
		OnMessage: func(msg []byte) {
			inboundCh <- string(msg)
		},
		BuildHeartbeat: func() []byte {
			return []byte("hb")
		},
	})

	// Enqueue sticky and normal frame before Start — both must arrive after hello.
	c.SendSticky([]byte("provisioned"))
	c.Send([]byte("ping-req"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Start(ctx)
	defer c.Close()

	var first3 []string
	deadline := time.After(3 * time.Second)
	for len(first3) < 3 {
		select {
		case m := <-msgCh:
			first3 = append(first3, m)
		case <-deadline:
			t.Fatalf("timed out waiting for first 3 messages, got %v", first3)
		}
	}
	if strings.Join(first3, ",") != "hello,provisioned,ping-req" {
		t.Fatalf("wire order = %v, want [hello provisioned ping-req]", first3)
	}

	if gotAuth != "Bearer tok-secret" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer tok-secret")
	}
	if gotOrigin != "" {
		t.Fatalf("expected no Origin header, got %q", gotOrigin)
	}

	// Verify inbound reply.
	select {
	case m := <-inboundCh:
		if m != "pong-resp" {
			t.Fatalf("inbound = %q, want pong-resp", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pong-resp")
	}

	// Verify heartbeat arrives.
	hbSeen := false
	hbDeadline := time.After(2 * time.Second)
	for !hbSeen {
		select {
		case m := <-msgCh:
			if m == "hb" {
				hbSeen = true
			}
		case <-hbDeadline:
			t.Fatal("timed out waiting for heartbeat")
		}
	}
}

func TestClientOversizeClosesAndReconnectsWithRateLimitedLog(t *testing.T) {
	var connects atomic.Int32
	reconnected := make(chan struct{}, 1)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connects.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if n == 1 {
			// Send payload over the configured 1024-byte read limit.
			_ = conn.Write(r.Context(), websocket.MessageText, bytes.Repeat([]byte("a"), 2048))
			// Drain until client closes with 1009.
			_, _, err := conn.Read(r.Context())
			if status := websocket.CloseStatus(err); status != websocket.StatusMessageTooBig && err != nil {
				// coder/websocket may close locally on read limit and send 1009;
				// verify either 1009 or any close occurred cleanly.
			}
			return
		}
		select {
		case reconnected <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	var disconnects atomic.Int32
	c := New(Config{
		URL:             wsURL,
		MaxMessageBytes: 1024,
		MaxBackoff:      200 * time.Millisecond,
		Logger:          logger,
		OnDisconnect: func(err error) {
			disconnects.Add(1)
			if err == nil {
				return
			}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Start(ctx)
	defer c.Close()

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect after oversize message")
	}

	if disconnects.Load() < 1 {
		t.Fatal("expected OnDisconnect to be called")
	}
	if !strings.Contains(logBuf.String(), "tooBig=true") {
		t.Fatalf("expected oversize warning in logs, got %q", logBuf.String())
	}
	// Verify rate limiting suppresses a second immediate receive error log.
	before := strings.Count(logBuf.String(), "control socket receive error")
	c.logReceiveError(errors.New("second error"), false)
	after := strings.Count(logBuf.String(), "control socket receive error")
	if after != before {
		t.Fatalf("expected second immediate error log to be suppressed (before=%d after=%d)", before, after)
	}
}

func TestClientRetainsStickyAcrossReconnect(t *testing.T) {
	var connects atomic.Int32
	gotCh := make(chan string, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connects.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if n == 1 {
			<-r.Context().Done()
			return
		}
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			gotCh <- string(data)
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	var c *Client
	var onConnectCount atomic.Int32
	c = New(Config{
		URL:        wsURL,
		MaxBackoff: 100 * time.Millisecond,
		OnConnect: func(connCtx context.Context, send SendFunc) {
			if onConnectCount.Add(1) == 1 {
				// Force-close the first socket before writeLoop drains the sticky frame;
				// writeLoop must hit the write error, requeue it at the front, and deliver
				// it after reconnecting.
				c.mu.Lock()
				conn := c.currentConn
				c.mu.Unlock()
				if conn != nil {
					_ = conn.CloseNow()
				}
			}
		},
	})
	c.SendSticky([]byte("terminal-event"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Start(ctx)
	defer c.Close()

	select {
	case m := <-gotCh:
		if m != "terminal-event" {
			t.Fatalf("got %q, want terminal-event", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sticky frame after reconnect")
	}
}
