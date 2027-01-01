package workspacemode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/arecordshim"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

func dialTestAudioWS(t *testing.T, url string, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: hdr})
	if conn != nil {
		conn.SetReadLimit(audioWSReadLimit)
	}
	return conn, resp, err
}

func TestAudioBridgeConcurrentMicAndSpeakerMultiplexing(t *testing.T) {
	bridge := NewAudioBridge(nil)
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-voice-1")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-voice-1")
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	wsConn, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.CloseNow()

	// Synthetic workstation client handler:
	// - stream 1 simulates mic-serve streaming >32 KiB PCM to agy
	// - stream 2 simulates speaker handshake ("SPEAKER_HELLO\n" -> "OK\n") + framed PCM upload
	micPayload := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 12*1024)    // 48 KiB (> 32 KiB frame limit)
	speakerFrames := bytes.Repeat([]byte{0xAA, 0xBB, 0xCC, 0xDD}, 10*1024) // 40 KiB

	var (
		speakerMu       sync.Mutex
		speakerReceived bytes.Buffer
		speakerDone     = make(chan struct{})
		wsWriteMu       sync.Mutex
	)
	writeFrame := func(kind byte, id uint32, payload []byte) {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = wsConn.Write(ctx, websocket.MessageBinary, encodeAudioFrame(kind, id, payload))
	}

	// Track which stream is speaker once we see "SPEAKER_HELLO\n".
	var (
		streamsMu sync.Mutex
		streamBuf = map[uint32]*bytes.Buffer{}
		micStream uint32
	)

	go func() {
		for {
			typ, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			kind, id, payload, ok := decodeAudioFrame(raw)
			if !ok {
				continue
			}
			switch kind {
			case AudioFrameOpen:
				streamsMu.Lock()
				if micStream == 0 {
					// First opened stream is the mic capture stream; immediately stream 48 KiB in 16 KiB chunks.
					micStream = id
					streamsMu.Unlock()
					go func(sid uint32) {
						for off := 0; off < len(micPayload); off += 16 * 1024 {
							end := min(off+16*1024, len(micPayload))
							writeFrame(AudioFrameData, sid, micPayload[off:end])
						}
						writeFrame(AudioFrameClose, sid, nil)
					}(id)
				} else {
					streamBuf[id] = &bytes.Buffer{}
					streamsMu.Unlock()
				}
			case AudioFrameData:
				streamsMu.Lock()
				buf := streamBuf[id]
				streamsMu.Unlock()
				if buf != nil {
					speakerMu.Lock()
					prevLen := buf.Len()
					buf.Write(payload)
					if prevLen < len("SPEAKER_HELLO\n") && buf.Len() >= len("SPEAKER_HELLO\n") {
						if bytes.HasPrefix(buf.Bytes(), []byte("SPEAKER_HELLO\n")) {
							go writeFrame(AudioFrameData, id, []byte("OK\n"))
						}
					}
					speakerMu.Unlock()
				}
			case AudioFrameClose:
				streamsMu.Lock()
				buf := streamBuf[id]
				streamsMu.Unlock()
				if buf != nil {
					speakerMu.Lock()
					speakerReceived.Write(buf.Bytes())
					speakerMu.Unlock()
					writeFrame(AudioFrameClose, id, nil)
					close(speakerDone)
				}
			}
		}
	}()

	// Dial stream 1 (mic) and stream 2 (speaker) concurrently.
	micConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial mic: %v", err)
	}
	defer micConn.Close()

	// Wait briefly so mic OPEN arrives before speaker OPEN (deterministic assignment above).
	firstByte := make([]byte, 1)
	_ = micConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(micConn, firstByte); err != nil {
		t.Fatalf("read first mic byte: %v", err)
	}

	spkConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial speaker: %v", err)
	}
	defer spkConn.Close()

	var wg sync.WaitGroup
	var gotMic []byte
	var micErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		rest, err := io.ReadAll(micConn)
		if err != nil {
			micErr = err
			return
		}
		gotMic = append(firstByte, rest...)
	}()

	// On speaker stream: send hello, read "OK\n", send 40 KiB PCM, half-close write.
	_ = spkConn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := spkConn.Write([]byte("SPEAKER_HELLO\n")); err != nil {
		t.Fatalf("write speaker hello: %v", err)
	}
	reply := make([]byte, 3)
	if _, err := io.ReadFull(spkConn, reply); err != nil {
		t.Fatalf("read speaker OK: %v", err)
	}
	if string(reply) != "OK\n" {
		t.Fatalf("expected speaker OK\\n, got %q", string(reply))
	}
	if _, err := spkConn.Write(speakerFrames); err != nil {
		t.Fatalf("write speaker frames: %v", err)
	}
	closeTCPWrite(spkConn)

	select {
	case <-speakerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for speaker stream to complete")
	}
	wg.Wait()
	if micErr != nil {
		t.Fatalf("mic read failed: %v", micErr)
	}
	if !bytes.Equal(gotMic, micPayload) {
		t.Fatalf("mic payload mismatch: got %d bytes, want %d bytes", len(gotMic), len(micPayload))
	}
	wantSpeaker := append([]byte("SPEAKER_HELLO\n"), speakerFrames...)
	if !bytes.Equal(speakerReceived.Bytes(), wantSpeaker) {
		t.Fatalf("speaker payload mismatch: got %d bytes, want %d bytes", speakerReceived.Len(), len(wantSpeaker))
	}
}

