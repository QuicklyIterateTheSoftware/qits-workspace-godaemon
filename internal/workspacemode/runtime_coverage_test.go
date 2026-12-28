package workspacemode

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

type covRTProcessRunner struct{}

func (covRTProcessRunner) Exec([]string, string, map[string]string, time.Duration) (codingagents.ProcessResult, error) {
	return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":false}`}, nil
}

func covRTStartWSServer(t *testing.T, onFrame func(string)) (*httptest.Server, string, <-chan struct{}) {
	t.Helper()
	connected := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		select {
		case connected <- struct{}{}:
		default:
		}
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if onFrame != nil {
				onFrame(string(data))
			}
		}
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	return srv, wsURL, connected
}

func TestCovRTNewRuntimeValidationAndMaterialization(t *testing.T) {
	// Invalid agent configuration (path without document).
	if _, err := NewRuntime(Config{AgentConfigurationPath: "/tmp/unused.json"}); err == nil {
		t.Fatal("expected error for path without document")
	}
	// Invalid materialized JSON document.
	badPath := filepath.Join(t.TempDir(), "surfaces.json")
	if _, err := NewRuntime(Config{
		AgentConfiguration:     "{not-json",
		AgentConfigurationPath: badPath,
	}); err == nil {
		t.Fatal("expected error for invalid surface configuration json")
	}
	// Valid materialized document from shipped JSON.
	doc := `{"version":2,"surfaces":[]}`
	goodPath := filepath.Join(t.TempDir(), "surfaces.json")
	rt, err := NewRuntime(Config{
		AgentConfiguration:     doc,
		AgentConfigurationPath: goodPath,
		APIBindAddress:         "127.0.0.1",
		APIPort:                -1,
		APIToken:               "cov-rt-token",
	})
	if err != nil {
		t.Fatalf("NewRuntime failed: %v", err)
	}
	if rt.API() == nil || rt.APIHandler() == nil {
		t.Fatal("expected API and APIHandler")
	}
	// Negative port fails to bind during Start (logged cleanly, non-fatal).
	badPortRT, err := NewRuntime(Config{
		APIBindAddress: "127.0.0.1",
		APIPort:        -1,
		APIToken:       "tok",
	}, RuntimeOptions{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkspaceDir: t.TempDir(),
		BaseDir:      t.TempDir(),
		SkipLoops:    true,
	})
	if err != nil {
		t.Fatalf("unexpected NewRuntime error: %v", err)
	}
	bpCtx, bpCancel := context.WithCancel(context.Background())
	if err := badPortRT.Start(bpCtx); err != nil {
		t.Fatalf("Start with bad port returned error: %v", err)
	}
	bpCancel()
	_ = badPortRT.Close(context.Background())
	// SkipLoops start + Close (idempotent).
	rt2, err := NewRuntime(Config{
		APIBindAddress: "127.0.0.1",
		APIPort:        18339,
		APIToken:       "cov-rt-tok2",
	}, RuntimeOptions{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkspaceDir: t.TempDir(),
		BaseDir:      t.TempDir(),
		SkipLoops:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := rt2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := rt2.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := rt2.Close(context.Background()); err != nil {
		t.Fatal("second Close should be no-op")
	}
}

func TestCovRTRunStartProvisionAndCallbacks(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsDir := filepath.Join(tmp, "agents")
	agentCfgDir := filepath.Join(tmp, "agent-config")
	claudeMount := filepath.Join(tmp, "claude")
	cgroupDir := filepath.Join(tmp, "cgroup")

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "add", "README.md")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, tmp, "clone", origin, base)
	mustGit(t, base, "remote", "set-head", "origin", "main")

	var mu sync.Mutex
	var frames []string
	_, wsURL, connected := covRTStartWSServer(t, func(f string) {
		mu.Lock()
		frames = append(frames, f)
		mu.Unlock()
	})

	// Test blank URL idle branch first.
	idleRT, err := NewRuntime(Config{}, RuntimeOptions{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkspaceDir: tmp,
		BaseDir:      base,
		AgentsDir:    agentsDir,
		AgentCfgDir:  agentCfgDir,
		CgroupDir:    cgroupDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	idleCtx, idleCancel := context.WithCancel(context.Background())
	if err := idleRT.Start(idleCtx); err != nil {
		t.Fatal(err)
	}
	idleCancel()
	_ = idleRT.Close(context.Background())

	// Full Runtime lifecycle with mock WS server, real base clone, ephemeral ports.
	cfg := Config{
		URL:                          wsURL,
		Token:                        "cov-token",
		WorkspaceID:                  "ws-cov-1",
		RepoID:                       "repo-cov-1",
		ProjectID:                    "proj-cov",
		RepoName:                     "my-repo",
		GitBaseURL:                   "file://" + tmp,
		Domain:                       "example.test",
		TranscriptShipPollMS:         25,
		TranscriptTailPollMS:         100,
		BaseSyncIntervalMS:           60000,
		AutoPushPollMS:               60000,
		AutoPushCoalesceMS:           50,
		AutoPushMaxAttempts:          1,
		AutoPushBackoffInitialMS:     10,
		AutoPushBackoffMaxMS:         20,
		TermGraceMS:                  200,
		HooksPort:                    0,
		APIBindAddress:               "127.0.0.1",
		APIPort:                      18340,
		APIToken:                     "api-tok",
		ClaudeMount:                  claudeMount,
		AgentDefaultType:             "CLAUDE",
		AgentActivityTrackingEnabled: true,
		RefinementModel:              "haiku",
		WorkspaceImageVersion:        "img-v1",
		PlatformMCPURL:               "http://mcp.test",
		AutoPushEnabled:              false,
	}
	rt, err := NewRuntime(cfg, RuntimeOptions{
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkspaceDir:  tmp,
		BaseDir:       base,
		AgentsDir:     agentsDir,
		AgentCfgDir:   agentCfgDir,
		CgroupDir:     cgroupDir,
		Processes:     covRTProcessRunner{},
		SkipProvision: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Calling startProvisioning twice exercises atomic guard.
	ctx, cancel := context.WithCancel(context.Background())
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("control socket did not connect")
	}

	// Invoke startWorkspace directly (avoids network git fetch failures against local base).
	rt.startWorkspace()
	// Exercise declaredFrameworks callback via /detection on a standing agent.
	if _, err := rt.agents.Start(AgentStartRequest{
		AgentID:  "rt-stand-1",
		Standing: true,
	}); err != nil {
		// Auth is loggedIn=false in covRTProcessRunner, which still invokes Factory!
		_ = err
	}
	if rec := httptest.NewRecorder(); true {
		rt.APIHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent-worktrees/rt-stand-1/detection", nil))
	}
	if rt.originSync != nil {
		if rt.originSync.agentEnvironment != nil {
			_, _ = rt.originSync.agentEnvironment("rt-stand-1")
		}
		if rt.originSync.standingAgents != nil {
			_ = rt.originSync.standingAgents()
		}
	}
	// Exercise Factory branch callbacks directly (wrapper branch + repoHead) when Factory runs.
	if rt.agents != nil && rt.agents.factory != nil {
		svc := rt.agents.factory(AgentSeat{
			AgentID:       "rt-seat-1",
			WorkID:        "w1",
			EntityID:      "PROJ-1",
			WrapperBranch: "ticket/t-1",
			Directory:     base,
			Entity:        &codingagents.EntityFacts{Title: "T", Status: "OPEN"},
			Commands:      rt.agents.commands,
			Credential:    "tok",
		})
		_ = svc
	}
	// Exercise shipper Observe returning true via transcriptPath on AgentActivity.
	tp := filepath.Join(claudeMount, "proj", "s1.jsonl")
	_ = os.MkdirAll(filepath.Dir(tp), 0o755)
	_ = os.WriteFile(tp, []byte(`{"type":"user"}`+"\n"), 0o644)
	rt.sendTagged(AgentActivity{
		CommandID:      S("c-ship"),
		State:          S(StateIdle),
		SessionID:      S("s1"),
		TranscriptPath: S(tp),
	})
	time.Sleep(25 * time.Millisecond)
	// Exercise exitOwner with nil agents.
	_ = (&Runtime{}).exitOwner("c1")
	// Exercise controlSocket shipper SendIfConnected closure.
	if rt.shipper != nil {
		rt.shipper.Poll()
	}
	// Also test wrapperName and imageVersion branches.
	if rt.wrapperName() != "my-repo" {
		t.Fatalf("wrapperName = %q", rt.wrapperName())
	}
	if rt.imageVersion() != "img-v1" {
		t.Fatalf("imageVersion = %q", rt.imageVersion())
	}
	noName := &Runtime{cfg: Config{RepoID: "r-only", BuildVersion: "bv-1"}}
	if noName.wrapperName() != "r-only" || noName.imageVersion() != "bv-1" {
		t.Fatalf("unexpected fallbacks: %q %q", noName.wrapperName(), noName.imageVersion())
	}
	emptyMeta := &Runtime{}
	if emptyMeta.wrapperName() != "wrapper" || emptyMeta.imageVersion() != "unknown" {
		t.Fatalf("unexpected empty fallbacks: %q %q", emptyMeta.wrapperName(), emptyMeta.imageVersion())
	}

	// Exercise defaultsFor with entity.
	def := rt.defaultsFor("ticket/t-1", "PROJ-1", &codingagents.EntityFacts{Blocked: true, Title: "T", Status: "OPEN"})
	if !def.EntityBlocked() || def.EntityTitle() != "T" || def.EntityStatus() != "OPEN" {
		t.Fatalf("unexpected defaultsFor entity facts")
	}

	// Exercise control socket handlers directly.
	cs := rt.controlSocket
	if cs == nil {
		t.Fatal("expected controlSocket")
	}
	_ = cs.handlers.LocalAPIAddr()
	_ = cs.handlers.ConfigState()
	_ = cs.handlers.Describe()
	cs.handlers.OnPullBranch("main")
	cs.handlers.OnResync(TranscriptResync{})
	cs.handlers.OnReportHooks()
	cs.handlers.OnShipConnect()

	// Exercise Runtime callback helpers.
	rt.sendTagged(AgentActivity{CommandID: S("c1"), State: S(StateIdle)})
	rt.forwardActivity("c1", StateIdle)
	_ = rt.harnessStoppedByDaemon("c1")
	_ = rt.harnessInFlight("c1")
	// An opened or ended dialog sends the command's last frame again (qits-5596).
	rt.hooks.Handle("SessionStart", nil, "c-dialog")
	again := make(chan Message, 1)
	rt.hooks.frames.Lock()
	rt.hooks.send = func(m Message) { again <- m }
	rt.hooks.frames.Unlock()
	rt.agents.onDialog("c-dialog")
	if m := (<-again).(AgentActivity); V(m.CommandID) != "c-dialog" {
		t.Fatalf("%+v", m)
	}
	rt.hooks.frames.Lock()
	rt.hooks.send = rt.sendTagged
	rt.hooks.frames.Unlock()
	rt.reportKill("c1", "Stop", 137, "oom")
	_ = rt.exitOwner("c1")
	rt.harnessExited(AgentHarnessExit{CommandID: S("c1")})
	rt.nudge(workspaceChangeTopicCommands)
	rt.shipTranscripts()

	// Wait briefly for poll loop tick.
	time.Sleep(50 * time.Millisecond)

	// StartProvisioning exercises background provisioning path + idempotency.
	rt.startProvisioning()
	rt.startProvisioning()

	// Blank WorkspaceID nudge is no-op.
	(&Runtime{}).nudge("TOP")

	// Also exercise Run() on a separate minimal Runtime.
	runRT, err := NewRuntime(Config{}, RuntimeOptions{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkspaceDir: tmp,
		BaseDir:      base,
		SkipLoops:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- runRT.Run(runCtx) }()
	time.Sleep(15 * time.Millisecond)
	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	// Close before canceling ctx so transcriptPollLoop takes the <-r.stopCh branch.
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	cancel()
}
