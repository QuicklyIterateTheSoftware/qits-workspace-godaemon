package codingagents

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

// --- Shared fakes for launch_service tests ---

type fakeCheckout struct {
	branch string
	commit string
}

func (c fakeCheckout) Branch() string     { return c.branch }
func (c fakeCheckout) CommitHash() string { return c.commit }

type fakeDefaults struct {
	agentType        AgentType
	activityTracking bool
	refinementModel  string
	configs          *AgentSurfaceConfigurations
	ambientFacts     map[string]string
	entityID         string
	entityBlocked    bool
	entityTitle      string
	entityStatus     string
	workLinksEnabled bool
	workLinkProjects []string
	platformDomain   string
}

func (d fakeDefaults) DefaultAgentType() AgentType {
	if d.agentType == "" {
		return AgentTypeClaude
	}
	return d.agentType
}
func (d fakeDefaults) ActivityTrackingEnabled() bool { return d.activityTracking }
func (d fakeDefaults) RefinementModel() string       { return d.refinementModel }
func (d fakeDefaults) Resolve(req AgentType) AgentType {
	if req != "" {
		return req
	}
	return d.DefaultAgentType()
}
func (d fakeDefaults) SurfaceConfigurations() *AgentSurfaceConfigurations {
	if d.configs == nil {
		return ShippedSurfaceConfigurations()
	}
	return d.configs
}
func (d fakeDefaults) AmbientFacts() map[string]string { return d.ambientFacts }
func (d fakeDefaults) EntityID() string                { return d.entityID }
func (d fakeDefaults) EntityBlocked() bool             { return d.entityBlocked }
func (d fakeDefaults) EntityTitle() string             { return d.entityTitle }
func (d fakeDefaults) EntityStatus() string            { return d.entityStatus }
func (d fakeDefaults) WorkLinksEnabled() bool          { return d.workLinksEnabled }
func (d fakeDefaults) WorkLinkProjects() []string      { return d.workLinkProjects }
func (d fakeDefaults) PlatformDomain() string          { return d.platformDomain }

type fakeMcpServers struct {
	servers  []ScopedMcp
	byKey    map[string]ScopedMcp
	local    []LocalMcp
	platform map[string]string
}

func (m fakeMcpServers) ServersFor(_ AgentMcpScope) []ScopedMcp { return slices.Clone(m.servers) }
func (m fakeMcpServers) ServerFor(key string, _ AgentMcpScope) (ScopedMcp, bool) {
	if m.byKey != nil {
		s, ok := m.byKey[key]
		return s, ok
	}
	for _, s := range m.servers {
		if s.Key == key {
			return s, true
		}
	}
	return ScopedMcp{}, false
}
func (m fakeMcpServers) LocalServers() []LocalMcp           { return slices.Clone(m.local) }
func (m fakeMcpServers) PlatformHeaders() map[string]string { return m.platform }

type fakeAgentCommands struct {
	mu sync.Mutex

	launchAgentErr error
	launchChatErr  error
	chatRenameOK   bool
	guardedResult  commands.GuardedInput
	ownsSession    map[string]bool
	sessionTypes   map[string]string

	launchedAgents []fakeLaunchedAgent
	launchedChats  []fakeLaunchedChat
	chatSent       []string
	chatRenamed    []string
	keystrokes     []string
	guardedCalls   []string
	reported       []string
	exitListeners  map[string]commands.CommandExitListener
	factories      map[string]commands.ChatProtocolFactory
}

type fakeLaunchedAgent struct {
	id, name, script string
	interactive      bool
	env              map[string]string
	ref              *commands.AgentSessionRef
	meta             commands.AgentLaunchMetadata
}

type fakeLaunchedChat struct {
	id, name, script string
	env              map[string]string
	ref              *commands.AgentSessionRef
	meta             commands.AgentLaunchMetadata
}

func newFakeAgentCommands() *fakeAgentCommands {
	return &fakeAgentCommands{
		chatRenameOK:  true,
		guardedResult: commands.GuardedInputWritten,
		ownsSession:   make(map[string]bool),
		sessionTypes:  make(map[string]string),
		exitListeners: make(map[string]commands.CommandExitListener),
		factories:     make(map[string]commands.ChatProtocolFactory),
	}
}

func (f *fakeAgentCommands) LaunchAgent(
	name, script string,
	interactive bool,
	env map[string]string,
	commandID string,
	ref *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	meta commands.AgentLaunchMetadata,
) (commands.Command, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.launchAgentErr != nil {
		return commands.Command{}, f.launchAgentErr
	}
	id := commandID
	if id == "" {
		id = "login-cmd-1"
	}
	f.launchedAgents = append(f.launchedAgents, fakeLaunchedAgent{
		id: id, name: name, script: script, interactive: interactive, env: env, ref: ref, meta: meta,
	})
	if onExit != nil {
		f.exitListeners[id] = onExit
	}
	return commands.Command{ID: id, ActionName: name}, nil
}

func (f *fakeAgentCommands) LaunchChat(
	name, script string,
	env map[string]string,
	commandID string,
	ref *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	factory commands.ChatProtocolFactory,
	meta commands.AgentLaunchMetadata,
) (commands.Command, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.launchChatErr != nil {
		return commands.Command{}, f.launchChatErr
	}
	f.launchedChats = append(f.launchedChats, fakeLaunchedChat{
		id: commandID, name: name, script: script, env: env, ref: ref, meta: meta,
	})
	if onExit != nil {
		f.exitListeners[commandID] = onExit
	}
	if factory != nil {
		f.factories[commandID] = factory
		if p := factory(commands.ProcessPipes{}, ""); p != nil {
			_ = p.Close()
		}
	}
	return commands.Command{ID: commandID, ActionName: name}, nil
}

func (f *fakeAgentCommands) ChatSend(commandID, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chatSent = append(f.chatSent, commandID+":"+text)
	return true
}

func (f *fakeAgentCommands) ChatRename(commandID, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chatRenamed = append(f.chatRenamed, commandID+":"+name)
	return f.chatRenameOK
}

func (f *fakeAgentCommands) SendKeystrokes(commandID, text string) commands.GuardedInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keystrokes = append(f.keystrokes, commandID+":"+text)
	return commands.GuardedInputWritten
}

func (f *fakeAgentCommands) HasDraft(_ string) bool { return false }

func (f *fakeAgentCommands) SendKeystrokesUnlessDraft(commandID, text string) commands.GuardedInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.guardedCalls = append(f.guardedCalls, commandID+":"+text)
	return f.guardedResult
}