func TestAudioBridgeDetachedFailsFastAndSupersedesCleanly(t *testing.T) {
	bridge := NewAudioBridge(nil)
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-2")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}

	// Detached: TCP dial must close immediately without hanging.
	detachedConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial detached: %v", err)
	}
	_ = detachedConn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 16)
	if n, err := detachedConn.Read(buf); err == nil || n != 0 {
		t.Fatalf("expected immediate EOF when detached, got n=%d err=%v", n, err)
	}
	_ = detachedConn.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-2")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Attach socket 1 and open an in-flight TCP connection on it.
	ws1, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()

	tcp1, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial tcp1: %v", err)
	}
	defer tcp1.Close()

	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, openFrame, err := ws1.Read(readCtx)
	cancel()
	if err != nil {
		t.Fatalf("ws1 expected OPEN: %v", err)
	}
	kind, _, _, ok := decodeAudioFrame(openFrame)
	if !ok || kind != AudioFrameOpen {
		t.Fatalf("ws1 expected OPEN frame, got kind=%d ok=%v", kind, ok)
	}

	// Attach socket 2: must supersede ws1 and close tcp1 immediately.
	ws2, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()

	readCtx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	_, _, err1 := ws1.Read(readCtx2)
	cancel2()
	if err1 == nil {
		t.Fatal("expected ws1 to be closed on supersede")
	}

	_ = tcp1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := tcp1.Read(buf); err == nil {
		t.Fatal("expected in-flight tcp1 to close when ws1 was superseded")
	}

	// New TCP dial must route to ws2.
	tcp2, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial tcp2: %v", err)
	}
	defer tcp2.Close()

	readCtx3, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
	_, openFrame2, err := ws2.Read(readCtx3)
	cancel3()
	if err != nil {
		t.Fatalf("ws2 expected OPEN: %v", err)
	}
	kind2, sid2, _, ok2 := decodeAudioFrame(openFrame2)
	if !ok2 || kind2 != AudioFrameOpen {
		t.Fatalf("ws2 expected OPEN frame, got kind=%d ok=%v", kind2, ok2)
	}

	// Disconnecting ws2 must close tcp2 immediately.
	_ = ws2.Close(websocket.StatusNormalClosure, "bye")
	_ = tcp2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := tcp2.Read(buf); err == nil {
		t.Fatalf("expected tcp2 to close when ws2 disconnected (sid=%d)", sid2)
	}
}

