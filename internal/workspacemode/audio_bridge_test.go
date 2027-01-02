package workspacemode

import (
	"bytes"
	"context"
	"encoding/binary"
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
	kind, sid1, _, ok := decodeAudioFrame(openFrame)
	if !ok || kind != AudioFrameOpen {
		t.Fatalf("ws1 expected OPEN frame, got kind=%d ok=%v", kind, ok)
	}

	// Attach socket 2: must supersede ws1 and rebind surviving tcp1 onto ws2.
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

	// ws2 receives replayed OPEN for surviving tcp1.
	readCtxRebind, cancelRebind := context.WithTimeout(context.Background(), 2*time.Second)
	_, rebindFrame, err := ws2.Read(readCtxRebind)
	cancelRebind()
	if err != nil {
		t.Fatalf("ws2 expected replayed OPEN for tcp1: %v", err)
	}
	rebindKind, rebindSID, _, rebindOK := decodeAudioFrame(rebindFrame)
	if !rebindOK || rebindKind != AudioFrameOpen || rebindSID != sid1 {
		t.Fatalf("ws2 expected replayed OPEN sid=%d, got kind=%d sid=%d ok=%v", sid1, rebindKind, rebindSID, rebindOK)
	}

	// New TCP dial must also route to ws2 with a distinct monotonic stream ID.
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
	if !ok2 || kind2 != AudioFrameOpen || sid2 <= sid1 {
		t.Fatalf("ws2 expected OPEN frame with sid>%d, got kind=%d sid=%d ok=%v", sid1, kind2, sid2, ok2)
	}

	// Deliberately disconnecting ws2 with 1000 must close both tcp1 and tcp2 immediately.
	_ = ws2.Close(websocket.StatusNormalClosure, "bye")
	_ = tcp1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := tcp1.Read(buf); err == nil {
		t.Fatalf("expected tcp1 to close when ws2 disconnected deliberately (sid=%d)", sid1)
	}
	_ = tcp2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := tcp2.Read(buf); err == nil {
		t.Fatalf("expected tcp2 to close when ws2 disconnected deliberately (sid=%d)", sid2)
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

	t.Run("NonBlockingSupersedeRebindsTCPAndDeliversStatus", func(t *testing.T) {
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
		kind1, sid1, _, ok := decodeAudioFrame(open1)
		if !ok || kind1 != AudioFrameOpen {
			t.Fatalf("expected OPEN on ws1, got kind=%d ok=%v", kind1, ok)
		}

		// ws1 is intentionally NOT reading yet. ws2 upgrade must not stall on ws1's 5s close handshake.
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		ws2, _, err := websocket.Dial(dialCtx, wsURL, nil)
		dialCancel()
		if err != nil {
			t.Fatalf("dial ws2 blocked or failed while ws1 unread: %v", err)
		}
		defer ws2.CloseNow()

		// ws2 must receive replayed OPEN for surviving tcp1 immediately.
		rebindCtx, rebindCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, rebindOpen, err := ws2.Read(rebindCtx)
		rebindCancel()
		if err != nil {
			t.Fatalf("ws2 read replayed OPEN: %v", err)
		}
		if k, sid, _, ok := decodeAudioFrame(rebindOpen); !ok || k != AudioFrameOpen || sid != sid1 {
			t.Fatalf("expected replayed OPEN sid=%d on ws2, got kind=%d sid=%d ok=%v", sid1, k, sid, ok)
		}

		// ws1 must receive 1000 "superseded".
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, err1 := ws1.Read(closeCtx)
		closeCancel()
		var ce websocket.CloseError
		if !errors.As(err1, &ce) || ce.Code != websocket.StatusNormalClosure || ce.Reason != "superseded" {
			t.Fatalf("expected ws1 CloseError 1000 \"superseded\", got err=%v", err1)
		}

		// Traffic on tcp1 now flows over ws2.
		wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = ws2.Write(wctx, websocket.MessageBinary, encodeAudioFrame(AudioFrameData, sid1, []byte("AFTER_SUPERSEDE")))
		wcancel()
		if err != nil {
			t.Fatalf("ws2 write to rebound tcp1: %v", err)
		}
		got := make([]byte, len("AFTER_SUPERSEDE"))
		_ = tcp1.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(tcp1, got); err != nil {
			t.Fatalf("tcp1 read after supersede: %v", err)
		}
		if string(got) != "AFTER_SUPERSEDE" {
			t.Fatalf("tcp1 got %q, want AFTER_SUPERSEDE", string(got))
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

	t.Run("SupersedeBeforeBindConnPreservesStatusAndRebindsTCP", func(t *testing.T) {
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

		// Wait until acceptLoop has registered tcp1 on entry.streams.
		deadline := time.Now().Add(2 * time.Second)
		for {
			bridge.mu.Lock()
			entry := bridge.agents["agent-prebind"]
			bridge.mu.Unlock()
			var count int
			if entry != nil {
				entry.mu.Lock()
				count = len(entry.streams)
				entry.mu.Unlock()
			}
			if count == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for tcp1 to attach to agent entry")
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

		// ws2 receives replayed OPEN for surviving tcp1 immediately.
		rebindCtx, rebindCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, rebindOpen, err := ws2.Read(rebindCtx)
		rebindCancel()
		if err != nil {
			t.Fatalf("ws2 read replayed OPEN: %v", err)
		}
		rebindKind, sid1, _, rebindOK := decodeAudioFrame(rebindOpen)
		if !rebindOK || rebindKind != AudioFrameOpen || sid1 == 0 {
			t.Fatalf("expected replayed OPEN on ws2, got kind=%d sid=%d ok=%v", rebindKind, sid1, rebindOK)
		}

		// Resume ws1; bindConn must close ws1 with 1000 "superseded" without disturbing tcp1.
		unblockWS1()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _, err1 := ws1.Read(closeCtx)
		closeCancel()
		var ce websocket.CloseError
		if !errors.As(err1, &ce) || ce.Code != websocket.StatusNormalClosure || ce.Reason != "superseded" {
			t.Fatalf("expected pre-bind ws1 CloseError 1000 \"superseded\", got err=%v", err1)
		}

		// tcp1 continues delivering to ws2.
		if _, err := tcp1.Write([]byte("PING")); err != nil {
			t.Fatalf("write tcp1 after pre-bind supersede: %v", err)
		}
		dataCtx, dataCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, dataFrame, err := ws2.Read(dataCtx)
		dataCancel()
		if err != nil {
			t.Fatalf("ws2 read tcp1 data: %v", err)
		}
		if k, sid, payload, ok := decodeAudioFrame(dataFrame); !ok || k != AudioFrameData || sid != sid1 || string(payload) != "PING" {
			t.Fatalf("expected DATA sid=%d PING, got kind=%d sid=%d payload=%q ok=%v", sid1, k, sid, string(payload), ok)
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

func encodeMicwireFrame(ft byte, payload []byte) []byte {
	out := make([]byte, micwireHeaderLen+len(payload))
	out[0] = ft
	binary.LittleEndian.PutUint32(out[1:micwireHeaderLen], uint32(len(payload)))
	copy(out[micwireHeaderLen:], payload)
	return out
}

type parsedMicwireFrame struct {
	ft      byte
	payload []byte
}

func parseAllMicwireFrames(t *testing.T, raw []byte) []parsedMicwireFrame {
	t.Helper()
	var frames []parsedMicwireFrame
	off := 0
	for off < len(raw) {
		if len(raw)-off < micwireHeaderLen {
			t.Fatalf("truncated micwire header at offset %d (remaining %d bytes)", off, len(raw)-off)
		}
		ft := raw[off]
		fl := binary.LittleEndian.Uint32(raw[off+1 : off+micwireHeaderLen])
		if ft != micwireFrameAudio && ft != micwireFrameControl {
			t.Fatalf("unknown micwire frame type 0x%02x at offset %d", ft, off)
		}
		if fl > micwireMaxPayload {
			t.Fatalf("oversized micwire payload %d at offset %d", fl, off)
		}
		off += micwireHeaderLen
		if len(raw)-off < int(fl) {
			t.Fatalf("truncated micwire payload at offset %d: have %d, want %d", off, len(raw)-off, fl)
		}
		frames = append(frames, parsedMicwireFrame{
			ft:      ft,
			payload: append([]byte(nil), raw[off:off+int(fl)]...),
		})
		off += int(fl)
	}
	return frames
}

func readAudioFrame(t *testing.T, ws *websocket.Conn, timeout time.Duration) (byte, uint32, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	typ, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("ws.Read: %v", err)
	}
	if typ != websocket.MessageBinary {
		t.Fatalf("expected binary WS frame, got %v", typ)
	}
	kind, sid, payload, ok := decodeAudioFrame(raw)
	if !ok {
		t.Fatalf("invalid audio frame (%d bytes)", len(raw))
	}
	return kind, sid, append([]byte(nil), payload...)
}

func writeAudioFrame(t *testing.T, ws *websocket.Conn, kind byte, sid uint32, payload []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageBinary, encodeAudioFrame(kind, sid, payload)); err != nil {
		t.Fatalf("ws.Write(kind=%d sid=%d): %v", kind, sid, err)
	}
}

func waitForAgentHoldState(t *testing.T, bridge *AudioBridge, agentID string, wantHolding bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		bridge.mu.Lock()
		entry := bridge.agents[agentID]
		bridge.mu.Unlock()
		if entry != nil {
			entry.mu.Lock()
			holding := entry.holding
			sess := entry.session
			entry.mu.Unlock()
			if holding == wantHolding && (!wantHolding || sess == nil) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for agent %q holding=%v", agentID, wantHolding)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestAudioBridgeHoldAcrossUnexpectedDropAndReattach(t *testing.T) {
	cases := []struct {
		name   string
		dropWS func(ws *websocket.Conn)
	}{
		{
			name:   "RawTCPEOF",
			dropWS: func(ws *websocket.Conn) { _ = ws.CloseNow() },
		},
		{
			name:   "GoingAway1001",
			dropWS: func(ws *websocket.Conn) { _ = ws.Close(websocket.StatusGoingAway, "proxy restart") },
		},
		{
			name:   "AndroidNormalClosureReconnecting",
			dropWS: func(ws *websocket.Conn) { _ = ws.Close(websocket.StatusNormalClosure, "reconnecting") },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge := NewAudioBridge(nil)
			bridge.holdGrace = 5 * time.Second
			defer bridge.Close()

			agentID := "agent-hold-" + strings.ToLower(tc.name)
			addr, err := bridge.EnsureListener(agentID)
			if err != nil {
				t.Fatalf("EnsureListener: %v", err)
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bridge.ServeWebSocket(w, r, agentID)
			}))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

			ws1, _, err := dialTestAudioWS(t, wsURL, "")
			if err != nil {
				t.Fatalf("dial ws1: %v", err)
			}
			defer ws1.CloseNow()

			// Open mic stream (stream 1) and speaker stream (stream 2).
			micConn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatalf("dial mic: %v", err)
			}
			defer micConn.Close()
			k, micID, _ := readAudioFrame(t, ws1, 2*time.Second)
			if k != AudioFrameOpen || micID == 0 {
				t.Fatalf("expected mic OPEN, got kind=%d sid=%d", k, micID)
			}

			// Send initial mic PCM chunk over ws1.
			micPart1 := bytes.Repeat([]byte{0x12, 0x34}, 640)
			writeAudioFrame(t, ws1, AudioFrameData, micID, micPart1)
			gotMic1 := make([]byte, len(micPart1))
			_ = micConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.ReadFull(micConn, gotMic1); err != nil {
				t.Fatalf("read micPart1: %v", err)
			}
			if !bytes.Equal(gotMic1, micPart1) {
				t.Fatal("micPart1 mismatch")
			}

			// Open speaker stream and complete JETSKI-AUDIO/1 handshake.
			spkConn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatalf("dial spk: %v", err)
			}
			defer spkConn.Close()
			k, spkID, _ := readAudioFrame(t, ws1, 2*time.Second)
			if k != AudioFrameOpen || spkID <= micID {
				t.Fatalf("expected speaker OPEN sid>%d, got kind=%d sid=%d", micID, k, spkID)
			}

			helloLine := "JETSKI-AUDIO/1 speaker rate=24000\n"
			if _, err := spkConn.Write([]byte(helloLine)); err != nil {
				t.Fatalf("write hello: %v", err)
			}
			var gotHello bytes.Buffer
			for gotHello.Len() < len(helloLine) {
				k, sid, p := readAudioFrame(t, ws1, 2*time.Second)
				if k != AudioFrameData || sid != spkID {
					t.Fatalf("expected speaker hello DATA, got kind=%d sid=%d", k, sid)
				}
				gotHello.Write(p)
			}
			if gotHello.String() != helloLine {
				t.Fatalf("got hello %q, want %q", gotHello.String(), helloLine)
			}

			// Client replies JETSKI-AUDIO/1 OK\n; harness must receive it once.
			writeAudioFrame(t, ws1, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))
			okBuf := make([]byte, len("JETSKI-AUDIO/1 OK\n"))
			_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.ReadFull(spkConn, okBuf); err != nil {
				t.Fatalf("harness read OK: %v", err)
			}
			if string(okBuf) != "JETSKI-AUDIO/1 OK\n" {
				t.Fatalf("harness got %q, want JETSKI-AUDIO/1 OK\\n", string(okBuf))
			}

			// Send one full frame + first half of a second frame over ws1, then drop ws1 mid-frame!
			frame1 := encodeMicwireFrame(micwireFrameAudio, bytes.Repeat([]byte{0xA1}, 64))
			frame2Payload := bytes.Repeat([]byte{0xB2}, 100)
			frame2 := encodeMicwireFrame(micwireFrameAudio, frame2Payload)
			preDropBytes := append(append([]byte(nil), frame1...), frame2[:35]...) // ends mid-payload of frame2
			if _, err := spkConn.Write(preDropBytes); err != nil {
				t.Fatalf("write pre-drop speaker frames: %v", err)
			}
			var gotPreDrop bytes.Buffer
			for gotPreDrop.Len() < len(preDropBytes) {
				k, sid, p := readAudioFrame(t, ws1, 2*time.Second)
				if k != AudioFrameData || sid != spkID {
					t.Fatalf("expected speaker pre-drop DATA, got kind=%d sid=%d", k, sid)
				}
				gotPreDrop.Write(p)
			}

			// Trigger unexpected WS drop and wait for hold window to activate.
			tc.dropWS(ws1)
			waitForAgentHoldState(t, bridge, agentID, true)

			// While held, harness continuously writes >256 KiB of speaker audio (finishing frame2,
			// sending many complete frames, and stopping mid-payload of a held frame) without stalling!
			_ = spkConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := spkConn.Write(frame2[35:]); err != nil {
				t.Fatalf("write remainder of frame2 during hold: %v", err)
			}
			bulkFrame := encodeMicwireFrame(micwireFrameAudio, bytes.Repeat([]byte{0xCC}, 4096))
			for range 70 { // ~287 KiB drained while held
				if _, err := spkConn.Write(bulkFrame); err != nil {
					t.Fatalf("write bulk speaker audio during hold: %v", err)
				}
			}
			// Payload length (5000) exceeds bulkFrame's 4096-byte payload so frameRem == len(midHoldFrame)-75
			// cannot alias an in-progress bulkFrame while st.readLoop() drains the kernel loopback buffer.
			midHoldFrame := encodeMicwireFrame(micwireFrameAudio, bytes.Repeat([]byte{0xDD}, 5000))
			if _, err := spkConn.Write(midHoldFrame[:75]); err != nil {
				t.Fatalf("write partial mid-hold frame: %v", err)
			}

			// Wait until st.readLoop() has drained through midHoldFrame[:75] before dialing ws2 so
			// unread bulkFrames do not remain buffered in the kernel loopback socket across rebind.
			wantRem := uint32(len(midHoldFrame) - 75)
			drainDeadline := time.Now().Add(5 * time.Second)
			for {
				bridge.mu.Lock()
				entry := bridge.agents[agentID]
				bridge.mu.Unlock()
				drained := false
				if entry != nil {
					entry.mu.Lock()
					if st := entry.streams[spkID]; st != nil {
						st.mu.Lock()
						drained = st.proto == protoJetskiSpeaker &&
							st.frameHdrLen == 0 &&
							st.frameRem == wantRem
						st.mu.Unlock()
					}
					entry.mu.Unlock()
				}
				if drained {
					break
				}
				if time.Now().After(drainDeadline) {
					t.Fatalf("timed out waiting for held speaker stream %d to drain through midHoldFrame[:75] (want frameRem=%d)", spkID, wantRem)
				}
				time.Sleep(2 * time.Millisecond)
			}

			// Reattach ws2 within grace window.
			ws2, _, err := dialTestAudioWS(t, wsURL, "")
			if err != nil {
				t.Fatalf("dial ws2: %v", err)
			}
			defer ws2.CloseNow()
			waitForAgentHoldState(t, bridge, agentID, false)

			// Expect replayed OPEN(micID), OPEN(spkID), and DATA(spkID, helloLine) in exact order.
			k, sid, _ := readAudioFrame(t, ws2, 2*time.Second)
			if k != AudioFrameOpen || sid != micID {
				t.Fatalf("ws2 expected replayed OPEN micID=%d, got kind=%d sid=%d", micID, k, sid)
			}
			k, sid, _ = readAudioFrame(t, ws2, 2*time.Second)
			if k != AudioFrameOpen || sid != spkID {
				t.Fatalf("ws2 expected replayed OPEN spkID=%d, got kind=%d sid=%d", spkID, k, sid)
			}
			k, sid, p := readAudioFrame(t, ws2, 2*time.Second)
			if k != AudioFrameData || sid != spkID || string(p) != helloLine {
				t.Fatalf("ws2 expected replayed speaker hello, got kind=%d sid=%d payload=%q", k, sid, string(p))
			}

			// ws2 sends split JETSKI-AUDIO/1 OK\n — MUST be absorbed (harness must NEVER see it).
			writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 "))
			writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("OK\n"))

			// Harness writes remainder of partial midHoldFrame + clean 'C' (clear) + clean 'A' frame.
			postClear := encodeMicwireFrame(micwireFrameControl, nil)
			postAudioPayload := bytes.Repeat([]byte{0xEE, 0xFF}, 64)
			postAudio := encodeMicwireFrame(micwireFrameAudio, postAudioPayload)
			afterRebindWire := append(append([]byte(nil), midHoldFrame[75:]...), postClear...)
			afterRebindWire = append(afterRebindWire, postAudio...)
			_ = spkConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := spkConn.Write(afterRebindWire); err != nil {
				t.Fatalf("write post-rebind speaker frames: %v", err)
			}

			// Verify ws2 receives ONLY clean postClear + postAudio starting at exact frame boundary.
			wantAfterRebind := append(append([]byte(nil), postClear...), postAudio...)
			var gotAfterRebind bytes.Buffer
			for gotAfterRebind.Len() < len(wantAfterRebind) {
				k, sid, payload := readAudioFrame(t, ws2, 2*time.Second)
				if k != AudioFrameData || sid != spkID {
					t.Fatalf("ws2 expected speaker DATA after rebind, got kind=%d sid=%d", k, sid)
				}
				gotAfterRebind.Write(payload)
			}
			parsed := parseAllMicwireFrames(t, gotAfterRebind.Bytes())
			if len(parsed) != 2 || parsed[0].ft != micwireFrameControl || len(parsed[0].payload) != 0 ||
				parsed[1].ft != micwireFrameAudio || !bytes.Equal(parsed[1].payload, postAudioPayload) {
				t.Fatalf("unexpected resynced micwire frames: %+v", parsed)
			}

			// Verify duplicate OK was absorbed: harness speaker TCP must NOT have received any bytes.
			_ = spkConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
			dupCheck := make([]byte, 32)
			n, rerr := spkConn.Read(dupCheck)
			if n > 0 {
				t.Fatalf("harness unexpectedly received duplicate bytes on speaker TCP: %q", string(dupCheck[:n]))
			}
			if ne, ok := rerr.(net.Error); !ok || !ne.Timeout() {
				t.Fatalf("expected speaker TCP to stay open (read timeout), got err=%v", rerr)
			}

			// Verify mic stream resumes delivering PCM cleanly after rebind.
			micPart2 := bytes.Repeat([]byte{0x56, 0x78}, 640)
			writeAudioFrame(t, ws2, AudioFrameData, micID, micPart2)
			gotMic2 := make([]byte, len(micPart2))
			_ = micConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.ReadFull(micConn, gotMic2); err != nil {
				t.Fatalf("read micPart2 after rebind: %v", err)
			}
			if !bytes.Equal(gotMic2, micPart2) {
				t.Fatal("micPart2 mismatch")
			}
		})
	}
}

func TestAudioBridgeMidFrameHeaderSplitResync(t *testing.T) {
	cases := []struct {
		name         string
		partialFrame []byte
		splitAt      int
	}{
		{
			name:         "SplitAudioHeaderAtByte2",
			partialFrame: encodeMicwireFrame(micwireFrameAudio, bytes.Repeat([]byte{0x42}, 80)),
			splitAt:      2,
		},
		{
			name:         "SplitClearHeaderAtByte3",
			partialFrame: encodeMicwireFrame(micwireFrameControl, nil),
			splitAt:      3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bridge := NewAudioBridge(nil)
			bridge.holdGrace = 5 * time.Second
			defer bridge.Close()

			agentID := "agent-hdr-" + strings.ToLower(tc.name)
			addr, err := bridge.EnsureListener(agentID)
			if err != nil {
				t.Fatalf("EnsureListener: %v", err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bridge.ServeWebSocket(w, r, agentID)
			}))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

			ws1, _, err := dialTestAudioWS(t, wsURL, "")
			if err != nil {
				t.Fatalf("dial ws1: %v", err)
			}
			defer ws1.CloseNow()

			spkConn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatalf("dial spk: %v", err)
			}
			defer spkConn.Close()

			k, spkID, _ := readAudioFrame(t, ws1, 2*time.Second)
			if k != AudioFrameOpen {
				t.Fatalf("expected OPEN, got %d", k)
			}

			hello := "JETSKI-AUDIO/1 speaker rate=24000\n"
			if _, err := spkConn.Write([]byte(hello)); err != nil {
				t.Fatalf("write hello: %v", err)
			}
			_, _, p := readAudioFrame(t, ws1, 2*time.Second)
			if string(p) != hello {
				t.Fatalf("got hello %q", string(p))
			}
			writeAudioFrame(t, ws1, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))
			_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.ReadFull(spkConn, make([]byte, len("JETSKI-AUDIO/1 OK\n"))); err != nil {
				t.Fatalf("read OK: %v", err)
			}

			// Send partial 5-byte header over ws1 and confirm ws1 received it before dropping.
			if _, err := spkConn.Write(tc.partialFrame[:tc.splitAt]); err != nil {
				t.Fatalf("write partial header: %v", err)
			}
			var gotPart bytes.Buffer
			for gotPart.Len() < tc.splitAt {
				_, _, d := readAudioFrame(t, ws1, 2*time.Second)
				gotPart.Write(d)
			}

			_ = ws1.CloseNow()
			waitForAgentHoldState(t, bridge, agentID, true)

			ws2, _, err := dialTestAudioWS(t, wsURL, "")
			if err != nil {
				t.Fatalf("dial ws2: %v", err)
			}
			defer ws2.CloseNow()

			if k, sid, _ := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameOpen || sid != spkID {
				t.Fatalf("expected replayed OPEN sid=%d, got kind=%d sid=%d", spkID, k, sid)
			}
			if k, sid, d := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameData || sid != spkID || string(d) != hello {
				t.Fatalf("expected replayed hello, got kind=%d sid=%d payload=%q", k, sid, string(d))
			}
			writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))

			// Finish partial frame + follow immediately with clean 'A' frame.
			cleanPayload := []byte("CLEAN-AUDIO-AFTER-HEADER-SPLIT")
			cleanFrame := encodeMicwireFrame(micwireFrameAudio, cleanPayload)
			wire := append(append([]byte(nil), tc.partialFrame[tc.splitAt:]...), cleanFrame...)
			if _, err := spkConn.Write(wire); err != nil {
				t.Fatalf("write remainder + cleanFrame: %v", err)
			}

			var got bytes.Buffer
			for got.Len() < len(cleanFrame) {
				k, sid, d := readAudioFrame(t, ws2, 2*time.Second)
				if k != AudioFrameData || sid != spkID {
					t.Fatalf("expected DATA, got kind=%d sid=%d", k, sid)
				}
				got.Write(d)
			}
			frames := parseAllMicwireFrames(t, got.Bytes())
			if len(frames) != 1 || frames[0].ft != micwireFrameAudio || !bytes.Equal(frames[0].payload, cleanPayload) {
				t.Fatalf("unexpected frames after header-split resync: %+v", frames)
			}
		})
	}
}