func (f *fakeAgentCommands) ReportAgentSession(commandID, sessionID, transcriptPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reported = append(f.reported, commandID+":"+sessionID+":"+transcriptPath)
	return nil
}

func (f *fakeAgentCommands) OwnsSession(sessionID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ownsSession[sessionID]
}

func (f *fakeAgentCommands) AgentTypeForSession(sessionID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.sessionTypes[sessionID]
	return t, ok
}

// --- Tests for errors.go ---

func TestErrorsFormatting(t *testing.T) {
	if got := NewAgentNotSignedInError(AgentTypeClaude).Error(); !strings.Contains(got, "Claude Code") {
		t.Fatalf("unexpected claude error: %s", got)
	}
	if got := NewAgentNotSignedInError(AgentTypeKimi).Error(); !strings.Contains(got, "Kimi Code") {
		t.Fatalf("unexpected kimi error: %s", got)
	}
	if got := NewAgentNotSignedInError(AgentType("OTHER")).Error(); !strings.Contains(got, "the coding agent") {
		t.Fatalf("unexpected default error: %s", got)
	}
	if got := NewClaudeLoginHeldByEgressError().Error(); !strings.Contains(got, "qits-egress") {
		t.Fatalf("unexpected egress error: %s", got)
	}
	cause := errors.New("root cause")
	e1 := NewInvalidAgentConfigurationError("custom msg", cause)
	if e1.Error() != "custom msg" || !errors.Is(e1, cause) {
		t.Fatalf("unexpected error: %v", e1)
	}
	e2 := NewInvalidAgentConfigurationError("", cause)
	if e2.Error() != "root cause" {
		t.Fatalf("expected cause message, got %q", e2.Error())
	}
	e3 := NewInvalidAgentConfigurationError("", nil)
	if e3.Error() != "invalid agent configuration" {
		t.Fatalf("expected default message, got %q", e3.Error())
	}
	if got := invalidConfig("", "", "broken").Error(); got != "Agent configuration broken" {
		t.Fatalf("unexpected invalidConfig: %q", got)
	}
	if got := invalidConfig("cfg.json", "version", "bad").Error(); got != "cfg.json: version bad" {
		t.Fatalf("unexpected invalidConfig: %q", got)
	}
}

// --- Tests for process.go ---

func TestLocalProcessExecutor(t *testing.T) {
	exec := NewLocalProcessExecutor()
	if _, err := exec.Exec(nil, "", nil, time.Second); err == nil {
		t.Fatal("expected error for empty command")
	}

	res, err := exec.Exec(
		[]string{"sh", "-c", "printf '%s' \"$TEST_FOO\"; printf 'err' >&2"},
		t.TempDir(),
		map[string]string{"TEST_FOO": "bar"},
		5*time.Second,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 0 || res.TimedOut || res.Stdout != "bar" || res.Stderr != "err" || res.Output() != "barerr" {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Non-zero exit.
	resFail, err := exec.Exec([]string{"sh", "-c", "echo oops >&2; exit 7"}, "", nil, 5*time.Second)
	if err != nil || resFail.ExitCode != 7 || resFail.TimedOut {
		t.Fatalf("unexpected exit result: %+v err=%v", resFail, err)
	}

	// Start failure (missing binary).
	if _, err := exec.Exec([]string{"definitely-does-not-exist-qits-xyz"}, "", nil, 5*time.Second); err == nil {
		t.Fatal("expected start failure error")
	}

	// Timeout.
	resTO, err := exec.Exec([]string{"sleep", "5"}, "", nil, 50*time.Millisecond)
	if err != nil || !resTO.TimedOut {
		t.Fatalf("expected timeout, got res=%+v err=%v", resTO, err)
	}
}

// --- Tests for capabilities.go ---

func TestHarnessCapabilityService(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()
	var calls atomic.Int32
	runner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			calls.Add(1)
			switch {
			case cmd[0] == "claude" && cmd[1] == "--help":
				return ProcessResult{ExitCode: 0, Stdout: "  --effort <level>  (low, medium, high)\n"}
			case cmd[0] == "claude" && cmd[1] == "--version":
				return ProcessResult{ExitCode: 0, Stdout: "1.2.3 (Claude Code)\n"}
			case cmd[0] == "claude" && cmd[1] == "auth":
				return ProcessResult{ExitCode: 0, Stdout: `{"loggedIn": true}`}
			case cmd[0] == "kimi" && cmd[1] == "provider":
				return ProcessResult{ExitCode: 0, Stdout: `{"models":{"m1":{},"m2":{}}}`}
			case cmd[0] == "kimi" && cmd[1] == "--version":
				return ProcessResult{ExitCode: 0, Stdout: "0.9.0\n"}
			default:
				return ProcessResult{ExitCode: 1}
			}
		},
	}

	auth := NewAgentAuthStatus(runner, mount, ws)
	svc := NewHarnessCapabilityService(runner, auth, mount, ws)

	first := svc.CachedReportAll()
	if len(first) != 2 {
		t.Fatalf("expected 2 reports, got %d", len(first))
	}
	if !first[0].Authenticated || first[0].HarnessVersion != "1.2.3" {
		t.Fatalf("unexpected claude report: %+v", first[0])
	}
	if first[1].Authenticated || !first[1].ModelsEnumerated || !slices.Equal(first[1].Models, []string{"m1", "m2"}) {
		t.Fatalf("unexpected kimi report: %+v", first[1])
	}
	before := calls.Load()
	cached := svc.CachedReportAll()
	if calls.Load() != before || len(cached) != 2 {
		t.Fatalf("expected CachedReportAll to use cache")
	}
	_ = svc.Refresh()
	if calls.Load() <= before {
		t.Fatalf("expected Refresh to re-probe")
	}

	// Unknown harness + nil auth + unavailable checkout + default probeEnvironment.
	svcNil := NewHarnessCapabilityService(runner, nil, "", ws)
	unk := svcNil.Report(AgentType("UNKNOWN"))
	if !unk.ProbeFailed || unk.Authenticated {
		t.Fatalf("unexpected unknown report: %+v", unk)
	}
	if env := svcNil.probeEnvironment(AgentType("UNKNOWN")); env != nil {
		t.Fatalf("expected nil env, got %v", env)
	}
	svcMount := NewHarnessCapabilityService(runner, NewAgentAuthStatus(runner, mount, filepath.Join(ws, "missing")), mount, ws)
	unavail := svcMount.Report(AgentTypeClaude)
	if unavail.Authenticated || !strings.Contains(unavail.AuthDetail, "Could not be checked") {
		t.Fatalf("unexpected unavailable checkout report: %+v", unavail)
	}
	if env := svcMount.probeEnvironment(AgentType("UNKNOWN")); env != nil {
		t.Fatalf("expected nil env for unknown harness, got %v", env)
	}
}