func TestAudioBridgeMaxStreamsAndReset(t *testing.T) {
	bridge := NewAudioBridge(nil)
	bridge.maxStreams = 2
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-limit")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-limit")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	wsConn, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer wsConn.CloseNow()

	c1, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()
	c2, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()

	// Drain both OPEN frames so we know both streams are registered.
	var ids [2]uint32
	for i := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, raw, err := wsConn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read open %d: %v", i, err)
		}
		kind, sid, _, ok := decodeAudioFrame(raw)
		if !ok || kind != AudioFrameOpen {
			t.Fatalf("expected OPEN %d, got kind=%d ok=%v", i, kind, ok)
		}
		ids[i] = sid
	}

	// 3rd concurrent TCP dial exceeds maxStreams=2 and must close immediately.
	c3, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial c3: %v", err)
	}
	defer c3.Close()
	_ = c3.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c3.Read(make([]byte, 8)); err == nil {
		t.Fatal("expected 3rd stream over maxStreams to close immediately")
	}

	// Sending RESET for stream 1 closes c1 immediately.
	wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = wsConn.Write(wctx, websocket.MessageBinary, encodeAudioFrame(AudioFrameReset, ids[0], []byte("mic unavailable")))
	wcancel()
	if err != nil {
		t.Fatalf("write RESET: %v", err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c1.Read(make([]byte, 8)); err == nil {
		t.Fatal("expected c1 to close on RESET")
	}
}

func TestWorkspaceAPIAudioAuthRoutingAndAgyLifecycle(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsRoot := filepath.Join(tmp, "agents")
	claudeMount := filepath.Join(tmp, "claude")
	_ = os.MkdirAll(claudeMount, 0o755)

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	_ = os.WriteFile(filepath.Join(seed, "README.md"), []byte("hi\n"), 0o644)
	mustGit(t, seed, "add", "README.md")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, tmp, "clone", origin, base)
	mustGit(t, base, "remote", "set-head", "origin", "main")

	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(tmp, time.Second)
	logs := commands.NewCommandLogService(store, nil)
	life := commands.NewCommandLifecycleService(store, nil)
	wsCtx := NewDaemonWorkspaceContext("ws-1", func() string { return "main" }, func() string { return "0123456789abcdef" })
	cmdSvc := commands.NewCommandService(store, reg, life, logs, wsCtx, noActions{})
	shared := codingagents.NewCommandsAgentCommands(cmdSvc, reg, store)

	// Record the environment passed to LaunchAgent so we can assert ANTIGRAVITY_MIC.
	var (
		envMu        sync.Mutex
		launchedEnvs = map[string]map[string]string{}
	)
	capturing := &captureAgentCommands{
		delegate: shared,
		onLaunch: func(commandID string, env map[string]string) {
			envMu.Lock()
			cp := make(map[string]string, len(env))
			for k, v := range env {
				cp[k] = v
			}
			launchedEnvs[commandID] = cp
			envMu.Unlock()
		},
	}

	procs := fakeProcessRunner{
		exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			if len(argv) >= 2 && argv[0] == "agy" && argv[1] == "auth" {
				return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
			}
			return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
		},
	}
	auth := codingagents.NewAgentAuthStatus(procs, claudeMount, tmp)
	sessStore := codingagents.NewAgentSessionStore(100)
	transcripts := codingagents.NewAgentTranscriptService(store, logs, sessStore, claudeMount, nil)
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, time.Second)
	defaults := &DaemonAgentDefaults{daemonDefault: apigen.AgentTypeClaude}
	mcp := agentMCPServersAdapter{inner: NewWorkspaceMCPServers("", "")}
	plugins := codingagents.NewAgentPluginService(procs, claudeMount, tmp, defaults)

	// Seed agy auth marker so AgentAuthStatus reports signed-in without invoking external binary.
	agyDir := filepath.Join(claudeMount, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(agyDir, 0o700)
	_ = os.WriteFile(filepath.Join(agyDir, "antigravity-oauth-token"), []byte(`{"auth_method":"consumer","token":{"access_token":"a","refresh_token":"r"}}`), 0o600)

	agents := NewAgentRuntime(AgentRuntimeConfig{
		Worktrees:   wt,
		Store:       store,
		Registry:    reg,
		Commands:    capturing,
		ClaudeMount: claudeMount,
		Factory: func(seat AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(seat.Commands, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, "")
		},
	})
	defer agents.Close()

	api := NewWorkspaceAPI(nil)
	apiServer, err := httpapi.NewAPIServer(httpapi.APIConfig{
		APIToken: "secret-tok",
		BasePath: "/workspaces/container/7",
	}, api)
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	srv := httptest.NewServer(apiServer.Handler())
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/workspaces/container/7"

	// 1. Missing bearer token -> 401.
	_, resp, err := dialTestAudioWS(t, wsBase+"/audio/agent-worktrees/agy-1", "")
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got resp=%v err=%v", resp, err)
	}

	// 2. Unwired agents -> 503.
	_, resp, err = dialTestAudioWS(t, wsBase+"/audio/agent-worktrees/agy-1", "secret-tok")
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 unwired, got resp=%v err=%v", resp, err)
	}

	api.WireWorktrees(wt, nil)
	api.WireCommands(cmdSvc, reg, wsCtx)
	api.WireAgents(
		agents,
		codingagents.NewAgentLaunchService(capturing, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, ""),
		codingagents.NewAgentSessionQueryService(store, sessStore),
		plugins,
		codingagents.NewPromptRefinementService(procs, wsCtx, defaults, claudeMount, tmp),
		defaults,
		"test",
		nil,
	)

	// 3. Unknown or invalid agentId -> 404.
	for _, bad := range []string{"unknown-agent", "../escape", "a/b"} {
		_, resp, err = dialTestAudioWS(t, wsBase+"/audio/agent-worktrees/"+bad, "secret-tok")
		if err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("agent %q: expected 404, got resp=%v err=%v", bad, resp, err)
		}
	}

	// 4. Start an interactive Antigravity agent -> allocates loopback ANTIGRAVITY_MIC listener.
	started, err := agents.Start(AgentStartRequest{
		AgentID:          "agy-1",
		WrapperBranch:    "external/agy-1",
		Harness:          apigen.AgentTypeAgy,
		Mode:             apigen.AgentLaunchModeInteractive,
		Adhoc:            true,
		AgyTermsAccepted: true,
	})
	if err != nil {
		t.Fatalf("Start agy-1: %v", err)
	}
	micAddr, ok := agents.AudioAddress("agy-1")
	if !ok || !strings.HasPrefix(micAddr, "127.0.0.1:") {
		t.Fatalf("expected loopback ANTIGRAVITY_MIC addr for agy-1, got %q ok=%v", micAddr, ok)
	}
	envMu.Lock()
	env := launchedEnvs[started.CommandID]
	envMu.Unlock()
	if env[AntigravityMicEnvVar] != micAddr {
		t.Fatalf("expected ANTIGRAVITY_MIC=%q in launch env, got %q", micAddr, env[AntigravityMicEnvVar])
	}

	// 5. Connect authenticated audio WS via BasePath and verify OPEN arrives on TCP dial.
	wsConn, _, err := dialTestAudioWS(t, wsBase+"/audio/agent-worktrees/agy-1", "secret-tok")
	if err != nil {
		t.Fatalf("dial agy-1 audio ws: %v", err)
	}
	defer wsConn.CloseNow()

	tcpConn, err := net.DialTimeout("tcp", micAddr, time.Second)
	if err != nil {
		t.Fatalf("dial micAddr: %v", err)
	}
	defer tcpConn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, raw, err := wsConn.Read(ctx)
	cancel()
	if err != nil {
		t.Fatalf("read OPEN: %v", err)
	}
	if kind, _, _, ok := decodeAudioFrame(raw); !ok || kind != AudioFrameOpen {
		t.Fatalf("expected OPEN frame, got kind=%d ok=%v", kind, ok)
	}

	// 6. Remove agent -> listener closes, WS closes, AudioAddress disappears.
	if refused, err := agents.Remove("agy-1", true, nil); err != nil || refused != nil {
		t.Fatalf("Remove agy-1: refused=%v err=%v", refused, err)
	}
	if _, ok := agents.AudioAddress("agy-1"); ok {
		t.Fatal("expected AudioAddress to be cleared after agent removal")
	}
	if _, err := net.DialTimeout("tcp", micAddr, 500*time.Millisecond); err == nil {
		t.Fatal("expected loopback listener to be closed after agent removal")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	_, _, err = wsConn.Read(ctx2)
	cancel2()
	if err == nil {
		t.Fatal("expected audio WS to close on agent removal")
	}
}

