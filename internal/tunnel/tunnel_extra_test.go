package tunnel

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestOpenValidationAndOriginErrors(t *testing.T) {
	mgrBadOrigin := New(Config{ControlURL: "://bad-url"})
	defer mgrBadOrigin.CloseAll()

	if err := mgrBadOrigin.Open(context.Background(), "n1", "relative-path", "127.0.0.1:1"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath, got %v", err)
	}
	if err := mgrBadOrigin.Open(context.Background(), "n2", "/stream/1", "127.0.0.1:1"); err == nil {
		t.Fatal("expected origin parse error, got nil")
	}

	mgrOK := New(Config{ControlURL: "ws://127.0.0.1:1/control"})
	defer mgrOK.CloseAll()
	if err := mgrOK.Open(context.Background(), "n3", "/stream/1", "   "); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty localAddr error, got %v", err)
	}
}

func TestActiveTunnelSetAfterForceClose(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	at := &activeTunnel{id: 1, cancel: cancel}
	at.forceClose()

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	if at.setLocal(c1) {
		t.Fatal("expected setLocal to return false after forceClose")
	}
	if at.setWS(nil) {
		t.Fatal("expected setWS to return false after forceClose")
	}
}

func TestRunTunnelLocalAndWSDialErrors(t *testing.T) {
	// Closed port -> local dial failure.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	mgr := New(Config{
		ControlURL:     "ws://127.0.0.1:1/control",
		Token:          "static-tok",
		ConnectTimeout: 200 * time.Millisecond,
	})
	defer mgr.CloseAll()

	if err := mgr.Open(context.Background(), "n-local-fail", "/stream/local", closedAddr); err != nil {
		t.Fatalf("Open: %v", err)
	}
	waitForActiveZero(t, mgr)

	// Reachable local listener, unreachable WS endpoint -> WS dial failure.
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
			_ = c.Close()
		}
	}()

	wsErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer wsErrSrv.Close()

	mgr2 := New(Config{
		ControlURL:     "ws" + wsErrSrv.URL[len("http"):] + "/control",
		Token:          "static-tok",
		ConnectTimeout: 500 * time.Millisecond,
	})
	defer mgr2.CloseAll()

	if err := mgr2.Open(context.Background(), "n-ws-fail", "/stream/ws", localLn.Addr().String()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	waitForActiveZero(t, mgr2)
}

func TestRunTunnelCloseDuringHandshakeAndPipeErrors(t *testing.T) {
	// Test setWS returning false by closing tunnel while WS handshake is blocked.
	handshakeStarted := make(chan struct{})
	releaseHandshake := make(chan struct{})
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(handshakeStarted)
		<-releaseHandshake
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.CloseNow()
	}))
	defer wsSrv.Close()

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
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 16)
				_, _ = conn.Read(buf)
			}(c)
		}
	}()

	mgr := New(Config{
		ControlURL:     "ws" + wsSrv.URL[len("http"):] + "/control",
		ConnectTimeout: 2 * time.Second,
	})
	if err := mgr.Open(context.Background(), "n-race-close", "/stream/race", localLn.Addr().String()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	select {
	case <-handshakeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handshake")
	}
	close(releaseHandshake)
	mgr.CloseAll()
	if mgr.ActiveCount() != 0 {
		t.Fatalf("expected 0 active after CloseAll, got %d", mgr.ActiveCount())
	}

	// Test pipe error paths: local write error (closed local conn) when WS sends data,
	// and WS write error (closed WS conn) when local sends data.
	localAccepted := make(chan net.Conn, 1)
	pipeLocalLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pipeLocalLn.Close()
	go func() {
		c, err := pipeLocalLn.Accept()
		if err != nil {
			return
		}
		localAccepted <- c
	}()

	srvConnCh := make(chan *websocket.Conn, 1)
	pipeWSSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		srvConnCh <- conn
	}))
	defer pipeWSSrv.Close()

	mgr3 := New(Config{
		ControlURL: "ws" + pipeWSSrv.URL[len("http"):] + "/control",
	})
	defer mgr3.CloseAll()

	if err := mgr3.Open(context.Background(), "n-pipe", "/stream/pipe", pipeLocalLn.Addr().String()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	localConn := <-localAccepted
	wsSrvConn := <-srvConnCh
	// Close WS immediately and push data from local to trigger ws.Write error.
	_ = wsSrvConn.CloseNow()
	_, _ = localConn.Write([]byte("trigger-ws-write-err"))
	_ = localConn.Close()
	waitForActiveZero(t, mgr3)

	// Now trigger io.CopyBuffer error in WS -> local direction.
	srvConnCh2 := make(chan *websocket.Conn, 1)
	pipeWSSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		srvConnCh2 <- conn
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer pipeWSSrv2.Close()

	localClient, localServer := net.Pipe()
	wsClient, _, err := websocket.Dial(context.Background(), "ws"+pipeWSSrv2.URL[len("http"):]+"/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	wsPeer := <-srvConnCh2
	mgr4 := New(Config{ControlURL: "ws://127.0.0.1:1/control"})
	defer mgr4.CloseAll()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr4.pipe(context.Background(), localClient, wsClient)
	}()
	_ = localServer.Close()
	_ = wsPeer.Write(context.Background(), websocket.MessageBinary, []byte("hello-to-closed-local"))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pipe did not exit after local close")
	}
}

func waitForActiveZero(t *testing.T, mgr *Manager) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.ActiveCount() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ActiveCount stayed %d", mgr.ActiveCount())
}