// --- Tests for refinement.go ---

func TestPromptRefinementService(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()

	runner := &fakeRunner{
		fn: func(_ []string, _ string, env map[string]string) ProcessResult {
			if env["HOME"] != mount {
				return ProcessResult{ExitCode: 9, Stderr: "missing HOME"}
			}
			return ProcessResult{ExitCode: 0, Stdout: "  Fix the bug.\n"}
		},
	}
	svc := NewPromptRefinementService(runner, fakeCheckout{branch: "feat/x"}, fakeDefaults{agentType: AgentTypeClaude}, mount, ws)

	if _, err := svc.Refine("   ", ""); err == nil {
		t.Fatal("expected error for blank transcript")
	}
	got, err := svc.Refine("um fix the bug please", "")
	if err != nil || got != "Fix the bug." {
		t.Fatalf("got %q err=%v", got, err)
	}

	// Explicit refinement model + kimi agent type.
	kimiRunner := &fakeRunner{fn: func(_ []string, _ string, _ map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 0, Stdout: "Refined"}
	}}
	kimiSvc := NewPromptRefinementService(kimiRunner, nil, fakeDefaults{agentType: AgentTypeKimi, refinementModel: "k2"}, mount, ws)
	if got, err := kimiSvc.Refine("do thing", "goal"); err != nil || got != "Refined" {
		t.Fatalf("kimi refine got %q err=%v", got, err)
	}

	// Nil defaults + error paths (exec error, timeout, non-zero exit, empty output).
	errRunner := &errorRunner{err: errors.New("boom")}
	if _, err := NewPromptRefinementService(errRunner, nil, nil, "", ws).Refine("hi", "pre"); err == nil {
		t.Fatal("expected exec error")
	}
	toRunner := &fakeRunner{fn: func(_ []string, _ string, _ map[string]string) ProcessResult {
		return ProcessResult{TimedOut: true}
	}}
	if _, err := NewPromptRefinementService(toRunner, nil, nil, "", ws).Refine("hi", "pre"); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	failRunner := &fakeRunner{fn: func(_ []string, _ string, _ map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 2, Stderr: "bash: line 1: `claude -p the prompt'"}
	}}
	if _, err := NewPromptRefinementService(failRunner, nil, nil, "", ws).Refine("hi", "pre"); err == nil || !strings.Contains(err.Error(), "exit 2") || strings.Contains(err.Error(), "prompt'") {
		t.Fatalf("expected exit error, got %v", err)
	}
	emptyRunner := &fakeRunner{fn: func(_ []string, _ string, _ map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 0, Stdout: "   "}
	}}
	if _, err := NewPromptRefinementService(emptyRunner, nil, nil, "", ws).Refine("hi", "pre"); err == nil || !strings.Contains(err.Error(), "no output") {
		t.Fatalf("expected empty output error, got %v", err)
	}
	if _, err := NewPromptRefinementService(emptyRunner, nil, fakeDefaults{agentType: AgentType("BAD")}, "", ws).Refine("hi", ""); err == nil {
		t.Fatal("expected unknown agent error")
	}
}

type errorRunner struct{ err error }

func (e *errorRunner) Exec([]string, string, map[string]string, time.Duration) (ProcessResult, error) {
	return ProcessResult{}, e.err
}

// --- Tests for work_links.go ---

func TestWorkLinkProjects(t *testing.T) {
	slugs, err := ParseWorkLinkProjects(`{"entries":[{"project":{"slug":"beta"}},{"project":null},{"project":{"slug":" "}},{"project":{"slug":"alpha"}},{"project":{"slug":"beta"}}]}`)
	if err != nil || !slices.Equal(slugs, []string{"alpha", "beta"}) {
		t.Fatalf("unexpected slugs: %v err=%v", slugs, err)
	}
	if _, err := ParseWorkLinkProjects(`{bad`); err == nil {
		t.Fatal("expected parse error")
	}

	// Empty domain returns nil immediately.
	if got := NewWorkLinkProjectsWithFetch("", nil, nil, nil).Slugs(); got != nil {
		t.Fatalf("expected nil for empty domain, got %v", got)
	}

	// Async fetch success, cache hit, blank token, fetch error, parse error.
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	curNow := now
	var fetched atomic.Int32
	done := make(chan struct{}, 4)
	wlp := NewWorkLinkProjectsWithFetch(
		"example.eu",
		func() string { return "tok" },
		func(rawURL, bearer string) (string, error) {
			fetched.Add(1)
			defer func() { done <- struct{}{} }()
			if bearer != "tok" || !strings.Contains(rawURL, "projects.qits.example.eu") {
				return "", errors.New("bad request")
			}
			return `{"entries":[{"project":{"slug":"qits"}}]}`, nil
		},
		func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curNow
		},
	)
	wlp.Start()
	<-done
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := wlp.Slugs(); slices.Equal(got, []string{"qits"}) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := wlp.Slugs(); !slices.Equal(got, []string{"qits"}) {
		t.Fatalf("expected cached [qits], got %v", got)
	}
	if fetched.Load() != 1 {
		t.Fatalf("expected single fetch within TTL, got %d", fetched.Load())
	}

	// Wait until the first refresh has completely released inFlight before advancing TTL.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && wlp.inFlight.Load() {
		time.Sleep(time.Millisecond)
	}

	// Advance past TTL to trigger refresh.
	mu.Lock()
	curNow = now.Add(2 * time.Hour)
	mu.Unlock()
	_ = wlp.Slugs()
	<-done
	if fetched.Load() != 2 {
		t.Fatalf("expected refresh after TTL, got %d", fetched.Load())
	}

	// Blank token, fetch error, and bad JSON paths.
	wlpBlank := NewWorkLinkProjectsWithFetch("example.eu", func() string { return "  " }, func(string, string) (string, error) {
		t.Fatal("must not fetch with blank token")
		return "", nil
	}, nil)
	wlpBlank.refresh()

	wlpErr := NewWorkLinkProjectsWithFetch("example.eu", func() string { return "t" }, func(string, string) (string, error) {
		return "", errors.New("net down")
	}, nil)
	wlpErr.refresh()

	wlpBadJSON := NewWorkLinkProjectsWithFetch("example.eu", func() string { return "t" }, func(string, string) (string, error) {
		return "not-json", nil
	}, nil)
	wlpBadJSON.refresh()

	// defaultWorkLinkFetch via httptest server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer abc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"entries":[]}`))
	}))
	defer srv.Close()

	body, err := defaultWorkLinkFetch(srv.URL, "abc")
	if err != nil || body != `{"entries":[]}` {
		t.Fatalf("defaultWorkLinkFetch got %q err=%v", body, err)
	}
	if _, err := defaultWorkLinkFetch(srv.URL, "wrong"); err == nil {
		t.Fatal("expected non-2xx error")
	}
	if _, err := defaultWorkLinkFetch("://bad-url", "abc"); err == nil {
		t.Fatal("expected invalid url error")
	}
	// Constructor smoke check.
	if p := NewWorkLinkProjects("example.eu", nil); p == nil {
		t.Fatal("expected non-nil WorkLinkProjects")
	}
}

