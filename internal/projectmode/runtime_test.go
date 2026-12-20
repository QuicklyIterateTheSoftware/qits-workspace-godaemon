package projectmode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

type fakeProcessRunner struct {
	fn func(command []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error)
}

func (f fakeProcessRunner) Exec(command []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error) {
	if f.fn != nil {
		return f.fn(command, cwd, env, timeout)
	}
	return codingagents.ProcessResult{ExitCode: 0}, nil
}

func TestRuntimeOptionsAndLifecycleIdle(t *testing.T) {
	now := int64(1_700_000_000_000)
	rt, err := NewRuntime(Config{
		ProjectID: "proj-idle",
		RepoName:  "repo-idle",
		APIToken:  "tok",
		APIPort:   0,
		HooksPort: 0,
		// URL intentionally empty so Start() stays idle.
	},
		nil, // ignored safely
		WithLogger(nil),
		WithWorkspaceDir(t.TempDir()),
		WithProcessRunner(fakeProcessRunner{}),
		WithActions(noDeclaredActions{}),
		WithSkipProvision(true),
		WithSkipCapabilityProbe(true),
		WithClock(func() int64 { return now }),
	)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	if rt.API() == nil || rt.APIHandler() == nil || rt.ControlSocket() == nil ||
		rt.Hooks() == nil || rt.Credentials() == nil || rt.SessionStore() == nil ||
		rt.APIServer() == nil || rt.HooksServer() == nil {
		t.Fatalf("expected core accessors non-nil")
	}
	if rt.Store() != nil || rt.Registry() != nil || rt.CommandService() != nil ||
		rt.SessionKeeper() != nil || rt.FrontDeskKeeper() != nil ||
		rt.FrontDeskInbox() != nil || rt.NamedAgents() != nil {
		t.Fatalf("expected unwired accessors nil before Start")
	}

	// Start twice is idempotent; empty URL stays idle.
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	// Close twice is idempotent.
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestRuntimeStartSkipCloneAndRun(t *testing.T) {
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		<-r.Context().Done()
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	rt, err := NewRuntime(Config{
		URL:                     wsURL,
		Token:                   "tok",
		TokenSubject:            "sub",
		ProjectID:               "proj-1",
		RepoName:                "repo-1",
		APIToken:                "api-tok",
		APIBindAddress:          "127.0.0.1",
		APIPort:                 0,
		HooksPort:               0,
		ClaudeMount:             t.TempDir(),
		ClaudeConfigDir:         t.TempDir(),
		SessionCredentialsGrace: 5 * time.Second,
		Warnings:                []string{"sample warning"},
		TermGrace:               200 * time.Millisecond,
	},
		WithWorkspaceDir(t.TempDir()),
		WithSkipProvision(true),
		WithSkipCapabilityProbe(true),
		WithProcessRunner(fakeProcessRunner{}),
	)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()

	// Wait until API server binds.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rt.APIServer().Port() > 0 && rt.SessionKeeper() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rt.APIServer().Port() <= 0 {
		t.Fatalf("expected API server port bound")
	}
	if rt.Store() == nil || rt.Registry() == nil || rt.CommandService() == nil ||
		rt.FrontDeskKeeper() == nil || rt.FrontDeskInbox() == nil || rt.NamedAgents() == nil {
		t.Fatalf("expected all wired components non-nil after Start")
	}

	// Verify APIPortFunc returns bound port.
	if p := rt.ControlSocket().apiPort(); p != rt.APIServer().Port() {
		t.Fatalf("apiPort = %d, want %d", p, rt.APIServer().Port())
	}

	// Exercise hook webhook forwarding into control socket and activity listener.
	rt.Hooks().Handle("SessionStart", map[string]any{"session_id": "s1"}, "cmd-1")

	// Cancel Run and confirm graceful Close.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Run to stop")
	}
}