func TestAudioBridgeUnacknowledgedSpeakerHelloForwardsOKOnReattach(t *testing.T) {
	bridge := NewAudioBridge(nil)
	bridge.holdGrace = 5 * time.Second
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-unack")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-unack")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws1, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()

	spkConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial spk: %v", err)
	}
	defer spkConn.Close()

	_, spkID, _ := readAudioFrame(t, ws1, 2*time.Second)
	hello := "JETSKI-AUDIO/1 speaker rate=24000\n"
	if _, err := spkConn.Write([]byte(hello)); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_, _, gotHello := readAudioFrame(t, ws1, 2*time.Second)
	if string(gotHello) != hello {
		t.Fatalf("got hello %q", string(gotHello))
	}

	// Drop ws1 BEFORE it sends JETSKI-AUDIO/1 OK\n!
	_ = ws1.CloseNow()
	waitForAgentHoldState(t, bridge, "agent-unack", true)

	// Reattach ws2 -> receives OPEN + hello; ws2's OK\n MUST be forwarded to harness.
	ws2, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()

	if k, sid, _ := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameOpen || sid != spkID {
		t.Fatalf("ws2 expected OPEN sid=%d, got kind=%d sid=%d", spkID, k, sid)
	}
	if k, sid, d := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameData || sid != spkID || string(d) != hello {
		t.Fatalf("ws2 expected replayed hello, got kind=%d sid=%d payload=%q", k, sid, string(d))
	}

	writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))
	okBuf := make([]byte, len("JETSKI-AUDIO/1 OK\n"))
	_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(spkConn, okBuf); err != nil {
		t.Fatalf("harness did not receive forwarded OK after unack drop: %v", err)
	}
	if string(okBuf) != "JETSKI-AUDIO/1 OK\n" {
		t.Fatalf("harness got %q, want JETSKI-AUDIO/1 OK\\n", string(okBuf))
	}

	// Now drop ws2 and reattach ws3: ws3's OK\n MUST be absorbed because harness already got OK.
	_ = ws2.CloseNow()
	waitForAgentHoldState(t, bridge, "agent-unack", true)

	ws3, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws3: %v", err)
	}
	defer ws3.CloseNow()

	_, _, _ = readAudioFrame(t, ws3, 2*time.Second) // OPEN
	_, _, _ = readAudioFrame(t, ws3, 2*time.Second) // hello
	writeAudioFrame(t, ws3, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))

	_ = spkConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	extra := make([]byte, 32)
	if n, rerr := spkConn.Read(extra); n > 0 {
		t.Fatalf("harness received duplicate OK on 2nd reattach: %q", string(extra[:n]))
	} else if ne, ok := rerr.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expected speaker TCP open after absorbed OK, got err=%v", rerr)
	}
}

