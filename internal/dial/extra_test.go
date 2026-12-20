package dial

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParseControlOriginAndDelayExtra(t *testing.T) {
	if _, _, err := ParseControlOrigin("://bad"); err == nil {
		t.Fatal("expected parse error")
	}
	if _, _, err := ParseControlOrigin("http://example.com"); err == nil {
		t.Fatal("expected scheme error")
	}
	if _, _, err := ParseControlOrigin("ws:///nohost"); err == nil {
		t.Fatal("expected missing host error")
	}

	cBad := New(Config{URL: "http://invalid"})
	if s, a := cBad.ControlOrigin(); s != "" || a != "" {
		t.Fatalf("expected empty ControlOrigin for invalid URL, got %q %q", s, a)
	}
	cGood := New(Config{URL: "wss://example.com:8443/path"})
	if s, a := cGood.ControlOrigin(); s != "wss" || a != "example.com:8443" {
		t.Fatalf("unexpected ControlOrigin: %q %q", s, a)
	}

	if d := DialDelay(-5, false, 0, 0); d != 500*time.Millisecond {
		t.Fatalf("negative attempt delay = %v", d)
	}
	if d := DialDelay(20, false, 0, 10*time.Second); d != 10*time.Second {
		t.Fatalf("capped delay = %v", d)
	}
	if d := DialDelay(20, false, 2*time.Second, 10*time.Second); d != 2*time.Second {
		t.Fatalf("boot cap delay = %v", d)
	}
}

func TestClientStateQueueAndLifecycleExtra(t *testing.T) {
	c := New(Config{URL: "", QueueCap: 2})
	if c.Connected() {
		t.Fatal("should not be connected")
	}
	if c.EverConnected() {
		t.Fatal("should not have ever connected")
	}
	if c.QueueLen() != 0 {
		t.Fatal("expected empty queue")
	}
	if c.SendIfConnected([]byte("nope")) {
		t.Fatal("SendIfConnected should fail when disconnected")
	}

	// Fill with sticky frames; non-sticky send when all sticky should be dropped.
	c.SendSticky([]byte("s1"))
	c.SendSticky([]byte("s2"))
	c.Send([]byte("drop-me"))
	if c.QueueLen() != 2 {
		t.Fatalf("expected 2 sticky items, got %d", c.QueueLen())
	}

	// Empty URL Run idles until canceled.
	ctx, cancel := context.WithCancel(context.Background())
	c.Start(ctx)
	// Second Start is a no-op.
	c.Start(ctx)
	// Wait briefly for Run to set running=true, then second Run is a no-op.
	time.Sleep(30 * time.Millisecond)
	_ = c.Run(ctx)
	cancel()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Enqueue after Close is ignored.
	c.Send([]byte("after-close"))
	if c.QueueLen() != 2 {
		t.Fatalf("expected queue unchanged after close, got %d", c.QueueLen())
	}
}

func TestClientDialFailRetryAndDisconnects(t *testing.T) {
	// Reject first connection (initial dial failed), then accept and drop cleanly.
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "nope", http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		// Immediately close to trigger post-connect retry path.
		_ = conn.Close(websocket.StatusInternalError, "bye")
	}))
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):] + "/control"
	c := New(Config{
		URL:               wsURL,
		Token:             "tok",
		ConnectTimeout:    500 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
		BuildHeartbeat:    func() []byte { return []byte(`{"type":"hb"}`) },
		BootDialCap:       50 * time.Millisecond,
		MaxBackoff:        50 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.EverConnected() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !c.EverConnected() {
		t.Fatal("expected EverConnected after retry")
	}
	_ = c.Close()

	// Exercise OnConnect canceling context mid-handshake.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		<-r.Context().Done()
	}))
	defer srv2.Close()

	ctx2, cancel2 := context.WithCancel(context.Background())
	c2 := New(Config{
		URL:               "ws" + srv2.URL[len("http"):] + "/control",
		ConnectTimeout:    500 * time.Millisecond,
		HeartbeatInterval: 10 * time.Millisecond,
		BuildHeartbeat:    func() []byte { return []byte("hb") },
		OnConnect: func(ctx context.Context, send SendFunc) {
			cancel2()
		},
	})
	if err := c2.Run(ctx2); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Exercise heartbeat send and sticky requeue on write failure via direct writeLoop call.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.CloseNow()
	}))
	defer srv3.Close()

	conn3, _, err := websocket.Dial(context.Background(), "ws"+srv3.URL[len("http"):]+"/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn3.CloseNow()

	c3 := New(Config{
		URL:               "ws" + srv3.URL[len("http"):] + "/x",
		QueueCap:          4,
		HeartbeatInterval: 10 * time.Millisecond,
		BuildHeartbeat:    func() []byte { return []byte("hb") },
	})
	c3.SendSticky([]byte("keep-me"))
	wCtx, wCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer wCancel()
	var writeMu sync.Mutex
	c3.writeLoop(wCtx, wCancel, conn3, &writeMu)
	if c3.QueueLen() != 1 {
		t.Fatalf("expected sticky item requeued, got %d", c3.QueueLen())
	}

	// Exercise heartbeat tick write error and post-connect retry log path.
	conn4, _, err := websocket.Dial(context.Background(), "ws"+srv3.URL[len("http"):]+"/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn4.CloseNow()
	c4 := New(Config{
		URL:               "ws" + srv3.URL[len("http"):] + "/x",
		QueueCap:          4,
		HeartbeatInterval: 10 * time.Millisecond,
		BuildHeartbeat:    func() []byte { return []byte("hb") },
	})
	hbCtx, hbCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer hbCancel()
	c4.writeLoop(hbCtx, hbCancel, conn4, &writeMu)

	// Exercise everConnected=true dial failure warning path.
	c5 := New(Config{
		URL:            "ws://127.0.0.1:1/unreachable",
		ConnectTimeout: 100 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
	})
	c5.mu.Lock()
	c5.everConnected = true
	c5.mu.Unlock()
	ctx5, cancel5 := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel5()
	_ = c5.Run(ctx5)

	// Exercise logReceiveError with non-too-big error.
	c3.logReceiveError(context.Canceled, false)
	if !strings.Contains(wsURL, "ws://") {
		t.Fatal("sanity")
	}
}
