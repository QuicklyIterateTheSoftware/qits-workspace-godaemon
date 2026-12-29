package workspacemode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestControlSocketHandshakeHandlersAndTunnel(t *testing.T) {
	// Local backend HTTP server that the reverse tunnel will dial.
	localAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello-from-local-api:" + r.URL.Path))
	}))
	defer localAPI.Close()
	localAddr := strings.TrimPrefix(localAPI.URL, "http://")

	var mu sync.Mutex
	var received []Message
	tunnelRespCh := make(chan string, 1)
	pullCh := make(chan string, 1)
	resyncCh := make(chan TranscriptResync, 1)
	limitCh := make(chan AgentUsageLimit, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream/abc" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			_ = conn.Write(ctx, websocket.MessageBinary, []byte("GET /ping HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"))
			var out strings.Builder
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					break
				}
				out.Write(data)
			}
			tunnelRespCh <- out.String()
			return
		}
		if r.URL.Path != "/ws/daemon" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		ctx := r.Context()

		// Read Hello + DaemonLog, then send describe, describeConfig, pullBranch, transcriptResync, openStream.
		for range 2 {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			msg, err := Decode(data)
			if err == nil {
				mu.Lock()
				received = append(received, msg)
				mu.Unlock()
			}
		}

		frames := []Message{
			Describe{CorrelationID: S("d1")},
			DescribeConfig{CorrelationID: S("c1")},
			PullBranch{CorrelationID: S("p1"), Branch: S("main")},
			TranscriptResync{SessionID: S("sess-1"), File: S(TranscriptMain), Size: 42},
			AgentUsageLimit{CommandID: S("cmd-1"), UsageLimit: UsageLimit{Since: 7}},
			OpenStream{Nonce: S("n1"), Path: S("/stream/abc"), Target: TargetAPI},
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ofALaterService"}`)) // it is dropped
		for _, f := range frames {
			raw, _ := Encode(f)
			_ = conn.Write(ctx, websocket.MessageText, raw)
		}

		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			msg, err := Decode(data)
			if err == nil {
				mu.Lock()
				received = append(received, msg)
				mu.Unlock()
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/daemon"
	cs := NewControlSocket(Config{
		URL:                 wsURL,
		Token:               "tok-test",
		WorkspaceID:         "ws-1",
		RepoID:              "repo-1",
		HeartbeatIntervalMS: 0,
	}, ControlSocketHandlers{
		WorkspaceID:  "ws-1",
		RepoID:       "repo-1",
		BuildVersion: "test-ver",
		LocalAPIAddr: func() string { return localAddr },
		ConfigState:  func() ConfigState { return ConfigState{ConfigJSON: `{"ok":true}`} },
		Describe: func() WorkspaceInfo {
			return WorkspaceInfo{WorkspaceID: S("ws-1"), RepoID: S("repo-1"), Head: S("abc123"), Dirty: false}
		},
		OnPullBranch: func(branch string) { pullCh <- branch },
		OnResync:     func(r TranscriptResync) { resyncCh <- r },
		OnUsageLimit: func(l AgentUsageLimit) { limitCh <- l },
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs.Start(ctx)
	defer cs.Close()

	select {
	case b := <-pullCh:
		if b != "main" {
			t.Fatalf("expected pullBranch main, got %s", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pullBranch")
	}

	select {
	case r := <-resyncCh:
		if V(r.SessionID) != "sess-1" || r.Size != 42 {
			t.Fatalf("unexpected resync: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for transcriptResync")
	}

	select {
	case l := <-limitCh:
		if V(l.CommandID) != "cmd-1" || l.UsageLimit.Since != 7 {
			t.Fatalf("unexpected limit: %+v", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agentUsageLimit")
	}

	select {
	case resp := <-tunnelRespCh:
		if up, since := cs.Link(); !up || time.Since(since) > time.Minute {
			t.Errorf("the link is up: %v since %v", up, since)
		}
		if !strings.Contains(resp, "hello-from-local-api:/ping") {
			t.Fatalf("unexpected tunnel response: %q", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for openStream tunnel response")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		var gotHello, gotLog, gotInfo, gotCfg bool
		for _, m := range received {
			switch v := m.(type) {
			case Hello:
				if v.CapabilityVersion == CapabilityVersion && V(v.WorkspaceID) == "ws-1" {
					gotHello = true
				}
			case DaemonLog:
				gotLog = true
			case WorkspaceInfo:
				if V(v.Head) == "abc123" {
					gotInfo = true
				}
			case ConfigView:
				if V(v.CorrelationID) == "c1" && V(v.ConfigJSON) == `{"ok":true}` {
					gotCfg = true
				}
			}
		}
		mu.Unlock()
		if gotHello && gotLog && gotInfo && gotCfg {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Verify sticky frame classification.
	ec := 137
	stickyCases := []Message{
		Provisioned{WorkspaceID: S("ws-1"), Head: S("abc")},
		ProvisionFailed{WorkspaceID: S("ws-1"), Message: S("boom")},
		AgentBranchPushed{AgentID: S("a1"), Repository: S("r"), Branch: S("b"), SHA: S("s")},
		AgentPushRefused{AgentID: S("a1"), Repository: S("r"), Branch: S("b"), SHA: S("s"), Kind: S(PushRefused), Reason: S("no")},
		AgentHarnessExit{AgentID: S("a1"), CommandID: S("c1")},
		AgentActivity{CommandID: S("c1"), State: S(StateEnded), ExitCode: &ec},
	}
	for _, m := range stickyCases {
		raw, err := Encode(m)
		if err != nil {
			t.Fatalf("encode %T: %v", m, err)
		}
		if !isStickyFrame(raw) {
			t.Fatalf("expected %T to be sticky", m)
		}
	}
	nonSticky, _ := Encode(AgentActivity{CommandID: S("c1"), State: S(StateIdle)})
	if isStickyFrame(nonSticky) {
		t.Fatal("expected normal AgentActivity not to be sticky")
	}
	_ = io.Discard
}

// resultServer is a control endpoint that hands each connection to the test. It
// accepts one only when the test asks, which keeps the gap after a drop open for
// as long as the test needs it.
type resultServer struct {
	accept chan struct{}
	conns  chan *websocket.Conn
}

// startResultSocket starts a ControlSocket against a resultServer.
func startResultSocket(t *testing.T) (*ControlSocket, *resultServer) {
	t.Helper()
	rs := &resultServer{accept: make(chan struct{}), conns: make(chan *websocket.Conn)}
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-rs.accept:
		case <-done:
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		select {
		case rs.conns <- conn:
		case <-done:
			return
		}
		<-done
	}))
	cs := NewControlSocket(Config{
		URL:                   "ws" + strings.TrimPrefix(srv.URL, "http"),
		WorkspaceID:           "ws-1",
		ReconnectMaxBackoffMS: 10,
	}, ControlSocketHandlers{WorkspaceID: "ws-1"}, nil)
	cs.Start(context.Background())
	t.Cleanup(func() {
		close(done)
		cs.Close()
		srv.Close()
	})
	return cs, rs
}

func (rs *resultServer) next(t *testing.T) *websocket.Conn {
	t.Helper()
	timeout := time.After(5 * time.Second)
	select {
	case rs.accept <- struct{}{}:
	case <-timeout:
		t.Fatal("timed out waiting for a dial")
	}
	select {
	case conn := <-rs.conns:
		return conn
	case <-timeout:
		t.Fatal("timed out waiting for a connection")
	}
	return nil
}

// expectFrames reads the next frames of conn and requires these types in order.
func expectFrames(t *testing.T, conn *websocket.Conn, want ...Message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, w := range want {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", w.Type(), err)
		}
		got, err := Decode(data)
		if err != nil {
			t.Fatalf("decode %q: %v", data, err)
		}
		if got.Type() != w.Type() {
			t.Fatalf("got frame %s, want %s", got.Type(), w.Type())
		}
	}
}

var checkoutResults = []struct {
	name   string
	result Message
}{
	{"provisioned", Provisioned{WorkspaceID: S("ws-1"), Head: S("abc")}},
	{"provisionFailed", ProvisionFailed{WorkspaceID: S("ws-1"), Message: S("boom")}},
}

func TestControlSocketRepeatsResultAfterDropBehindRead(t *testing.T) {
	for _, tc := range checkoutResults {
		t.Run(tc.name, func(t *testing.T) {
			cs, rs := startResultSocket(t)
			first := rs.next(t)
			expectFrames(t, first, Hello{}, DaemonLog{})
			cs.Send(tc.result)
			expectFrames(t, first, tc.result)
			_ = first.CloseNow()

			expectFrames(t, rs.next(t), Hello{}, tc.result, DaemonLog{})
		})
	}
}

func TestControlSocketSendsResultGivenDuringGap(t *testing.T) {
	for _, tc := range checkoutResults {
		t.Run(tc.name, func(t *testing.T) {
			cs, rs := startResultSocket(t)
			first := rs.next(t)
			expectFrames(t, first, Hello{}, DaemonLog{})
			_ = first.CloseNow()
			deadline := time.Now().Add(5 * time.Second)
			for cs.Connected() {
				if time.Now().After(deadline) {
					t.Fatal("socket did not notice the drop")
				}
				time.Sleep(time.Millisecond)
			}
			cs.Send(tc.result)

			expectFrames(t, rs.next(t), Hello{}, tc.result, DaemonLog{})
		})
	}
}

func TestControlSocketSendsNoResultBeforeThereIsOne(t *testing.T) {
	cs, rs := startResultSocket(t)
	// Another sticky frame marks the end of what a connection carries, and is
	// itself not one to repeat.
	marker := AgentHarnessExit{AgentID: S("a1"), CommandID: S("c1")}
	first := rs.next(t)
	expectFrames(t, first, Hello{}, DaemonLog{})
	cs.Send(marker)
	expectFrames(t, first, marker)
	_ = first.CloseNow()

	second := rs.next(t)
	expectFrames(t, second, Hello{}, DaemonLog{})
	cs.Send(marker)
	expectFrames(t, second, marker)
}
