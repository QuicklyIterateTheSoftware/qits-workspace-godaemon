package projectmode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

func TestControlSocketConnectReplayAndOpenStreamTunnel(t *testing.T) {
	// Local loopback API server that OpenStream will reverse-tunnel into.
	apiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			_ = httpapi.WriteJSON(w, http.StatusOK, map[string]string{"ok": "yes"})
			return
		}
		httpapi.WriteError(w, http.StatusNotFound, "no")
	})
	apiSrv, err := httpapi.NewAPIServer(httpapi.APIConfig{
		BindAddress: "127.0.0.1",
		Port:        0,
		APIToken:    "secret-api-tok",
	}, apiHandler)
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	if err := apiSrv.Start(); err != nil {
		t.Fatalf("apiSrv.Start: %v", err)
	}
	defer func() { _ = apiSrv.Close(context.Background()) }()

	var mu sync.Mutex
	var received []Message
	gotHello := make(chan struct{}, 1)
	tunnelResp := make(chan string, 1)
	gotCredsAuth := make(chan string, 2)

	mux := http.NewServeMux()
	mux.HandleFunc("/projects/daemon/proj-1", func(w http.ResponseWriter, r *http.Request) {
		gotCredsAuth <- r.Header.Get("Authorization")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept control ws: %v", err)
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

		// Read frames continuously.
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				_, raw, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				msg, err := Decode(raw)
				if err != nil {
					t.Errorf("decode inbound daemon frame %q: %v", string(raw), err)
					return
				}
				mu.Lock()
				received = append(received, msg)
				mu.Unlock()
				if _, ok := msg.(Hello); ok {
					select {
					case gotHello <- struct{}{}:
					default:
					}
				}
			}
		}()

		select {
		case <-gotHello:
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for Hello")
			return
		}

		sendJSON := func(m Message) {
			data, err := Encode(m)
			if err != nil {
				t.Errorf("encode: %v", err)
				return
			}
			_ = conn.Write(r.Context(), websocket.MessageText, data)
		}

		sendJSON(Ack{})
		sendJSON(Describe{CorrelationID: "d-1"})
		sendJSON(SessionCredentials{Credentials: []Credential{
			{Key: FrontDeskKey, Token: "fd-tok", Subject: "desk-sub"},
		}})
		sendJSON(OpenStream{Nonce: "n-1", Path: "/tunnel/n-1"})

		<-readDone
	})

	// Reverse tunnel endpoint called back by OpenStream.
	mux.HandleFunc("/tunnel/n-1", func(w http.ResponseWriter, r *http.Request) {
		gotCredsAuth <- r.Header.Get("Authorization")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept tunnel ws: %v", err)
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

		req := "GET /ping HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer secret-api-tok\r\nConnection: close\r\n\r\n"
		if err := conn.Write(r.Context(), websocket.MessageBinary, []byte(req)); err != nil {
			t.Errorf("tunnel write req: %v", err)
			return
		}
		var buf strings.Builder
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				break
			}
			buf.Write(data)
			if strings.Contains(buf.String(), `{"ok":"yes"}`) {
				break
			}
		}
		tunnelResp <- buf.String()
	})

	server := httptest.NewServer(mux)
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/projects/daemon/proj-1"

	creds := NewSessionCredentialStore(func() string { return "own" }, func() string { return "own-sub" }, nil)
	var cs *ControlSocket
	hooks := NewHookWebhook(func(msg Message) {
		if cs != nil {
			cs.Send(msg)
		}
	})
	// Pre-populate hook activity so reconnect replay sends it on connect.
	hooks.Handle("UserPromptSubmit", map[string]any{"session_id": "s-replay"}, "cmd-replay")

	sk := NewSessionKeeper(nil, creds, nil, DefaultSessionTiming, NewWorkerScheduler(), nil, func(msg Message) {
		if cs != nil {
			cs.Send(msg)
		}
	}, nil)
	defer sk.Stop()
	sk.seedFixture(Sessions{Sessions: []Session{{Key: FrontDeskKey, State: DesiredStopped}}}, nil)

	cs = NewControlSocket(ControlSocketConfig{
		URL:          wsURL,
		Token:        "proj-bearer",
		ProjectID:    "proj-1",
		RepoName:     "qits-qits",
		BuildVersion: "2026.1220.1",
		APIPort:      apiSrv.Port(),
		Hooks:        hooks,
		Sessions:     sk,
		Credentials:  creds,
		Describe: func(projectID, repoName string) ProjectInfo {
			return ProjectInfo{ProjectID: projectID, RepoName: repoName, Head: "abc1234", Dirty: false}
		},
	})
	// Queue a sticky Provisioned frame before connecting.
	cs.SendSticky(Provisioned{ProjectID: "proj-1", Head: "abc1234"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs.Start(ctx)
	defer func() { _ = cs.Close() }()

	select {
	case resp := <-tunnelResp:
		if !strings.Contains(resp, "200 OK") || !strings.Contains(resp, `{"ok":"yes"}`) {
			t.Fatalf("unexpected tunneled HTTP response: %q", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for reverse tunnel response")
	}

	// Verify frames arrived in proper order: Hello first, then DaemonLog, sticky Provisioned, replay, ProjectInfo.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		hasInfo := false
		hasReplay := false
		hasSessionReport := false
		hasProvisioned := false
		for _, m := range received {
			switch v := m.(type) {
			case ProjectInfo:
				if v.Head == "abc1234" {
					hasInfo = true
				}
			case AgentActivity:
				if v.CommandID == "cmd-replay" && v.State == AgentStateBusy {
					hasReplay = true
				}
			case SessionReport:
				hasSessionReport = true
			case Provisioned:
				hasProvisioned = true
			}
		}
		mu.Unlock()
		if hasInfo && hasReplay && hasSessionReport && hasProvisioned && creds.PerSessionMode() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) < 2 {
		t.Fatalf("expected at least Hello + DaemonLog, got %d frames", len(received))
	}
	hello, ok := received[0].(Hello)
	if !ok || hello.CapabilityVersion != CapabilityVersion || hello.ProjectID != "proj-1" {
		t.Fatalf("first frame must be Hello v4, got %#v", received[0])
	}
	if _, ok := received[1].(DaemonLog); !ok {
		t.Fatalf("second frame must be DaemonLog, got %#v", received[1])
	}
	if !creds.PerSessionMode() {
		t.Fatalf("expected SessionCredentials frame to enable per-session mode")
	}
	if c, ok := creds.Find(FrontDeskKey); !ok || c.Token != "fd-tok" {
		t.Fatalf("expected front-desk credential fd-tok, got %+v (%v)", c, ok)
	}

	// Both control WS and tunnel dial-back must carry Bearer token.
	for i := 0; i < 2; i++ {
		if auth := <-gotCredsAuth; auth != "Bearer proj-bearer" {
			t.Fatalf("expected Bearer proj-bearer, got %q", auth)
		}
	}
}

func TestExecuteRunCommandScrubsSecretsAndHandlesMissingBinary(t *testing.T) {
	t.Setenv("QITS_TOKEN", "top-secret-token")
	t.Setenv("QITS_PROJECTS_DAEMON_API_TOKEN", "api-secret-token")

	var mu sync.Mutex
	var msgs []Message
	emit := func(m Message) {
		mu.Lock()
		msgs = append(msgs, m)
		mu.Unlock()
	}

	ExecuteRunCommand(RunCommand{
		CorrelationID: "c-1",
		Argv:          []string{"sh", "-c", "printf '%s|%s|%s' \"$QITS_TOKEN\" \"$QITS_PROJECTS_DAEMON_API_TOKEN\" \"$CUSTOM\""},
		Env:           map[string]string{"CUSTOM": "ok"},
	}, emit)

	var stdout strings.Builder
	exitCode := -1
	for _, m := range msgs {
		switch v := m.(type) {
		case CommandChunk:
			if v.Stream == StreamStdout {
				stdout.WriteString(v.Text)
			}
		case CommandExit:
			exitCode = v.ExitCode
		}
	}
	if exitCode != 0 {
		t.Fatalf("expected exit 0, got %d", exitCode)
	}
	if stdout.String() != "||ok" {
		t.Fatalf("expected secrets scrubbed and CUSTOM=ok, got %q", stdout.String())
	}

	// Missing binary still emits CommandChunk(STDERR) and terminal CommandExit(127).
	msgs = nil
	ExecuteRunCommand(RunCommand{CorrelationID: "c-2", Argv: []string{"/definitely/does/not/exist/" + strconv.Itoa(os.Getpid())}}, emit)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (chunk + exit), got %d: %#v", len(msgs), msgs)
	}
	exit, ok := msgs[1].(CommandExit)
	if !ok || exit.ExitCode != 127 || exit.CorrelationID != "c-2" {
		t.Fatalf("expected CommandExit(127), got %#v", msgs[1])
	}
}

func TestParseProjectStatus(t *testing.T) {
	clean := "# branch.oid 0123456789abcdef\n# branch.head main\n"
	info := ParseProjectStatus("p1", "qits-qits", clean)
	if info.Head != "0123456789abcdef" || info.Dirty {
		t.Fatalf("unexpected clean info: %+v", info)
	}
	dirty := "# branch.oid (initial)\n? untracked.txt\n"
	info2 := ParseProjectStatus("p1", "qits-qits", dirty)
	if info2.Head != "" || !info2.Dirty {
		t.Fatalf("unexpected dirty unborn info: %+v", info2)
	}
	_ = io.Discard
}