func TestWorkspaceAPIClaudeAudioBridgeAndArecordEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsRoot := filepath.Join(tmp, "agents")
	claudeMount := filepath.Join(tmp, "claude")
	_ = os.MkdirAll(claudeMount, 0o755)

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	_ = os.WriteFile(filepath.Join(seed, "README.md"), []byte("hi\n"), 0o644)
	mustGit(t, seed, "add", "README.md")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, tmp, "clone", origin, base)
	mustGit(t, base, "remote", "set-head", "origin", "main")

	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(tmp, time.Second)
	logs := commands.NewCommandLogService(store, nil)
	life := commands.NewCommandLifecycleService(store, nil)
	wsCtx := NewDaemonWorkspaceContext("ws-claude-1", func() string { return "main" }, func() string { return "0123456789abcdef" })
	cmdSvc := commands.NewCommandService(store, reg, life, logs, wsCtx, noActions{})
	shared := codingagents.NewCommandsAgentCommands(cmdSvc, reg, store)

	var (
		envMu        sync.Mutex
		launchedEnvs = map[string]map[string]string{}
	)
	capturing := &captureAgentCommands{
		delegate: shared,
		onLaunch: func(commandID string, env map[string]string) {
			envMu.Lock()
			cp := make(map[string]string, len(env))
			for k, v := range env {
				cp[k] = v
			}
			launchedEnvs[commandID] = cp
			envMu.Unlock()
		},
	}

	procs := fakeProcessRunner{
		exec: func(_ []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
		},
	}
	auth := codingagents.NewAgentAuthStatus(procs, claudeMount, tmp)
	sessStore := codingagents.NewAgentSessionStore(100)
	transcripts := codingagents.NewAgentTranscriptService(store, logs, sessStore, claudeMount, nil)
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, time.Second)
	defaults := &DaemonAgentDefaults{daemonDefault: apigen.AgentTypeClaude}
	mcp := agentMCPServersAdapter{inner: NewWorkspaceMCPServers("", "")}
	plugins := codingagents.NewAgentPluginService(procs, claudeMount, tmp, defaults)

	agents := NewAgentRuntime(AgentRuntimeConfig{
		Worktrees:   wt,
		Store:       store,
		Registry:    reg,
		Commands:    capturing,
		ClaudeMount: claudeMount,
		Factory: func(seat AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(seat.Commands, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, "")
		},
	})
	defer agents.Close()

	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(wt, nil)
	api.WireCommands(cmdSvc, reg, wsCtx)
	api.WireAgents(
		agents,
		codingagents.NewAgentLaunchService(capturing, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, ""),
		codingagents.NewAgentSessionQueryService(store, sessStore),
		plugins,
		codingagents.NewPromptRefinementService(procs, wsCtx, defaults, claudeMount, tmp),
		defaults,
		"test",
		nil,
	)

	apiServer, err := httpapi.NewAPIServer(httpapi.APIConfig{
		APIToken: "secret-tok",
		BasePath: "/workspaces/container/9",
	}, api)
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	srv := httptest.NewServer(apiServer.Handler())
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/workspaces/container/9"

	// 1. Interactive Claude agent gets QITS_AUDIO_BRIDGE (not ANTIGRAVITY_MIC).
	started, err := agents.Start(AgentStartRequest{
		AgentID:       "claude-voice-1",
		WrapperBranch: "external/claude-voice-1",
		Harness:       apigen.AgentTypeClaude,
		Mode:          apigen.AgentLaunchModeInteractive,
		Adhoc:         true,
	})
	if err != nil {
		t.Fatalf("Start claude-voice-1: %v", err)
	}
	bridgeAddr, ok := agents.AudioAddress("claude-voice-1")
	if !ok || !strings.HasPrefix(bridgeAddr, "127.0.0.1:") {
		t.Fatalf("expected loopback QITS_AUDIO_BRIDGE addr, got %q ok=%v", bridgeAddr, ok)
	}
	envMu.Lock()
	envInteractive := launchedEnvs[started.CommandID]
	envMu.Unlock()
	if envInteractive[AudioBridgeEnvVar] != bridgeAddr {
		t.Fatalf("expected %s=%q in launch env, got %q", AudioBridgeEnvVar, bridgeAddr, envInteractive[AudioBridgeEnvVar])
	}
	if envInteractive[AntigravityMicEnvVar] != "" {
		t.Fatalf("expected %s to remain unset for Claude agent, got %q", AntigravityMicEnvVar, envInteractive[AntigravityMicEnvVar])
	}

	// 2. Non-interactive Claude launch does NOT receive QITS_AUDIO_BRIDGE or allocate a listener.
	chatStarted, err := agents.Start(AgentStartRequest{
		AgentID:       "claude-chat-1",
		WorkID:        "qits-6047",
		WrapperBranch: "external/claude-chat-1",
		Harness:       apigen.AgentTypeClaude,
		Mode:          apigen.AgentLaunchModeChat,
	})
	if err != nil {
		t.Fatalf("Start claude-chat-1: %v", err)
	}
	if addr, ok := agents.AudioAddress("claude-chat-1"); ok {
		t.Fatalf("expected no audio listener for non-interactive Claude, got %q", addr)
	}
	envMu.Lock()
	envChat := launchedEnvs[chatStarted.CommandID]
	envMu.Unlock()
	if envChat[AudioBridgeEnvVar] != "" {
		t.Fatalf("expected %s unset for non-interactive Claude, got %q", AudioBridgeEnvVar, envChat[AudioBridgeEnvVar])
	}

	// 3. Custom QITS_AUDIO_BRIDGE env override is preserved without allocating a bridge listener.
	customAddr := "127.0.0.1:49999"
	customStarted, err := agents.Start(AgentStartRequest{
		AgentID:       "claude-custom-1",
		WrapperBranch: "external/claude-custom-1",
		Harness:       apigen.AgentTypeClaude,
		Mode:          apigen.AgentLaunchModeInteractive,
		Adhoc:         true,
		Env:           map[string]string{AudioBridgeEnvVar: customAddr},
	})
	if err != nil {
		t.Fatalf("Start claude-custom-1: %v", err)
	}
	if addr, ok := agents.AudioAddress("claude-custom-1"); ok {
		t.Fatalf("expected no audio listener when custom QITS_AUDIO_BRIDGE set, got %q", addr)
	}
	envMu.Lock()
	envCustom := launchedEnvs[customStarted.CommandID]
	envMu.Unlock()
	if envCustom[AudioBridgeEnvVar] != customAddr {
		t.Fatalf("expected custom %s=%q preserved, got %q", AudioBridgeEnvVar, customAddr, envCustom[AudioBridgeEnvVar])
	}

	// 4. Detached arecord fast-fails with exit 1 before any workstation WS attaches.
	var detachedErr bytes.Buffer
	detachedCode := arecordshim.Command{
		Args: []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
		Getenv: func(k string) string {
			if k == AudioBridgeEnvVar {
				return bridgeAddr
			}
			return ""
		},
		Stderr: &detachedErr,
	}.Run(context.Background())
	if detachedCode != 1 || !strings.Contains(detachedErr.String(), "no audio received") {
		t.Fatalf("expected detached arecord fast-fail exit 1, got code=%d stderr=%q", detachedCode, detachedErr.String())
	}

	// 5. End-to-end: synthetic 16 kHz S16_LE PCM from mock workstation capture -> WS AudioBridge -> arecord shim stdout.
	wsConn, _, err := dialTestAudioWS(t, wsBase+"/audio/agent-worktrees/claude-voice-1", "secret-tok")
	if err != nil {
		t.Fatalf("dial claude-voice-1 audio ws: %v", err)
	}
	defer wsConn.CloseNow()

	syntheticPCM := bytes.Repeat([]byte{0x01, 0x02, 0xFE, 0xFF}, 4800) // 19200 bytes (600 ms at 16 kHz S16_LE mono)
	closeSeen := make(chan struct{})
	go func() {
		for {
			typ, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			kind, sid, _, ok := decodeAudioFrame(raw)
			if !ok {
				continue
			}
			switch kind {
			case AudioFrameOpen:
				go func(id uint32) {
					for off := 0; off < len(syntheticPCM); off += 3200 {
						end := min(off+3200, len(syntheticPCM))
						wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
						_ = wsConn.Write(wctx, websocket.MessageBinary, encodeAudioFrame(AudioFrameData, id, syntheticPCM[off:end]))
						cancel()
					}
					wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					_ = wsConn.Write(wctx, websocket.MessageBinary, encodeAudioFrame(AudioFrameClose, id, nil))
					cancel()
				}(sid)
			case AudioFrameClose:
				select {
				case <-closeSeen:
				default:
					close(closeSeen)
				}
			}
		}
	}()

	var capturedPCM, shimStderr bytes.Buffer
	code := arecordshim.Command{
		Args: []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
		Getenv: func(k string) string {
			if k == AudioBridgeEnvVar {
				return bridgeAddr
			}
			return ""
		},
		Stdout: &capturedPCM,
		Stderr: &shimStderr,
	}.Run(context.Background())
	if code != 0 {
		t.Fatalf("arecord shim exited %d (stderr=%q)", code, shimStderr.String())
	}
	if !bytes.Equal(capturedPCM.Bytes(), syntheticPCM) {
		t.Fatalf("end-to-end PCM mismatch: got %d bytes, want %d bytes", capturedPCM.Len(), len(syntheticPCM))
	}
	select {
	case <-closeSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("expected workstation WS to receive AudioFrameClose after arecord exited")
	}
}