func TestRuntimeStartWithProvisioningAndNoAPIToken(t *testing.T) {
	// Create a bare git repo so ProvisionInto succeeds without network.
	tmp := t.TempDir()
	bareDir := filepath.Join(tmp, "proj-p", "my-repo")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("", "init", "--bare", bareDir)
	runGit(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	runGit("", "init", "-b", "main", workDir)
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workDir, "add", ".")
	runGit(workDir, "commit", "-m", "init")
	runGit(workDir, "remote", "add", "origin", bareDir)
	runGit(workDir, "push", "origin", "main")

	cloneDir := filepath.Join(tmp, "checkout")
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		<-r.Context().Done()
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	rt, err := NewRuntime(Config{
		URL:             wsURL,
		Token:           "tok",
		ProjectID:       "proj-p",
		RepoName:        "my-repo",
		GitBase:         "file://" + tmp,
		CheckoutFollow:  false,
		HooksPort:       0,
		Lifecycle:       LifecycleOnDemand,
		ClaudeMount:     t.TempDir(),
		ClaudeConfigDir: t.TempDir(),
		// APIToken intentionally empty to exercise startAPI warning branch.
	},
		WithWorkspaceDir(cloneDir),
		WithSkipCapabilityProbe(true),
		WithProcessRunner(fakeProcessRunner{}),
	)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	// Calling startProvisioning twice is safe.
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	rt.startProvisioning()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rt.provisioned.Load() && rt.SessionKeeper() != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !rt.provisioned.Load() {
		t.Fatalf("expected provisioning to succeed")
	}
	if rt.projContext == nil || rt.projContext.CommitHash() == "" {
		t.Fatalf("expected non-empty commit hash from provisioned repo")
	}
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRuntimeProvisionFailureRefusesSessionKeeper(t *testing.T) {
	rt, err := NewRuntime(Config{
		ProjectID: "proj-fail",
		RepoName:  "repo-fail",
		// Empty GitBase causes ProvisionInto to fail.
		ClaudeMount: t.TempDir(),
	}, WithWorkspaceDir(t.TempDir()), WithSkipCapabilityProbe(true))
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	rt.wireCapabilities()
	rt.provisioned.Store(false)
	rt.followCheckout()
	rt.keepFrontDesk()
	if rt.projContext.CommitHash() != "" {
		t.Fatalf("expected empty commit hash when unprovisioned")
	}
	if rt.SessionKeeper().refusal.Load() == nil {
		t.Fatalf("expected session keeper refused when provision failed")
	}
	_ = rt.Close(context.Background())
}

func TestRuntimeNewRuntimeErrorsAndMaterializeAgentConfig(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "nested", "agents.json")

	// Path set but doc empty.
	if _, err := NewRuntime(Config{AgentConfigurationPath: cfgPath}); err == nil {
		t.Fatalf("expected error when path set without document")
	}
	// Doc set but path empty.
	if _, err := NewRuntime(Config{AgentConfiguration: "{}"}); err == nil {
		t.Fatalf("expected error when document set without path")
	}
	// Invalid JSON document.
	if _, err := NewRuntime(Config{AgentConfiguration: "not-json", AgentConfigurationPath: cfgPath}); err == nil {
		t.Fatalf("expected error for invalid agent configuration JSON")
	}
	// Unwritable path (file as parent dir).
	blocker := filepath.Join(tmp, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRuntime(Config{AgentConfiguration: "{}", AgentConfigurationPath: filepath.Join(blocker, "cfg.json")}); err == nil {
		t.Fatalf("expected error when parent directory cannot be created")
	}
	// Valid agent configuration document.
	validDoc, _ := json.Marshal(map[string]any{"version": 1, "surfaces": []any{}})
	validPath := filepath.Join(tmp, "valid", "agents.json")
	if _, err := NewRuntime(Config{AgentConfiguration: string(validDoc), AgentConfigurationPath: validPath}); err != nil {
		t.Fatalf("expected valid agent configuration to load, got %v", err)
	}
	if _, err := os.Stat(validPath); err != nil {
		t.Fatalf("expected materialized file at %s: %v", validPath, err)
	}
}

func TestRuntimeAdapters(t *testing.T) {
	// daemonProjectContext nil funcs.
	ctx := &daemonProjectContext{projectID: "p", repoName: "r"}
	if ctx.ProjectID() != "p" || ctx.RepoName() != "r" || ctx.Branch() != "" || ctx.CommitHash() != "" {
		t.Fatalf("unexpected daemonProjectContext defaults")
	}
	ctx.branch = func() string { return "main" }
	ctx.commitHash = func() string { return "abc" }
	if ctx.Branch() != "main" || ctx.CommitHash() != "abc" {
		t.Fatalf("unexpected daemonProjectContext values")
	}

	// noDeclaredActions.
	var nd noDeclaredActions
	if _, ok := nd.Resolve("x"); ok || len(nd.Actions()) != 0 {
		t.Fatalf("expected noDeclaredActions empty")
	}

	// daemonAgentDefaults.
	d := &daemonAgentDefaults{
		defaultType:      "claude",
		activityTracking: true,
		ambientFacts:     ambientFactsOf("p1", "r1"),
		platformDomain:   "qits.example",
		workLinks:        codingagents.NewWorkLinkProjects("", nil),
	}
	if d.DefaultAgentType() != codingagents.AgentTypeClaude {
		t.Fatalf("expected claude default")
	}
	if d.Resolve("") != codingagents.AgentTypeClaude || d.Resolve(codingagents.AgentTypeKimi) != codingagents.AgentTypeKimi {
		t.Fatalf("unexpected Resolve")
	}
	if !d.ActivityTrackingEnabled() || d.RefinementModel() != "" || d.EntityID() != "" ||
		d.EntityBlocked() || d.EntityTitle() != "" || d.EntityStatus() != "" ||
		!d.WorkLinksEnabled() || d.PlatformDomain() != "qits.example" {
		t.Fatalf("unexpected daemonAgentDefaults values")
	}
	if d.SurfaceConfigurations() == nil {
		t.Fatalf("expected shipped surface configs when nil")
	}
	if facts := d.AmbientFacts(); facts["project"] != "p1" || facts["repository"] != "r1" {
		t.Fatalf("unexpected ambient facts: %v", facts)
	}
	_ = d.WorkLinkProjects()
	d.defaultType = "unknown"
	if d.DefaultAgentType() != codingagents.AgentTypeClaude {
		t.Fatalf("expected fallback to claude")
	}

	// projectMcpAdapter nil and non-nil.
	empty := projectMcpAdapter{}
	if empty.ServersFor(codingagents.AgentMcpScopeRepository) != nil || len(empty.PlatformHeaders()) != 0 || empty.LocalServers() != nil {
		t.Fatalf("unexpected empty projectMcpAdapter")
	}
	if _, ok := empty.ServerFor("qits", codingagents.AgentMcpScopeRepository); ok {
		t.Fatalf("expected missing server")
	}
	adapter := projectMcpAdapter{servers: NewProjectMcpServers("https://mcp.example/mcp", "tok")}
	if srv, ok := adapter.ServerFor(PlatformMCPServer, codingagents.AgentMcpScopeRepository); !ok || srv.URL != "https://mcp.example/mcp" {
		t.Fatalf("expected qits server, got %+v (%v)", srv, ok)
	}
	if _, ok := adapter.ServerFor("missing", codingagents.AgentMcpScopeRepository); ok {
		t.Fatalf("expected missing server false")
	}
	if hdr := adapter.PlatformHeaders(); hdr["Authorization"] != "Bearer tok" {
		t.Fatalf("unexpected platform headers: %v", hdr)
	}

	// productionDeskSession.
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(t.TempDir(), time.Second)
	pds := newProductionDeskSession(store, reg, ScrubAgentCommands(codingagents.NewCommandsAgentCommands(nil, reg, store)), nil)
	if pds.Running("missing") {
		t.Fatalf("expected missing not running")
	}
	if _, ok := pds.ActivityState("missing"); ok {
		t.Fatalf("expected nil activity callback false")
	}
	if pds.Submit("missing") || pds.HasDraft("missing") {
		t.Fatalf("expected submit/draft false on missing command")
	}
	if got := pds.Send("missing", "hi"); got != commands.GuardedInputNotRunning {
		t.Fatalf("expected NotRunning, got %v", got)
	}
	pdsWithAct := newProductionDeskSession(store, reg, nil, func(id string) (string, bool) { return AgentStateIdle, true })
	if st, ok := pdsWithAct.ActivityState("x"); !ok || st != AgentStateIdle {
		t.Fatalf("expected IDLE, got %q (%v)", st, ok)
	}
}