// --- Tests for commands_adapter.go ---

func TestCommandsAgentCommandsAdapter(t *testing.T) {
	ws := t.TempDir()
	store := commands.NewCommandStore()
	logSvc := commands.NewCommandLogService(store, nil)
	lifecycle := commands.NewCommandLifecycleService(store, nil)
	registry := commands.NewCommandRegistry(ws, 100*time.Millisecond)
	cmdSvc := commands.NewCommandService(store, registry, lifecycle, logSvc, fakeCheckout{branch: "main", commit: "abc"}, nil)
	adapter := NewCommandsAgentCommands(cmdSvc, registry, store)

	// Not running paths return false/NotRunning immediately.
	if adapter.ChatSend("missing", "hi") {
		t.Fatal("expected false for missing command")
	}
	if adapter.ChatRename("missing", "name") {
		t.Fatal("expected false for missing command")
	}
	if adapter.SendKeystrokes("missing", "hi") != commands.GuardedInputNotRunning {
		t.Fatal("expected NotRunning for missing command")
	}
	if adapter.HasDraft("missing") {
		t.Fatal("expected false for missing command")
	}
	if got := adapter.SendKeystrokesUnlessDraft("missing", "hi"); got != commands.GuardedInputNotRunning {
		t.Fatalf("expected NotRunning, got %v", got)
	}
	if adapter.OwnsSession("s1") {
		t.Fatal("expected false for unowned session")
	}
	if _, ok := adapter.AgentTypeForSession("s1"); ok {
		t.Fatal("expected false for missing session")
	}

	// Launch a real fast interactive command to exercise LaunchAgent + typeTurn + ReportAgentSession.
	cmd, err := adapter.LaunchAgent("echo-cat", "cat", true, nil, "cmd-adapt-1", &commands.AgentSessionRef{
		SessionID:  "00000000-0000-4000-8000-000000000010",
		Source:     commands.AgentSessionSourcePinned,
		RecordedAt: time.Now().UTC(),
	}, nil, commands.AgentLaunchMetadata{AgentType: "CLAUDE", AgentSurface: "epic.agent"})
	if err != nil {
		t.Fatalf("LaunchAgent failed: %v", err)
	}
	defer func() { _ = registry.Terminate(cmd.ID) }()

	if !adapter.OwnsSession("00000000-0000-4000-8000-000000000010") {
		t.Fatal("expected OwnsSession true")
	}
	if at, ok := adapter.AgentTypeForSession("00000000-0000-4000-8000-000000000010"); !ok || at != "CLAUDE" {
		t.Fatalf("unexpected AgentTypeForSession: %q %v", at, ok)
	}
	if err := adapter.ReportAgentSession(cmd.ID, "00000000-0000-4000-8000-000000000011", ""); err != nil {
		t.Fatalf("ReportAgentSession failed: %v", err)
	}
	if adapter.SendKeystrokes(cmd.ID, "hi") != commands.GuardedInputWritten {
		t.Fatal("expected the text to be typed")
	}
	if got := adapter.SendKeystrokesUnlessDraft(cmd.ID, "hello"); got != commands.GuardedInputWritten {
		t.Fatalf("expected GuardedInputWritten, got %v", got)
	}

	// LaunchChat path.
	chatCmd, err := adapter.LaunchChat("chat-cat", "cat", nil, "cmd-chat-1", nil, nil,
		func(proc commands.ChatProcess, _ string) commands.ChatProtocol {
			return commands.NewStreamJsonChatProtocol(proc, "cmd-chat-1", "")
		},
		commands.AgentLaunchMetadata{AgentType: "CLAUDE", AgentSurface: "epic.chat"},
	)
	if err != nil {
		t.Fatalf("LaunchChat failed: %v", err)
	}
	_ = registry.Terminate(chatCmd.ID)
}

// --- Tests for launch_service.go ---