func TestAudioBridgeReattachedSpeakerErrAbortsStream(t *testing.T) {
	bridge := NewAudioBridge(nil)
	bridge.holdGrace = 5 * time.Second
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-err")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-err")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws1, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()

	spkConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial spk: %v", err)
	}
	defer spkConn.Close()

	_, spkID, _ := readAudioFrame(t, ws1, 2*time.Second)
	hello := "JETSKI-AUDIO/1 speaker rate=24000\n"
	_, _ = spkConn.Write([]byte(hello))
	_, _, _ = readAudioFrame(t, ws1, 2*time.Second)
	writeAudioFrame(t, ws1, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))
	_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(spkConn, make([]byte, len("JETSKI-AUDIO/1 OK\n"))); err != nil {
		t.Fatalf("read initial OK: %v", err)
	}

	_ = ws1.CloseNow()
	waitForAgentHoldState(t, bridge, "agent-err", true)

	ws2, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()

	_, _, _ = readAudioFrame(t, ws2, 2*time.Second) // OPEN
	_, _, _ = readAudioFrame(t, ws2, 2*time.Second) // hello

	// Reconnected client reports speaker playback failure; daemon must abort harness TCP cleanly.
	writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 ERR audio device busy\n"))
	_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := spkConn.Read(make([]byte, 32)); err == nil {
		t.Fatal("expected speaker TCP to abort on JETSKI-AUDIO/1 ERR after reattach")
	}
}

