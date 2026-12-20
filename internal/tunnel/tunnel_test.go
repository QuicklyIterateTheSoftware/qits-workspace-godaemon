package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestValidatePath(t *testing.T) {
	valid := []string{
		"/stream/123",
		"/workspaces/stream/abc?nonce=xyz",
		"/",
	}
	for _, p := range valid {
		if err := ValidatePath(p); err != nil {
			t.Errorf("ValidatePath(%q) unexpected error: %v", p, err)
		}
	}

	invalid := []string{
		"",
		"stream/123",
		"//evil.example/x",
		"http://evil.example/x",
		"https://evil.example/x",
		"ws://evil.example/x",
		"/ok?next=https://evil.example/",
		"/bad\r\nheader",
	}
	for _, p := range invalid {
		if err := ValidatePath(p); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("ValidatePath(%q) err = %v, want ErrInvalidPath", p, err)
		}
	}
}

func TestMaxTunnelsAndCloseAll(t *testing.T) {
	localLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer localLn.Close()
	go func() {
		for {
			c, err := localLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()

	wsAccepted := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		wsAccepted <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()

	mgr := New(Config{
		ControlURL: "ws" + srv.URL[len("http"):] + "/control",
		MaxTunnels: 2,
	})

	ctx := context.Background()
	if err := mgr.Open(ctx, "n1", "/stream/1", localLn.Addr().String()); err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	if err := mgr.Open(ctx, "n2", "/stream/2", localLn.Addr().String()); err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	if err := mgr.Open(ctx, "n3", "/stream/3", localLn.Addr().String()); !errors.Is(err, ErrMaxTunnels) {
		t.Fatalf("Open 3 err = %v, want ErrMaxTunnels", err)
	}

	for range 2 {
		select {
		case <-wsAccepted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for tunnels to connect")
		}
	}
	if mgr.ActiveCount() != 2 {
		t.Fatalf("ActiveCount = %d, want 2", mgr.ActiveCount())
	}

	mgr.CloseAll()
	if mgr.ActiveCount() != 0 {
		t.Fatalf("ActiveCount after CloseAll = %d, want 0", mgr.ActiveCount())
	}
	if err := mgr.Open(ctx, "n4", "/stream/4", localLn.Addr().String()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Open after CloseAll err = %v, want ErrClosed", err)
	}
}

func TestReverseTunnelHTTPChunkingAndNestedWebSocket(t *testing.T) {
	largePayload := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB

	// Local loopback API server with a >64 KiB HTTP/1.1 endpoint and a WebSocket endpoint.
	localMux := http.NewServeMux()
	localMux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(largePayload)
	})
	localMux.HandleFunc("/ws-echo", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), typ, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	})
	localSrv := httptest.NewServer(localMux)
	defer localSrv.Close()
	localAddr := localSrv.Listener.Addr().String()

	// Simulated qits dial-back acceptor server.
	var (
		gotAuth   atomic.Value
		gotOrigin atomic.Value
		maxFrame  atomic.Int64
		connCh    = make(chan *websocket.Conn, 4)
		doneMu    sync.Mutex
		doneChans []chan struct{}
	)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		gotOrigin.Store(r.Header.Get("Origin"))
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(-1)
		done := make(chan struct{})
		doneMu.Lock()
		doneChans = append(doneChans, done)
		doneMu.Unlock()
		connCh <- conn
		<-done
		_ = conn.CloseNow()
	}))
	defer func() {
		doneMu.Lock()
		for _, ch := range doneChans {
			close(ch)
		}
		doneMu.Unlock()
		wsSrv.Close()
	}()

	mgr := New(Config{
		ControlURL: "ws" + wsSrv.URL[len("http"):] + "/workspaces/daemon/w1",
		TokenFunc:  func() string { return "tok-tunnel" },
	})
	defer mgr.CloseAll()

	// Helper: open a reverse tunnel and return a net.Conn backed by the accepted WS.
	openBridge := func(nonce, path string) (net.Conn, *websocket.Conn) {
		t.Helper()
		if err := mgr.Open(context.Background(), nonce, path, localAddr); err != nil {
			t.Fatalf("Open(%s): %v", nonce, err)
		}
		select {
		case ws := <-connCh:
			return websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for dial-back %s", nonce)
			return nil, nil
		}
	}

	// 1. HTTP/1.1 GET returning 256 KiB; inspect raw WS frames to prove each is <= 32 KiB.
	if err := mgr.Open(context.Background(), "http-big", "/workspaces/stream/big", localAddr); err != nil {
		t.Fatalf("Open(http-big): %v", err)
	}
	var rawWS *websocket.Conn
	select {
	case rawWS = <-connCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for http-big dial-back")
	}

	reqBytes := []byte("GET /big HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n")
	if err := rawWS.Write(context.Background(), websocket.MessageBinary, reqBytes); err != nil {
		t.Fatalf("write HTTP request over tunnel: %v", err)
	}

	var respBuf bytes.Buffer
	for {
		typ, data, err := rawWS.Read(context.Background())
		if err != nil {
			break
		}
		if typ != websocket.MessageBinary {
			t.Fatalf("unexpected frame type %v, want binary", typ)
		}
		if int64(len(data)) > DefaultMaxFrameBytes {
			t.Fatalf("frame size %d exceeded DefaultMaxFrameBytes %d", len(data), DefaultMaxFrameBytes)
		}
		for {
			cur := maxFrame.Load()
			if int64(len(data)) <= cur || maxFrame.CompareAndSwap(cur, int64(len(data))) {
				break
			}
		}
		respBuf.Write(data)
	}

	if gotAuth.Load() != "Bearer tok-tunnel" {
		t.Fatalf("Authorization = %v, want Bearer tok-tunnel", gotAuth.Load())
	}
	if gotOrigin.Load() != "" {
		t.Fatalf("expected no Origin header, got %v", gotOrigin.Load())
	}
	httpReq, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/big", nil)
	if err != nil {
		t.Fatal(err)
	}
	httpResp, err := http.ReadResponse(bufio.NewReader(&respBuf), httpReq)
	if err != nil {
		t.Fatalf("http.ReadResponse failed: %v", err)
	}
	body, err := io.ReadAll(httpResp.Body)
	_ = httpResp.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", httpResp.StatusCode)
	}
	if !bytes.Equal(body, largePayload) {
		t.Fatalf("reconstructed body len=%d, want %d (mismatch)", len(body), len(largePayload))
	}
	if maxFrame.Load() == 0 || maxFrame.Load() > DefaultMaxFrameBytes {
		t.Fatalf("unexpected maxFrame = %d", maxFrame.Load())
	}

	// 2. Nested WebSocket upgrade over the reverse tunnel.
	bridgeConn, _ := openBridge("nested-ws", "/workspaces/stream/ws")
	defer bridgeConn.Close()

	nestedClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return bridgeConn, nil
			},
		},
	}
	nestedWS, resp, err := websocket.Dial(context.Background(), "ws://tunnel.local/ws-echo", &websocket.DialOptions{
		HTTPClient: nestedClient,
	})
	if err != nil {
		t.Fatalf("nested websocket.Dial failed (resp=%v): %v", resp, err)
	}
	defer nestedWS.CloseNow()

	if err := nestedWS.Write(context.Background(), websocket.MessageText, []byte("hello-tunnel")); err != nil {
		t.Fatalf("nested write: %v", err)
	}
	typ, echoed, err := nestedWS.Read(context.Background())
	if err != nil {
		t.Fatalf("nested read: %v", err)
	}
	if typ != websocket.MessageText || string(echoed) != "echo:hello-tunnel" {
		t.Fatalf("nested echo = (%v, %q), want (MessageText, %q)", typ, string(echoed), "echo:hello-tunnel")
	}
	_ = nestedWS.Close(websocket.StatusNormalClosure, "done")
}