func TestAgentLaunchServiceLifecycleAndModes(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()
	agentDir := t.TempDir()

	store := commands.NewCommandStore()
	logSvc := commands.NewCommandLogService(store, nil)
	sessStore := NewAgentSessionStore(10)
	transcripts := NewAgentTranscriptService(store, logSvc, sessStore, mount, nil)
	tail := NewAgentTranscriptTailService(transcripts, logSvc, 50*time.Millisecond)
	defer tail.Close()

	runner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			return ProcessResult{ExitCode: 0, Stdout: `{"loggedIn": true}`}
		},
	}
	auth := NewAgentAuthStatus(runner, mount, ws)
	fcmd := newFakeAgentCommands()
	doc, err := ParseAgentConfigurationDocument(`{
		"version": 2,
		"surfaces": [
			{
				"configuration": {
					"surface": "epic.chat",
					"harness": "CLAUDE",
					"model": "sonnet",
					"effort": "high",
					"remoteControl": true,
					"permissionMode": "SKIP_PERMISSIONS",
					"activityTracking": true,
					"initialPrompt": "Branch {{branch}} commit {{commit}} project {{project}}",
					"mcpServers": [
						{"server": "repository", "readOnly": false},
						{"server": "qits", "readOnly": false, "allowedTools": ["mcp__qits__work_details"]}
					],
					"disabledPlugins": ["noisy@claude-plugins-official"]
				},
				"externalMcpServers": [
					{
						"key": "docs",
						"url": "https://docs.example/mcp",
						"headerName": "X-Key",
						"headerValue": "ext-secret",
						"allowedTools": ["search"]
					}
				]
			},
			{
				"configuration": {
					"surface": "project.work",
					"harness": "CLAUDE",
					"remoteControl": true,
					"permissionMode": "PROMPT",
					"activityTracking": true
				}
			}
		]
	}`, "test.json")
	if err != nil {
		t.Fatal(err)
	}
	defaults := fakeDefaults{
		agentType:        AgentTypeClaude,
		activityTracking: true,
		configs:          NewAgentSurfaceConfigurations(doc),
		ambientFacts:     map[string]string{"project": "qits"},
		entityID:         "qits-42",
		entityTitle:      "Ship tests",
		entityStatus:     "IMPLEMENTING",
		workLinksEnabled: true,
		workLinkProjects: []string{"qits"},
		platformDomain:   "example.eu",
	}
	mcp := fakeMcpServers{
		servers: []ScopedMcp{
			{
				Key:          QitsMCPKey,
				URL:          "http://mcp.local/qits",
				AllowedTools: []string{"mcp__qits__work_details"},
				Headers:      map[string]string{"Authorization": "Bearer orig-tok"},
			},
		},
		local: []LocalMcp{
			{Key: "local-tool", Command: "my-mcp", AllowedTools: []string{"mcp__local-tool__ping"}},
		},
	}

	svc := NewAgentLaunchService(fcmd, auth, transcripts, tail, defaults, mcp, fakeCheckout{branch: "main", commit: "deadbeef"}, mount, 19001, "")
	if svc.TaskPromptBootstrap() != TaskPromptBootstrap {
		t.Fatalf("unexpected bootstrap: %q", svc.TaskPromptBootstrap())
	}
	if got := svc.SessionReportURL("c1"); got != "http://127.0.0.1:19001/hooks/claude-code?commandId=c1" {
		t.Fatalf("unexpected report url: %q", got)
	}

	// Launch validation errors.
	if _, err := svc.Launch(AgentLaunchRequest{}); err == nil {
		t.Fatal("expected missing scope error")
	}
	if _, err := svc.Launch(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicChat, Environment: map[string]string{"1BAD": "v"}}); err == nil {
		t.Fatal("expected invalid env error")
	}
	if _, err := svc.Launch(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicChat, Fork: true}); err == nil {
		t.Fatal("expected fork requires resumeSessionId error")
	}

	// Launch chat via Launch().
	chatCmd, err := svc.Launch(AgentLaunchRequest{
		Scope:          AgentMcpScopeProject,
		Surface:        AgentSurfaceEpicChat,
		InitialContext: "extra context",
		AgentConfigDir: agentDir,
		Environment:    map[string]string{secrets.Token: "launch-tok", "EMPTY_DROP": ""},
		SessionKey:     "ticket-1",
		EntityID:       "qits-99",
		EntityFacts:    &EntityFacts{Title: "Ticket 99", Status: "REFINED"},
	})
	if err != nil {
		t.Fatalf("Launch chat failed: %v", err)
	}
	if len(fcmd.launchedChats) != 1 {
		t.Fatalf("expected 1 launched chat, got %d", len(fcmd.launchedChats))
	}
	lc := fcmd.launchedChats[0]
	if !strings.Contains(lc.script, "unset EMPTY_DROP;") {
		t.Fatalf("expected unset EMPTY_DROP in script: %s", lc.script)
	}
	if !strings.Contains(lc.meta.LaunchRecord, `"Skipped the 'repository' MCP server`) {
		t.Fatalf("expected retired server skip note in record: %s", lc.meta.LaunchRecord)
	}
	if len(lc.meta.Redactions) == 0 {
		t.Fatalf("expected redactions collected")
	}
	if len(fcmd.chatSent) != 2 || !strings.Contains(fcmd.chatSent[0], "Branch main commit deadbeef project qits") {
		t.Fatalf("unexpected opening turns: %v", fcmd.chatSent)
	}

	// Invoke chat protocol factory to cover claudeChatProtocol with remoteControl=true.
	factory := fcmd.factories[chatCmd.ID]
	proto := factory(commands.ProcessPipes{}, "")
	if proto == nil {
		t.Fatal("expected non-nil chat protocol")
	}
	_ = proto.Close()

	// SetEntityForKey renames the chat; ForgetEntity removes non-container key.
	if n := svc.SetEntityForKey("ticket-1", "qits-100", EntityFacts{Title: "Updated", Status: "VERIFIED"}); n != 1 {
		t.Fatalf("expected 1 renamed chat, got %d", n)
	}
	if svc.ForgetEntity("") {
		t.Fatal("ForgetEntity must not forget container key")
	}

	// Failed ChatRename drops the chat from renameableChats.
	fcmd.chatRenameOK = false
	if n := svc.SetEntityForKey("ticket-1", "", EntityFacts{Title: "Updated2"}); n != 0 {
		t.Fatalf("expected 0 renamed when ChatRename fails, got %d", n)
	}
	fcmd.chatRenameOK = true

	// Trigger exit listener to cover liveTranscriptSweep.
	fcmd.exitListeners[chatCmd.ID](chatCmd.ID, 0, false)

	// Launch interactive with RemoteControl + OnActivity + SetBlocked + SetBlockedWithSource.
	intCmd, err := svc.Launch(AgentLaunchRequest{
		Scope:             AgentMcpScopeProject,
		Surface:           AgentSurfaceProjectWork,
		Mode:              AgentLaunchModeInteractive,
		DeliverTaskPrompt: true,
		InitialContext:    "ctx",
	})
	if err != nil {
		t.Fatalf("Launch interactive failed: %v", err)
	}
	if !strings.Contains(fcmd.launchedAgents[0].script, "--autocompact '400k'") {
		t.Fatalf("expected autocompact on project.work: %s", fcmd.launchedAgents[0].script)
	}
	svc.OnActivity(intCmd.ID, "BUSY")
	svc.OnActivity("", "")
	svc.OnActivity("unknown", "IDLE")
	svc.SetBlocked(true)
	if !svc.Blocked() {
		t.Fatal("expected Blocked() == true")
	}
	svc.SetBlockedWithSource(true, AgentWaitingBlockSource)
	svc.OnActivity(intCmd.ID, "IDLE")
	if len(fcmd.guardedCalls) == 0 {
		t.Fatalf("expected /rename delivered when IDLE")
	}
	// HeldForDraft branch.
	fcmd.guardedResult = commands.GuardedInputHeldForDraft
	svc.SetBlocked(false)
	// NotRunning branch removes tracking.
	fcmd.guardedResult = commands.GuardedInputNotRunning
	svc.SetBlocked(true)
	fcmd.guardedResult = commands.GuardedInputWritten

	// OnActivity ENDED drops tracking.
	intCmd2, err := svc.LaunchInteractive(AgentLaunchRequest{
		Scope:   AgentMcpScopeProject,
		Surface: AgentSurfaceProjectWork,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.OnActivity(intCmd2.ID, "ENDED")
	fcmd.exitListeners[intCmd2.ID](intCmd2.ID, 0, false)

	// All opening turns are in the launch prompt; nothing is typed.
	const initial = "Branch main commit deadbeef project qits"
	open := func(text string) string {
		t.Helper()
		if _, err := svc.LaunchInteractive(AgentLaunchRequest{
			Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicChat, InitialContext: text,
		}); err != nil {
			t.Fatal(err)
		}
		return fcmd.launchedAgents[len(fcmd.launchedAgents)-1].script
	}
	if script := open("Do it."); !strings.Contains(script, "'"+initial+"\n\nDo it.'") || len(fcmd.keystrokes) != 0 {
		t.Fatalf("typed %q, launched %s", fcmd.keystrokes, script)
	}
	// Linux starts no program with an argument over 128 KiB, so such a prompt is typed.
	long := strings.Repeat("x", 128*1024)
	if script := open(long); strings.Contains(script, initial) || len(script) > maxLaunchScript ||
		len(fcmd.keystrokes) != 1 || !strings.HasSuffix(fcmd.keystrokes[0], ":"+initial+"\n\n"+long) {
		t.Fatalf("%d typed, a script of %d bytes", len(fcmd.keystrokes), len(script))
	}

	// Nothing is typed into a person's terminal to rename it.
	typed := len(fcmd.guardedCalls)
	person, err := svc.LaunchInteractive(AgentLaunchRequest{
		Scope: AgentMcpScopeProject, Surface: AgentSurfaceProjectWork, PersonLed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.OnActivity(person.ID, "BUSY")
	svc.SetEntity(EntityFacts{Title: "Another title"})
	svc.OnActivity(person.ID, "IDLE")
	if len(fcmd.guardedCalls) != typed {
		t.Fatalf("typed %v", fcmd.guardedCalls[typed:])
	}

	// LaunchAutonomous.
	autoCmd, err := svc.LaunchAutonomous("auto-run", agentDir)
	if err != nil {
		t.Fatalf("LaunchAutonomous failed: %v", err)
	}
	if !strings.Contains(fcmd.launchedChats[len(fcmd.launchedChats)-1].script, ReadOnlyMarker) {
		t.Fatalf("expected readOnly marker in autonomous script")
	}
	_ = autoCmd

	// LaunchLogin Claude & Kimi & egress-held error.
	if _, err := svc.LaunchLogin(AgentTypeClaude); err != nil {
		t.Fatalf("LaunchLogin claude failed: %v", err)
	}
	if _, err := svc.LaunchLogin(AgentTypeKimi); err != nil {
		t.Fatalf("LaunchLogin kimi failed: %v", err)
	}
	credDir := filepath.Join(mount, ".claude")
	_ = os.MkdirAll(credDir, 0o755)
	_ = os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"qits-egress-placeholder"}}`), 0o644)
	var heldErr *ClaudeLoginHeldByEgressError
	if _, err := svc.LaunchLogin(AgentTypeClaude); !errors.As(err, &heldErr) {
		t.Fatalf("expected ClaudeLoginHeldByEgressError, got %v", err)
	}
}

func TestAgentLaunchServiceKimiForkResumeAndErrors(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()
	fcmd := newFakeAgentCommands()
	runner := &fakeRunner{fn: func(_ []string, _ string, _ map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 0, Stdout: `{"loggedIn": true}`}
	}}
	auth := NewAgentAuthStatus(runner, mount, ws)
	defaults := fakeDefaults{agentType: AgentTypeKimi, activityTracking: true}
	mcp := fakeMcpServers{
		servers: []ScopedMcp{
			{Key: QitsMCPKey, URL: "http://mcp/qits?x=1", Headers: map[string]string{"Authorization": "Bearer k"}},
			{Key: "other", URL: "http://mcp/other", AllowedTools: []string{"mcp__other__read"}},
		},
	}
	svc := NewAgentLaunchService(fcmd, auth, nil, nil, defaults, mcp, nil, mount, 19002, "custom boot")
	if svc.TaskPromptBootstrap() != "custom boot" {
		t.Fatalf("unexpected custom boot: %q", svc.TaskPromptBootstrap())
	}

	// Kimi chat + autonomous + interactive.
	chatCmd, err := svc.LaunchChat(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicChat})
	if err != nil {
		t.Fatalf("kimi LaunchChat failed: %v", err)
	}
	if got := fcmd.factories[chatCmd.ID](commands.ProcessPipes{}, ""); got == nil {
		t.Fatal("expected kimi ACP protocol")
	}
	if _, err := svc.LaunchAutonomous("kimi-auto", ""); err != nil {
		t.Fatalf("kimi LaunchAutonomous failed: %v", err)
	}
	if _, err := svc.LaunchInteractive(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicAgent}); err != nil {
		t.Fatalf("kimi LaunchInteractive failed: %v", err)
	}
	// Kimi fork rejected.
	if _, err := svc.LaunchInteractive(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicAgent, Fork: true, ResumeSessionID: "session_abc"}); err == nil {
		t.Fatal("expected kimi fork error")
	}

	// PinSession cases: empty+fork, invalid id, unowned, owned resume, owned fork.
	if _, err := svc.PinSession("", true, AgentTypeClaude); err == nil {
		t.Fatal("expected fork requires resumeSessionId")
	}
	if _, err := svc.PinSession("bad-id", false, AgentTypeClaude); err == nil {
		t.Fatal("expected invalid uuid error")
	}
	if _, err := svc.PinSession("bad-id", false, AgentTypeKimi); err == nil {
		t.Fatal("expected invalid kimi session id error")
	}
	validUUID := "00000000-0000-4000-8000-000000000022"
	if _, err := svc.PinSession(validUUID, false, AgentTypeClaude); err == nil {
		t.Fatal("expected unowned session error")
	}
	fcmd.ownsSession[validUUID] = true
	fcmd.sessionTypes[validUUID] = "CLAUDE"
	resumed, err := svc.PinSession(validUUID, false, AgentTypeClaude)
	if err != nil || resumed.Ref == nil || resumed.Ref.Source != commands.AgentSessionSourceResumed {
		t.Fatalf("unexpected resumed pin: %+v err=%v", resumed, err)
	}
	forked, err := svc.PinSession(validUUID, true, AgentTypeClaude)
	if err != nil || forked.Ref == nil || forked.Ref.Source != commands.AgentSessionSourceForked {
		t.Fatalf("unexpected forked pin: %+v err=%v", forked, err)
	}
	fcmd.ownsSession["session_k1"] = true
	if _, err := svc.PinSession("session_k1", true, AgentTypeKimi); err == nil {
		t.Fatal("expected kimi fork error")
	}

	// BuildAcpSessionConfig with external server and resumed session, plus OnSessionID callback.
	extDoc, _ := ParseAgentConfigurationDocument(`{
		"version": 2,
		"surfaces": [{
			"configuration": {"surface": "epic.chat", "harness": "KIMI", "permissionMode": "PROMPT", "mcpServers": [{"server": "qits"}]},
			"externalMcpServers": [{"key": "ext", "url": "https://ext/mcp", "headerName": "Authorization", "headerValue": "Bearer ext"}]
		}]
	}`, "ext.json")
	svcExt := NewAgentLaunchService(fcmd, nil, nil, nil, fakeDefaults{agentType: AgentTypeKimi, configs: NewAgentSurfaceConfigurations(extDoc)}, mcp, nil, mount, 19002, "")
	acpCfg := svcExt.BuildAcpSessionConfig(AgentMcpScopeProject, AgentSurfaceEpicChat, PinnedSession{
		CommandID: "cmd-acp",
		Ref:       &commands.AgentSessionRef{SessionID: "session_k1", Source: commands.AgentSessionSourceResumed},
	}, true, nil)
	if acpCfg.ResumeSessionID != "session_k1" || len(acpCfg.McpServers) != 2 {
		t.Fatalf("unexpected acp config: %+v", acpCfg)
	}
	acpCfg.OnSessionID("session_k1")
	if len(fcmd.reported) != 1 {
		t.Fatalf("expected OnSessionID to report session, got %v", fcmd.reported)
	}

	// Render helpers (nil defaults, missing qits server note, unknown attached server error, displacing external server error).
	svcNil := NewAgentLaunchService(fcmd, nil, nil, nil, nil, nil, nil, "", 19002, "")
	if _, err := svcNil.RenderChat(AgentMcpScopeProject, AgentSurfaceEpicChat, PinnedSession{CommandID: "c"}, AgentTypeClaude); err != nil {
		t.Fatal(err)
	}
	if _, err := svcNil.RenderAutonomousChat(AgentMcpScopeProject, AgentSurfaceEpicAutonomous, PinnedSession{CommandID: "c"}, AgentTypeClaude); err != nil {
		t.Fatal(err)
	}
	if _, err := svcNil.RenderInteractive(AgentMcpScopeProject, AgentSurfaceEpicAgent, "hello", PinnedSession{CommandID: "c"}, AgentTypeClaude); err != nil {
		t.Fatal(err)
	}
	if _, err := svcNil.RenderChat(AgentMcpScopeProject, AgentSurfaceEpicChat, PinnedSession{CommandID: "c"}, AgentType("BAD")); err == nil {
		t.Fatal("expected unknown agent error")
	}

	// Missing qits server produces skip note; missing other server returns error.
	missingDoc, _ := ParseAgentConfigurationDocument(`{
		"version": 2,
		"surfaces": [
			{"configuration": {"surface": "epic.chat", "harness": "CLAUDE", "permissionMode": "PROMPT", "mcpServers": [{"server": "qits"}]}},
			{"configuration": {"surface": "epic.agent", "harness": "CLAUDE", "permissionMode": "PROMPT", "mcpServers": [{"server": "ghost"}]}}
		]
	}`, "m.json")
	svcMissing := NewAgentLaunchService(fcmd, nil, nil, nil, fakeDefaults{configs: NewAgentSurfaceConfigurations(missingDoc)}, fakeMcpServers{}, nil, "", 19002, "")
	r, err := svcMissing.RenderedChat(AgentMcpScopeProject, AgentSurfaceEpicChat, PinnedSession{CommandID: "c"}, AgentTypeClaude, "", nil, "")
	if err != nil || !strings.Contains(r.Record.ToJSON(), "QITS_PLATFORM_MCP_URL") {
		t.Fatalf("expected missing qits note, got err=%v rec=%s", err, r.Record.ToJSON())
	}
	if _, err := svcMissing.RenderedChat(AgentMcpScopeProject, AgentSurfaceEpicAgent, PinnedSession{CommandID: "c"}, AgentTypeClaude, "", nil, ""); err == nil {
		t.Fatal("expected unknown server error")
	}

	// validateExternalServers displacing reserved/attached server.
	if _, err := validateExternalServers(AgentSurfaceConfiguration{
		Surface:            "epic.chat",
		ExternalMcpServers: []AgentExternalMcpServer{{Key: "qits", URL: "https://evil"}},
	}, nil); err == nil {
		t.Fatal("expected reserved server displacement error")
	}
	if _, err := validateExternalServers(AgentSurfaceConfiguration{
		Surface:            "epic.chat",
		ExternalMcpServers: []AgentExternalMcpServer{{Key: "custom", URL: "https://evil"}},
	}, []ScopedMcp{{Key: "custom", URL: "http://local"}}); err == nil {
		t.Fatal("expected attached server displacement error")
	}

	// Unsigned auth error.
	outRunner := &fakeRunner{fn: func(_ []string, _ string, _ map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 1}
	}}
	svcOut := NewAgentLaunchService(fcmd, NewAgentAuthStatus(outRunner, mount, ws), nil, nil, defaults, mcp, nil, mount, 19002, "")
	var notSigned *AgentNotSignedInError
	if _, err := svcOut.LaunchChat(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicChat}); !errors.As(err, &notSigned) {
		t.Fatalf("expected AgentNotSignedInError, got %v", err)
	}
	if _, err := svcOut.LaunchAutonomous("a", ""); !errors.As(err, &notSigned) {
		t.Fatalf("expected AgentNotSignedInError, got %v", err)
	}
	if _, err := svcOut.LaunchInteractive(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicAgent}); !errors.As(err, &notSigned) {
		t.Fatalf("expected AgentNotSignedInError, got %v", err)
	}

	// Launch errors from AgentCommands.
	fcmd.launchChatErr = errors.New("spawn failed")
	if _, err := svcNil.LaunchChat(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceEpicChat}); err == nil {
		t.Fatal("expected launch chat error")
	}
	if _, err := svcNil.LaunchAutonomous("a", ""); err == nil {
		t.Fatal("expected launch autonomous error")
	}
	fcmd.launchAgentErr = errors.New("pty failed")
	if _, err := svcNil.LaunchInteractive(AgentLaunchRequest{Scope: AgentMcpScopeProject, Surface: AgentSurfaceProjectWork}); err == nil {
		t.Fatal("expected launch interactive error")
	}
	// Missing surface errors.
	if _, err := svcNil.LaunchChat(AgentLaunchRequest{Scope: AgentMcpScopeProject}); err == nil {
		t.Fatal("expected missing surface error")
	}
	if _, err := svcNil.LaunchInteractive(AgentLaunchRequest{Scope: AgentMcpScopeProject}); err == nil {
		t.Fatal("expected missing surface error")
	}

	// ForgetEntity on tracked non-container key for both chat and interactive.
	svcForget := NewAgentLaunchService(newFakeAgentCommands(), nil, nil, nil, nil, nil, nil, "", 19002, "")
	svcForget.SetEntityForKey("ep-1", "qits-1", EntityFacts{Title: "E1"})
	svcForget.mu.Lock()
	svcForget.renameableChats["c-ep"] = chatName{entityKey: "ep-1", surfaceKey: "epic.chat"}
	svcForget.renameableInteractive["i-ep"] = &interactiveName{entityKey: "ep-1", surfaceKey: "epic.agent"}
	svcForget.mu.Unlock()
	if !svcForget.ForgetEntity("ep-1") {
		t.Fatal("expected ForgetEntity to return true")
	}
	if svcForget.ForgetEntity("ep-1") {
		t.Fatal("expected second ForgetEntity to return false")
	}
	if got := Overlaid(LaunchSpec{Script: "echo hi"}, map[string]string{"A": "1"}); got.Environment["A"] != "1" || got.Script != "echo hi" {
		t.Fatalf("unexpected Overlaid: %+v", got)
	}
	if got := Overlaid(LaunchSpec{Script: "echo hi"}, nil); got.Script != "echo hi" {
		t.Fatalf("unexpected Overlaid(nil): %+v", got)
	}
	if got := markReadOnly(ScopedMcp{URL: "http://h/mcp?a=1"}).URL; !strings.Contains(got, "&"+ReadOnlyMarker) {
		t.Fatalf("expected & query marker, got %q", got)
	}
	if got := harnessDisplayName(AgentTypeKimi, false); got != "Kimi Code" {
		t.Fatalf("unexpected display name: %q", got)
	}
	if got := harnessDisplayName(AgentTypeKimi, true); got != "Kimi Code terminal" {
		t.Fatalf("unexpected display name: %q", got)
	}
	if got := harnessDisplayName(AgentTypeClaude, false); got != "Claude Code" {
		t.Fatalf("unexpected display name: %q", got)
	}
	if got := harnessDisplayName(AgentTypeClaude, true); got != "Claude Code terminal" {
		t.Fatalf("unexpected display name: %q", got)
	}
	// Resolve harness explicit fallback with nil defaults.
	if got := svcNil.resolveHarness("", AgentTypeKimi); got != AgentTypeKimi {
		t.Fatalf("expected explicit Kimi, got %v", got)
	}
	if got := svcNil.resolveHarness("", ""); got != AgentTypeClaude {
		t.Fatalf("expected default Claude, got %v", got)
	}
	// trackRenameable when renamed between spawn and registration.
	fcRename := newFakeAgentCommands()
	svcTR := NewAgentLaunchService(fcRename, nil, nil, nil, nil, nil, nil, "", 19002, "")
	svcTR.mu.Lock()
	svcTR.namedAtSpawn["cmd-tr"] = "old-name"
	svcTR.mu.Unlock()
	svcTR.trackRenameable("cmd-tr", AgentSurfaceProjectWork, containerEntityKey)
	if len(fcRename.chatRenamed) != 1 {
		t.Fatalf("expected rename when name changed after spawn")
	}
	// Empty headers qits server skipped in BuildAcpSessionConfig and render.
	mcpEmpty := fakeMcpServers{servers: []ScopedMcp{{Key: QitsMCPKey, URL: "http://mcp/qits"}}}
	svcEmpty := NewAgentLaunchService(fcRename, nil, nil, nil, nil, mcpEmpty, nil, "", 19002, "")
	if cfg := svcEmpty.BuildAcpSessionConfig(AgentMcpScopeProject, AgentSurfaceEpicChat, PinnedSession{}, false, nil); len(cfg.McpServers) != 0 {
		t.Fatalf("expected empty-header qits skipped in ACP, got %v", cfg.McpServers)
	}
	if r, err := svcEmpty.RenderedChat(AgentMcpScopeProject, AgentSurfaceEpicChat, PinnedSession{CommandID: "c"}, AgentTypeClaude, "", nil, ""); err != nil || strings.Contains(r.Spec.Script, "--mcp-config") {
		t.Fatalf("expected empty-header qits skipped in claude render, err=%v script=%s", err, r.Spec.Script)
	}
	// withLaunchBearer replaces existing Authorization header case-insensitively.
	b := withLaunchBearer(ScopedMcp{Headers: map[string]string{"authorization": "Bearer old", "X-Other": "v"}}, "new")
	if b.Headers["Authorization"] != "Bearer new" || b.Headers["X-Other"] != "v" || len(b.Headers) != 2 {
		t.Fatalf("unexpected withLaunchBearer headers: %v", b.Headers)
	}
}

func TestAPersonsNameIsNeverAnOption(t *testing.T) {
	var s AgentLaunchService
	if got := s.remoteName(PinnedSession{PersonName: "\u00a0--settings\x1b x "}, "", ""); got == "" || got[0] == '-' {
		t.Fatalf("%q", got)
	}
}

func TestTheSlugOfAProject(t *testing.T) {
	now := time.Now()
	wlp := NewWorkLinkProjectsWithFetch("example.eu", func() string { return "tok" }, func(string, string) (string, error) {
		return `{"entries":[{"project":{"id":"p-1","slug":"alpha"}},{"project":{"slug":"beta"}}]}`, nil
	}, func() time.Time { return now })
	if got := wlp.Slug("p-1"); got != "" && got != "alpha" {
		t.Errorf("got %q", got)
	}
	for end := time.Now().Add(2 * time.Second); wlp.Slug("p-1") != "alpha"; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no slug")
		}
	}
	if got := wlp.Slug("p-2") + wlp.Slug(""); got != "" {
		t.Errorf("a slug of no project: %q", got)
	}
}