func TestAudioBridgeNewTCPDialDuringHoldWindow(t *testing.T) {
	bridge := NewAudioBridge(nil)
	bridge.holdGrace = 5 * time.Second
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-dial-hold")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-dial-hold")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws1, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()

	micConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial mic: %v", err)
	}
	defer micConn.Close()
	_, micID, _ := readAudioFrame(t, ws1, 2*time.Second)

	// Drop ws1 unexpectedly to enter hold window.
	_ = ws1.CloseNow()
	waitForAgentHoldState(t, bridge, "agent-dial-hold", true)

	// Dial a brand-new speaker TCP connection during the hold window and write its hello!
	spkConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial spk during hold: %v", err)
	}
	defer spkConn.Close()
	hello := "JETSKI-AUDIO/1 speaker rate=16000\n"
	if _, err := spkConn.Write([]byte(hello)); err != nil {
		t.Fatalf("write hello during hold: %v", err)
	}

	// Wait until the daemon has captured the new stream's hello while still held.
	deadline := time.Now().Add(2 * time.Second)
	for {
		bridge.mu.Lock()
		entry := bridge.agents["agent-dial-hold"]
		bridge.mu.Unlock()
		captured := false
		if entry != nil {
			entry.mu.Lock()
			for _, st := range entry.streams {
				st.mu.Lock()
				if st.proto == protoJetskiSpeaker && string(st.capturedHello) == hello {
					captured = true
				}
				st.mu.Unlock()
			}
			entry.mu.Unlock()
		}
		if captured {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for new speaker hello capture during hold")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Reattach ws2: both mic and newly-dialed speaker (with hello) must replay cleanly.
	ws2, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()

	k1, sid1, _ := readAudioFrame(t, ws2, 2*time.Second)
	if k1 != AudioFrameOpen || sid1 != micID {
		t.Fatalf("expected OPEN micID=%d, got kind=%d sid=%d", micID, k1, sid1)
	}
	k2, spkID, _ := readAudioFrame(t, ws2, 2*time.Second)
	if k2 != AudioFrameOpen || spkID <= micID {
		t.Fatalf("expected OPEN spkID>%d, got kind=%d sid=%d", micID, k2, spkID)
	}
	k3, sid3, d3 := readAudioFrame(t, ws2, 2*time.Second)
	if k3 != AudioFrameData || sid3 != spkID || string(d3) != hello {
		t.Fatalf("expected replayed hello for new held stream, got kind=%d sid=%d payload=%q", k3, sid3, string(d3))
	}

	// ws2 replies OK\n -> harness on spkConn receives OK\n and can stream micwire frames.
	writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))
	okBuf := make([]byte, len("JETSKI-AUDIO/1 OK\n"))
	_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(spkConn, okBuf); err != nil {
		t.Fatalf("read OK on newly held speaker stream: %v", err)
	}
	if string(okBuf) != "JETSKI-AUDIO/1 OK\n" {
		t.Fatalf("got %q, want JETSKI-AUDIO/1 OK\\n", string(okBuf))
	}
}

type audioSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *audioSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *audioSyncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *audioSyncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func TestAudioBridgeArecordContinuityAcrossUnexpectedDrop(t *testing.T) {
	bridge := NewAudioBridge(nil)
	bridge.holdGrace = 5 * time.Second
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-arecord-hold")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-arecord-hold")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws1, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()

	part1 := bytes.Repeat([]byte{0x10, 0x20, 0x30, 0x40}, 800) // 3200 bytes (100ms)
	part2 := bytes.Repeat([]byte{0x50, 0x60, 0x70, 0x80}, 800) // 3200 bytes (100ms)

	var capturedPCM audioSyncBuffer
	var shimStderr bytes.Buffer
	shimDone := make(chan int, 1)
	go func() {
		code := arecordshim.Command{
			Args: []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
			Getenv: func(k string) string {
				if k == AudioBridgeEnvVar {
					return addr
				}
				return ""
			},
			Stdout: &capturedPCM,
			Stderr: &shimStderr,
		}.Run(context.Background())
		shimDone <- code
	}()

	// ws1 receives OPEN from arecord, writes part1, then drops unexpectedly.
	k, sid, _ := readAudioFrame(t, ws1, 2*time.Second)
	if k != AudioFrameOpen || sid == 0 {
		t.Fatalf("ws1 expected OPEN from arecord, got kind=%d sid=%d", k, sid)
	}
	writeAudioFrame(t, ws1, AudioFrameData, sid, part1)

	// Wait deterministically until arecord has observed all of part1 before abrupt WS close.
	flushDeadline := time.Now().Add(5 * time.Second)
	for capturedPCM.Len() < len(part1) {
		select {
		case code := <-shimDone:
			t.Fatalf("arecord exited prematurely before drop: code=%d stderr=%q", code, shimStderr.String())
		default:
		}
		if time.Now().After(flushDeadline) {
			t.Fatalf("timed out waiting for arecord to receive part1: got %d/%d bytes", capturedPCM.Len(), len(part1))
		}
		time.Sleep(2 * time.Millisecond)
	}
	_ = ws1.CloseNow()
	waitForAgentHoldState(t, bridge, "agent-arecord-hold", true)

	// arecord must still be running (not exited with EOF during hold).
	select {
	case code := <-shimDone:
		t.Fatalf("arecord exited prematurely during hold: code=%d stderr=%q", code, shimStderr.String())
	case <-time.After(40 * time.Millisecond):
	}

	// Reattach ws2: receives replayed OPEN for the same stream, writes part2 + CLOSE.
	ws2, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()

	k2, sid2, _ := readAudioFrame(t, ws2, 2*time.Second)
	if k2 != AudioFrameOpen || sid2 != sid {
		t.Fatalf("ws2 expected replayed OPEN sid=%d, got kind=%d sid=%d", sid, k2, sid2)
	}
	writeAudioFrame(t, ws2, AudioFrameData, sid2, part2)
	writeAudioFrame(t, ws2, AudioFrameClose, sid2, nil)

	select {
	case code := <-shimDone:
		if code != 0 {
			t.Fatalf("arecord exited %d (stderr=%q)", code, shimStderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for arecord to finish after reattach")
	}

	want := append(append([]byte(nil), part1...), part2...)
	if !bytes.Equal(capturedPCM.Bytes(), want) {
		t.Fatalf("arecord PCM mismatch across reconnect: got %d bytes, want %d bytes", capturedPCM.Len(), len(want))
	}
}

func TestAudioBridgeDeliberateHangupRemoveAndGraceTimeout(t *testing.T) {
	t.Run("DeliberateNormalCloseStopped", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		bridge.holdGrace = 5 * time.Second
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-stop")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-stop")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer ws.CloseNow()

		tcpConn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp: %v", err)
		}
		defer tcpConn.Close()
		_, _, _ = readAudioFrame(t, ws, 2*time.Second)

		_ = ws.Close(websocket.StatusNormalClosure, "stopped")
		_ = tcpConn.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := tcpConn.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected deliberate 1000 \"stopped\" to close TCP immediately")
		}

		// Subsequent TCP dial must fail fast (no hold window entered).
		c2, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial c2: %v", err)
		}
		defer c2.Close()
		_ = c2.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c2.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected immediate EOF on detached dial after deliberate stop")
		}
	})

	t.Run("DeliberateNormalCloseDetached", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		bridge.holdGrace = 5 * time.Second
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-detach")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-detach")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer ws.CloseNow()

		tcpConn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp: %v", err)
		}
		defer tcpConn.Close()
		_, _, _ = readAudioFrame(t, ws, 2*time.Second)

		_ = ws.Close(websocket.StatusNormalClosure, "detached")
		_ = tcpConn.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := tcpConn.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected deliberate 1000 \"detached\" to close TCP immediately")
		}
	})

	t.Run("GraceTimeoutExpiry", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		bridge.holdGrace = 300 * time.Millisecond
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-expire")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-expire")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer ws.CloseNow()

		tcpConn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp: %v", err)
		}
		defer tcpConn.Close()
		_, _, _ = readAudioFrame(t, ws, 2*time.Second)

		_ = ws.CloseNow()
		waitForAgentHoldState(t, bridge, "agent-expire", true)

		// After grace expires (~120ms), held TCP stream must close cleanly.
		_ = tcpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := tcpConn.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected held TCP stream to close after grace window expired")
		}
		waitForAgentHoldState(t, bridge, "agent-expire", false)

		// Post-expiry TCP dial must fail fast.
		c2, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial c2: %v", err)
		}
		defer c2.Close()
		_ = c2.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c2.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected immediate EOF on dial after grace timeout")
		}
	})

	t.Run("RemoveAgentDuringHold", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		bridge.holdGrace = 10 * time.Second
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-rm-hold")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-rm-hold")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer ws.CloseNow()

		tcpConn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp: %v", err)
		}
		defer tcpConn.Close()
		_, _, _ = readAudioFrame(t, ws, 2*time.Second)

		_ = ws.CloseNow()
		waitForAgentHoldState(t, bridge, "agent-rm-hold", true)

		bridge.Remove("agent-rm-hold")
		_ = tcpConn.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := tcpConn.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected RemoveAgent during hold to close TCP immediately")
		}
		if _, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			t.Fatal("expected listener closed after RemoveAgent")
		}
	})

	t.Run("LastHeldStreamNaturalEOFCancelsHold", func(t *testing.T) {
		bridge := NewAudioBridge(nil)
		bridge.holdGrace = 10 * time.Second
		defer bridge.Close()

		addr, err := bridge.EnsureListener("agent-eof-hold")
		if err != nil {
			t.Fatalf("EnsureListener: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bridge.ServeWebSocket(w, r, "agent-eof-hold")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ws, _, err := dialTestAudioWS(t, wsURL, "")
		if err != nil {
			t.Fatalf("dial ws: %v", err)
		}
		defer ws.CloseNow()

		tcpConn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial tcp: %v", err)
		}
		_, _, _ = readAudioFrame(t, ws, 2*time.Second)

		_ = ws.CloseNow()
		waitForAgentHoldState(t, bridge, "agent-eof-hold", true)

		// Harness closes the only held stream cleanly.
		_ = tcpConn.Close()
		waitForAgentHoldState(t, bridge, "agent-eof-hold", false)

		// Hold window is now cancelled, so a new TCP dial must fail fast.
		c2, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial c2: %v", err)
		}
		defer c2.Close()
		_ = c2.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c2.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected immediate EOF once last held stream closed")
		}
	})
}