func TestAudioBridgeAttachesBefore101AndSupersedesWithoutBlocking(t *testing.T) {
	t.Run("ImmediateTCPDialBeforeBindConn", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-pre101")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()

		bridge.afterAcceptHook = func(string) {
			close(entered)
			<-release
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-pre101")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		wsConn, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer wsConn.CloseNow()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for server to reach afterAcceptHook")
		}

		// A rejected non-WebSocket HTTP request must not detach or disturb the attached session.
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatalf("non-ws http.Get: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusSwitchingProtocols {
			t.Fatalf("expected non-101 status for plain HTTP request, got %d", resp.StatusCode)
		}

		// Dial loopback TCP and write payload while server is still stalled before bindConn.
		tcpConn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp before bindConn: %v", err)
		}
		defer tcpConn.Close()
		if _, err := tcpConn.Write([]byte("HELLO\n")); err != nil {
			t.Fatalf("write tcp before bindConn: %v", err)
		}

		// Release bindConn and sess.run; queued OPEN and DATA must drain cleanly.
		unblock()

		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, rawOpen, err := wsConn.Read(readCtx)
		if err != nil {
			t.Fatalf("read OPEN: %v", err)
		}
		kind, sid, _, ok := decodeAudioFrame(rawOpen)
		if !ok || kind != AudioFrameOpen || sid == 0 {
			t.Fatalf("expected OPEN frame, got kind=%d sid=%d ok=%v", kind, sid, ok)
		}

		var gotData bytes.Buffer
		for gotData.Len() < len("HELLO\n") {
			_, rawData, err := wsConn.Read(readCtx)
			if err != nil {
				t.Fatalf("read DATA: %v", err)
			}
			k, id, payload, ok := decodeAudioFrame(rawData)
			if !ok || k != AudioFrameData || id != sid {
				t.Fatalf("expected DATA for sid=%d, got kind=%d sid=%d ok=%v", sid, k, id, ok)
			}
			gotData.Write(payload)
		}
		if gotData.String() != "HELLO\n" {
			t.Fatalf("expected HELLO\\n, got %q", gotData.String())
		}

		wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer wcancel()
		if err := wsConn.Write(wctx, websocket.MessageBinary, encodeAudioFrame(AudioFrameData, sid, []byte("WORLD\n"))); err != nil {
			t.Fatalf("write DATA reply: %v", err)
		}
		if err := wsConn.Write(wctx, websocket.MessageBinary, encodeAudioFrame(AudioFrameClose, sid, nil)); err != nil {
			t.Fatalf("write CLOSE reply: %v", err)
		}

		_ = tcpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		reply, err := io.ReadAll(tcpConn)
		if err != nil {
			t.Fatalf("read tcp reply: %v", err)
		}
		if string(reply) != "WORLD\n" {
			t.Fatalf("expected WORLD\\n, got %q", string(reply))
		}
	})

	t.Run("NonBlockingSupersedeClosesTCPAndDeliversStatus", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-supersede")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-supersede")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws1, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws1: %v", err)
		}
		defer ws1.CloseNow()

		tcp1, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp1: %v", err)
		}
		defer tcp1.Close()

		ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
		_, open1, err := ws1.Read(ctx1)
		cancel1()
		if err != nil {
			t.Fatalf("ws1 read OPEN: %v", err)
		}
		if kind, _, _, ok := decodeAudioFrame(open1); !ok || kind != AudioFrameOpen {
			t.Fatalf("expected OPEN on ws1, got kind=%d ok=%v", kind, ok)
		}

		// ws1 is intentionally NOT reading yet. ws2 upgrade must not stall on ws1's 5s close handshake.
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		ws2, _, err := websocket.Dial(dialCtx, wsURL, nil)
		dialCancel()
		if err != nil {
			t.Fatalf("dial ws2 blocked or failed while ws1 unread: %v", err)
		}
		defer ws2.CloseNow()

		// tcp1 must close immediately on supersede.
		_ = tcp1.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := tcp1.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected tcp1 to close immediately on supersede")
		}

		// ws1 must receive 1000 "superseded".
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, err1 := ws1.Read(closeCtx)
		closeCancel()
		var ce websocket.CloseError
		if !errors.As(err1, &ce) || ce.Code != websocket.StatusNormalClosure || ce.Reason != "superseded" {
			t.Fatalf("expected ws1 CloseError 1000 \"superseded\", got err=%v", err1)
		}

		// New TCP dial routes to ws2.
		tcp2, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp2: %v", err)
		}
		defer tcp2.Close()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		_, open2, err := ws2.Read(ctx2)
		cancel2()
		if err != nil {
			t.Fatalf("ws2 read OPEN: %v", err)
		}
		if kind, _, _, ok := decodeAudioFrame(open2); !ok || kind != AudioFrameOpen {
			t.Fatalf("expected OPEN on ws2, got kind=%d ok=%v", kind, ok)
		}
	})

	t.Run("SupersedeBeforeBindConnPreservesStatusAndClosesTCP", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-prebind")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}

		ws1AtHook := make(chan struct{})
		releaseWS1 := make(chan struct{})
		var releaseOnce sync.Once
		unblockWS1 := func() { releaseOnce.Do(func() { close(releaseWS1) }) }
		defer unblockWS1()

		var accepts atomic.Int32
		bridge.afterAcceptHook = func(string) {
			if accepts.Add(1) == 1 {
				close(ws1AtHook)
				<-releaseWS1
			}
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-prebind")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws1, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws1: %v", err)
		}
		defer ws1.CloseNow()

		select {
		case <-ws1AtHook:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ws1 to reach afterAcceptHook")
		}

		// Dial tcp1 while ws1 is attached (pre-101) but before bindConn.
		tcp1, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp1: %v", err)
		}
		defer tcp1.Close()

		// Wait until acceptLoop has registered tcp1 on ws1's session.
		deadline := time.Now().Add(2 * time.Second)
		for {
			bridge.mu.Lock()
			entry := bridge.agents["agent-prebind"]
			bridge.mu.Unlock()
			var count int
			if entry != nil {
				entry.mu.Lock()
				sess := entry.session
				entry.mu.Unlock()
				if sess != nil {
					sess.mu.Lock()
					count = len(sess.streams)
					sess.mu.Unlock()
				}
			}
			if count == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for tcp1 to attach to ws1 session")
			}
			time.Sleep(time.Millisecond)
		}

		// Supersede ws1 with ws2 while ws1 is still blocked before bindConn.
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		ws2, _, err := websocket.Dial(dialCtx, wsURL, nil)
		dialCancel()
		if err != nil {
			t.Fatalf("dial ws2 while ws1 pre-bind: %v", err)
		}
		defer ws2.CloseNow()

		// tcp1 must close immediately on supersede even before ws1 resumes.
		_ = tcp1.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := tcp1.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected tcp1 to close immediately when pre-bind ws1 was superseded")
		}

		// Resume ws1; bindConn must close ws1 with 1000 "superseded".
		unblockWS1()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, err1 := ws1.Read(closeCtx)
		closeCancel()
		var ce websocket.CloseError
		if !errors.As(err1, &ce) || ce.Code != websocket.StatusNormalClosure || ce.Reason != "superseded" {
			t.Fatalf("expected pre-bind ws1 CloseError 1000 \"superseded\", got err=%v", err1)
		}

		// New TCP dial routes to ws2.
		tcp2, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp2: %v", err)
		}
		defer tcp2.Close()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
		_, open2, err := ws2.Read(ctx2)
		cancel2()
		if err != nil {
			t.Fatalf("ws2 read OPEN: %v", err)
		}
		if kind, _, _, ok := decodeAudioFrame(open2); !ok || kind != AudioFrameOpen {
			t.Fatalf("expected OPEN on ws2, got kind=%d ok=%v", kind, ok)
		}
	})
}