func TestAudioBridgeLiveSupersedePreservesSpeakerAndMicStreams(t *testing.T) {
	bridge := NewAudioBridge(nil)
	bridge.holdGrace = 5 * time.Second
	defer bridge.Close()

	addr, err := bridge.EnsureListener("agent-live-supersede")
	if err != nil {
		t.Fatalf("EnsureListener: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bridge.ServeWebSocket(w, r, "agent-live-supersede")
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ws1, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws1: %v", err)
	}
	defer ws1.CloseNow()

	// Open mic and speaker streams on ws1.
	micConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial mic: %v", err)
	}
	defer micConn.Close()
	_, micID, _ := readAudioFrame(t, ws1, 2*time.Second)

	spkConn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial spk: %v", err)
	}
	defer spkConn.Close()
	_, spkID, _ := readAudioFrame(t, ws1, 2*time.Second)

	hello := "JETSKI-AUDIO/1 speaker rate=24000\n"
	_, _ = spkConn.Write([]byte(hello))
	_, _, _ = readAudioFrame(t, ws1, 2*time.Second)
	writeAudioFrame(t, ws1, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))
	_ = spkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(spkConn, make([]byte, len("JETSKI-AUDIO/1 OK\n"))); err != nil {
		t.Fatalf("read initial OK: %v", err)
	}

	// Send partial micwire frame on ws1 (simulating half-open Wi-Fi/5G drop mid-frame).
	partial := encodeMicwireFrame(micwireFrameAudio, bytes.Repeat([]byte{0x77}, 120))
	_, _ = spkConn.Write(partial[:40])
	var gotPart bytes.Buffer
	for gotPart.Len() < 40 {
		_, _, d := readAudioFrame(t, ws1, 2*time.Second)
		gotPart.Write(d)
	}

	// ws2 connects while ws1 is STILL open (live supersede).
	ws2, _, err := dialTestAudioWS(t, wsURL, "")
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	defer ws2.CloseNow()

	// Late RESET frame attempted on superseded ws1 must NOT kill mic or speaker!
	_ = ws1.Write(context.Background(), websocket.MessageBinary, encodeAudioFrame(AudioFrameReset, spkID, []byte("stale")))

	// ws1 must receive 1000 "superseded".
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, _, err1 := ws1.Read(closeCtx)
	closeCancel()
	var ce websocket.CloseError
	if !errors.As(err1, &ce) || ce.Code != websocket.StatusNormalClosure || ce.Reason != "superseded" {
		t.Fatalf("expected ws1 CloseError 1000 \"superseded\", got err=%v", err1)
	}

	// ws2 receives replayed OPEN(micID), OPEN(spkID), DATA(spkID, hello).
	if k, sid, _ := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameOpen || sid != micID {
		t.Fatalf("expected OPEN micID=%d, got kind=%d sid=%d", micID, k, sid)
	}
	if k, sid, _ := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameOpen || sid != spkID {
		t.Fatalf("expected OPEN spkID=%d, got kind=%d sid=%d", spkID, k, sid)
	}
	if k, sid, d := readAudioFrame(t, ws2, 2*time.Second); k != AudioFrameData || sid != spkID || string(d) != hello {
		t.Fatalf("expected replayed hello, got kind=%d sid=%d payload=%q", k, sid, string(d))
	}

	// ws2 sends OK\n (absorbed) and resumes mic + speaker cleanly on next micwire frame boundary.
	writeAudioFrame(t, ws2, AudioFrameData, spkID, []byte("JETSKI-AUDIO/1 OK\n"))

	cleanPayload := []byte("POST-SUPERSEDE-AUDIO")
	cleanFrame := encodeMicwireFrame(micwireFrameAudio, cleanPayload)
	_, _ = spkConn.Write(append(append([]byte(nil), partial[40:]...), cleanFrame...))

	var got bytes.Buffer
	for got.Len() < len(cleanFrame) {
		k, sid, d := readAudioFrame(t, ws2, 2*time.Second)
		if k != AudioFrameData || sid != spkID {
			t.Fatalf("expected DATA sid=%d, got kind=%d sid=%d", spkID, k, sid)
		}
		got.Write(d)
	}
	frames := parseAllMicwireFrames(t, got.Bytes())
	if len(frames) != 1 || frames[0].ft != micwireFrameAudio || !bytes.Equal(frames[0].payload, cleanPayload) {
		t.Fatalf("unexpected frames after live supersede: %+v", frames)
	}

	micData := []byte("MIC-AFTER-SUPERSEDE")
	writeAudioFrame(t, ws2, AudioFrameData, micID, micData)
	gotMic := make([]byte, len(micData))
	_ = micConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(micConn, gotMic); err != nil {
		t.Fatalf("read mic after supersede: %v", err)
	}
	if !bytes.Equal(gotMic, micData) {
		t.Fatalf("mic mismatch: got %q, want %q", string(gotMic), string(micData))
	}
}