type captureAgentCommands struct {
	delegate codingagents.AgentCommands
	onLaunch func(commandID string, env map[string]string)
}

func (c *captureAgentCommands) LaunchAgent(
	name, script string,
	interactive bool,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	if c.onLaunch != nil {
		c.onLaunch(commandID, environment)
	}
	return c.delegate.LaunchAgent(name, "sleep 30", interactive, environment, commandID, agentSession, onExit, agent)
}

func (c *captureAgentCommands) LaunchChat(
	name, script string,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	protocolFactory commands.ChatProtocolFactory,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	return c.delegate.LaunchChat(name, script, environment, commandID, agentSession, onExit, protocolFactory, agent)
}

func (c *captureAgentCommands) ChatSend(commandID, text string) bool {
	return c.delegate.ChatSend(commandID, text)
}
func (c *captureAgentCommands) ChatRename(commandID, name string) bool {
	return c.delegate.ChatRename(commandID, name)
}
func (c *captureAgentCommands) SendKeystrokes(commandID, text string) commands.GuardedInput {
	return c.delegate.SendKeystrokes(commandID, text)
}
func (c *captureAgentCommands) HasDraft(commandID string) bool { return c.delegate.HasDraft(commandID) }
func (c *captureAgentCommands) SendKeystrokesUnlessDraft(commandID, text string) commands.GuardedInput {
	return c.delegate.SendKeystrokesUnlessDraft(commandID, text)
}
func (c *captureAgentCommands) ReportAgentSession(commandID, sessionID, transcriptPath string) error {
	return c.delegate.ReportAgentSession(commandID, sessionID, transcriptPath)
}
func (c *captureAgentCommands) OwnsSession(sessionID string) bool {
	return c.delegate.OwnsSession(sessionID)
}
func (c *captureAgentCommands) AgentTypeForSession(sessionID string) (string, bool) {
	return c.delegate.AgentTypeForSession(sessionID)
}
