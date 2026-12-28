package workspacemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestCovMiscWorkspaceDescriber(t *testing.T) {
	// ParseWorkspaceInfo with initial, normal, dirty, branch/parent set/unset.
	info := ParseWorkspaceInfo("ws-1", "repo-1", "main", "parent-1", "# branch.oid (initial)\n# branch.head main\n")
	if V(info.Head) != "" || info.Dirty || V(info.Branch) != "main" || V(info.Parent) != "parent-1" {
		t.Fatalf("unexpected initial info: %+v", info)
	}
	info2 := ParseWorkspaceInfo("ws-2", "repo-2", "", "", "# branch.oid abc123\n1 .M N... 100644 100644 100644 h h a.txt\n")
	if V(info2.Head) != "abc123" || !info2.Dirty || info2.Branch != nil || info2.Parent != nil {
		t.Fatalf("unexpected dirty info: %+v", info2)
	}

	// DescribeWorkspaceDir on non-existent dir returns blank head, clean.
	missing := DescribeWorkspaceDir(filepath.Join(t.TempDir(), "missing"), "ws", "repo", "", "")
	if V(missing.Head) != "" || missing.Dirty {
		t.Fatalf("unexpected missing dir info: %+v", missing)
	}

	// DescribeWorkspaceDir on a real git repo.
	dir := t.TempDir()
	mustGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", "f.txt")
	mustGit(t, dir, "commit", "-m", "init")
	head := mustGit(t, dir, "rev-parse", "HEAD")

	clean := DescribeWorkspaceDir(dir, "ws", "repo", "main", "")
	if V(clean.Head) != head || clean.Dirty {
		t.Fatalf("unexpected clean info: %+v (want head=%s)", clean, head)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("mod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirty := DescribeWorkspaceDir(dir, "ws", "repo", "main", "")
	if V(dirty.Head) != head || !dirty.Dirty {
		t.Fatalf("unexpected dirty info: %+v", dirty)
	}

	// DescribeWorkspace default wrapper (won't fail whether /workspace/base exists or not).
	_ = DescribeWorkspace("ws", "repo", "", "")
}

func TestCovMiscQitsConfig(t *testing.T) {
	// ConfigError unwrap.
	cause := errors.New("root")
	ce := &ConfigError{Message: "bad", Cause: cause}
	if ce.Error() != "bad" || !errors.Is(ce, cause) {
		t.Fatalf("unexpected ConfigError: %v", ce)
	}

	// Blank and null YAML.
	if cfg, err := ParseConfig("   \n"); err != nil || len(cfg.Actions) != 0 {
		t.Fatalf("blank config failed: %+v %v", cfg, err)
	}
	if cfg, err := ParseConfig("null"); err != nil || len(cfg.Actions) != 0 {
		t.Fatalf("null config failed: %+v %v", cfg, err)
	}

	// Invalid YAML and non-map root and bad versions.
	if _, err := ParseConfig(":\n  - ["); err == nil {
		t.Fatal("expected invalid yaml error")
	}
	if _, err := ParseConfig("- item"); err == nil {
		t.Fatal("expected non-mapping root error")
	}
	for _, bad := range []string{"version: 2", "version: '1'", "other: 1"} {
		if _, err := ParseConfig(bad); err == nil {
			t.Fatalf("expected version error for %q", bad)
		}
	}

	// Numeric version variants.
	for _, v := range []any{int(1), int64(1), uint64(1), float64(1.0)} {
		if !yamlIsVersionOne(v) {
			t.Fatalf("expected yamlIsVersionOne(%T %v) = true", v, v)
		}
	}
	if yamlIsVersionOne("1") {
		t.Fatal("string 1 should not be version one")
	}

	// Full valid config including agent, repository, frameworks, actions, bootstrap.
	fullYAML := `
version: 1
repository:
  main-branch: develop
  archetype: go-service
frameworks:
  - kind: go
    root: .
actions:
  - id: build-id
    name: Build
    description: builds it
    execute: go build ./...
    check: true
    interactive: true
    environment:
      FOO: bar
      EMPTY:
      NUM: 42
      PI: 3.14
      FLAG: true
bootstrap:
  - id: boot-id
    name: Boot
    description: boots
    execute: echo hi
    environment:
      K: v
agent:
  default-type: claude
  activity-tracking: true
  refinement-model: sonnet
`
	cfg, err := ParseConfig(fullYAML)
	if err != nil {
		t.Fatalf("ParseConfig full failed: %v", err)
	}
	js := ConfigToJSON(cfg)
	if !strings.Contains(js, "GO_SERVICE") || !strings.Contains(js, "build-id") || !strings.Contains(js, "boot-id") || strings.Contains(js, "sonnet") {
		t.Fatalf("unexpected ConfigToJSON: %s", js)
	}
	// ConfigToJSON with empty IDs and nil env maps.
	js2 := ConfigToJSON(DaemonQitsConfig{
		Frameworks: []FrameworkDecl{{Kind: "java"}},
		Actions:    []ActionDecl{{Name: "Run"}},
		Bootstrap:  []BootstrapDecl{{Name: "Init"}},
	})
	if !strings.Contains(js2, `"id":"Run"`) || !strings.Contains(js2, `"id":"Init"`) {
		t.Fatalf("unexpected ConfigToJSON fallback ids: %s", js2)
	}

	// Error paths across all sections.
	badConfigs := []string{
		"version: 1\nrepository: bad",
		"version: 1\nframeworks: bad",
		"version: 1\nframeworks:\n  - bad",
		"version: 1\nframeworks:\n  - root: .",
		"version: 1\nactions: bad",
		"version: 1\nactions:\n  - bad",
		"version: 1\nactions:\n  - id: a",
		"version: 1\nactions:\n  - name: a\n    interactive: 'yes'",
		"version: 1\nactions:\n  - name: a\n    environment: bad",
		"version: 1\nbootstrap: bad",
		"version: 1\nbootstrap:\n  - bad",
		"version: 1\nbootstrap:\n  - id: b",
		"version: 1\nbootstrap:\n  - name: b\n    environment: bad",
		"version: 1\nagent: bad",
		"version: 1\nagent:\n  activity-tracking: 'yes'",
	}
	for _, y := range badConfigs {
		if _, err := ParseConfig(y); err == nil {
			t.Fatalf("expected error for %q", y)
		}
	}

	// yamlAsMap map[any]any, yamlScalarString variants, yamlTypeOf(nil), yamlEnumOf(nil).
	if m, err := yamlAsMap(map[any]any{1: "a"}, "test"); err != nil || m["1"] != "a" {
		t.Fatalf("yamlAsMap(map[any]any) = %+v %v", m, err)
	}
	if yamlScalarString(int64(5)) != "5" || yamlScalarString(uint64(6)) != "6" || yamlScalarString(struct{}{}) != "{}" {
		t.Fatal("yamlScalarString mismatch")
	}
	if yamlTypeOf(nil) != "null" || yamlEnumOf(nil) != nil {
		t.Fatal("yamlTypeOf/yamlEnumOf nil mismatch")
	}
	if v := yamlStr(map[string]any{"k": "   "}, "k"); v != nil {
		t.Fatal("blank yamlStr should be nil")
	}

	// ReadConfigFiles / ReadConfigFile fallback & error.
	dir := t.TempDir()
	primary := filepath.Join(dir, "primary.yml")
	legacy := filepath.Join(dir, "legacy.yml")
	_ = os.WriteFile(legacy, []byte("version: 1\nactions:\n  - name: leg\n"), 0o644)
	if st := ReadConfigFiles(primary, legacy); st.Warning != nil || len(st.Config.Actions) != 1 {
		t.Fatalf("expected legacy fallback ok, got %+v", st)
	}
	_ = os.WriteFile(primary, []byte("version: 99\n"), 0o644)
	if st := ReadConfigFiles(primary, legacy); st.Warning == nil {
		t.Fatal("expected warning for bad primary config")
	}
	// Missing both.
	if st := ReadConfigFile(filepath.Join(dir, "nope.yml")); st.Warning != nil || len(st.Config.Actions) != 0 {
		t.Fatalf("expected empty clean state for missing file, got %+v", st)
	}
	// Unreadable file (chmod 000 skipped if root).
	unreadable := filepath.Join(dir, "unreadable.yml")
	_ = os.WriteFile(unreadable, []byte("version: 1"), 0o000)
	if os.Geteuid() != 0 {
		if st := ReadConfigFile(unreadable); st.Warning == nil {
			t.Fatal("expected warning for unreadable file")
		}
	}
	_ = os.Chmod(unreadable, 0o644)

	// ConfigHolder keeps last good config on degraded reload + WatchSIGHUP.
	calls := 0
	holder := NewConfigHolder(func() ConfigState {
		calls++
		if calls == 1 {
			return ConfigState{Config: cfg, ConfigJSON: js}
		}
		w := "reload failed"
		return ConfigState{Config: EmptyConfig(), ConfigJSON: EmptyConfigJSON(), Warning: &w}
	})
	holder.SetLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	holder.SetLogger(nil)
	s1 := holder.Reload()
	if s1.Warning != nil || len(holder.Config().Actions) != 1 {
		t.Fatalf("first reload failed: %+v", s1)
	}
	s2 := holder.Reload()
	if s2.Warning == nil || len(s2.Config.Actions) != 1 {
		t.Fatalf("second reload should keep good config with warning: %+v", s2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	holder.WatchSIGHUP(ctx)
	_ = syscall.Kill(syscall.Getpid(), syscall.SIGHUP)
	time.Sleep(30 * time.Millisecond)
	cancel()

	// NewCheckoutConfigHolder constructor smoke test.
	ch := NewCheckoutConfigHolder()
	_ = ch.State()
	_ = ReadConfig()
}

func TestCovMiscTranscriptShipperEdges(t *testing.T) {
	root := t.TempDir()
	now := int64(1000)
	var chunks []TranscriptChunk
	allowSend := true
	ts := NewTranscriptShipperWithLimits(
		func(c TranscriptChunk) bool {
			if !allowSend {
				return false
			}
			chunks = append(chunks, c)
			return true
		},
		func() int64 { return now },
		[]string{root},
		2, // clamped to 4
		1024,
	)
	ts.SetLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	ts.SetLogger(nil)

	// Nil defaults constructor.
	def := NewTranscriptShipper(nil, nil, []string{root})
	def.Poll()

	// Invalid session id / path outside root / relative path / non-jsonl.
	if ts.Observe(AgentActivity{SessionID: S("bad/id")}) {
		t.Fatal("invalid session id should return false")
	}
	if ts.Observe(AgentActivity{SessionID: S("s1"), TranscriptPath: S("rel.jsonl")}) {
		t.Fatal("relative path should be ignored")
	}
	if ts.Observe(AgentActivity{SessionID: S("s1"), TranscriptPath: S(filepath.Join(root, "x.txt"))}) {
		t.Fatal("non-jsonl should be ignored")
	}
	if ts.Observe(AgentActivity{SessionID: S("s1"), TranscriptPath: S(filepath.Join(t.TempDir(), "outside.jsonl"))}) {
		t.Fatal("outside root should be ignored")
	}

	// Valid main transcript with invalid UTF-8 and long line split across maxChunkBytes.
	mainPath := filepath.Join(root, "proj", "s1.jsonl")
	_ = os.MkdirAll(filepath.Dir(mainPath), 0o755)
	_ = os.WriteFile(mainPath, append([]byte("abcdefg"), 0xff, '\n'), 0o644)

	ts.Observe(AgentActivity{
		SessionID:      S("s1"),
		CommandID:      S("cmd-1"),
		AgentID:        S("agent-1"),
		TranscriptPath: S(mainPath),
		State:          S(StateBusy),
	})
	if ts.SessionCount() != 1 {
		t.Fatalf("expected 1 session, got %d", ts.SessionCount())
	}

	// Add a sidechain file and a symlink (ignored).
	subDir := filepath.Join(root, "proj", "s1", TranscriptSubagents)
	_ = os.MkdirAll(subDir, 0o755)
	subFile := filepath.Join(subDir, "agent-sub1.jsonl")
	_ = os.WriteFile(subFile, []byte("subline\n"), 0o644)
	_ = os.WriteFile(filepath.Join(subDir, "ignore.txt"), []byte("x\n"), 0o644)
	_ = os.Symlink(subFile, filepath.Join(subDir, "agent-link.jsonl"))

	// Resync unknown session / missing file / stale / clamp past EOF / valid.
	ts.Resync(TranscriptResync{SessionID: S("unknown"), File: S(TranscriptMain), Size: 1})
	ts.Resync(TranscriptResync{SessionID: S("s1"), File: S(TranscriptSubagents + "/agent-missing.jsonl"), Size: 1})
	ts.Resync(TranscriptResync{SessionID: S("s1"), File: S(TranscriptMain), Size: 99999})
	ts.Resync(TranscriptResync{SessionID: S("s1"), File: S(TranscriptMain), Size: 0})
	ts.Resync(TranscriptResync{SessionID: S("s1"), File: S(TranscriptMain), Size: 0}) // less than before: doubted
	ts.TakeAnswers()

	// Connected forgets what is in doubt.
	ts.Connected()

	// Poll when send returns false stops early.
	allowSend = false
	ts.Poll()
	if len(chunks) != 0 {
		t.Fatal("expected 0 chunks when send returns false")
	}

	// Poll with send enabled ships split line + invalid UTF-8 replacement + sidechain.
	allowSend = true
	ts.Poll()
	ts.Resync(TranscriptResync{SessionID: S("s1"), File: S(TranscriptMain), Size: 0})
	chunks = nil
	ts.Poll()
	if len(chunks) == 0 {
		t.Fatal("expected shipped chunks")
	}

	// Shrunk transcript logs warning once and waits.
	_ = os.Truncate(mainPath, 1)
	ts.Poll()
	ts.Poll()

	// Transcript moved restarts from 0.
	mainPath2 := filepath.Join(root, "proj", "s1-moved.jsonl")
	_ = os.WriteFile(mainPath2, []byte("new\n"), 0o644)
	ts.Observe(AgentActivity{SessionID: S("s1"), CommandID: S("cmd-1"), TranscriptPath: S(mainPath2), State: S(StateBusy)})

	// CommandEnded with empty string is no-op; with cmd-1 marks ended.
	ts.CommandEnded("")
	ts.CommandEnded("cmd-1")
	// Advance past TranscriptEndedRetention with undrained bytes -> warns and evicts.
	_ = os.WriteFile(mainPath2, []byte("unshipped\n"), 0o644)
	now += TranscriptEndedRetention.Milliseconds() + 1000
	ts.Poll()
	if ts.SessionCount() != 0 {
		t.Fatalf("expected evicted session, got %d", ts.SessionCount())
	}

	// transcriptSizeOf missing returns 0.
	if got := transcriptSizeOf(filepath.Join(root, "nope")); got != 0 {
		t.Fatalf("expected size 0, got %d", got)
	}
	// nextSlice on missing file returns error.
	if _, err := ts.nextSlice(filepath.Join(root, "nope"), 0, 10); err == nil {
		t.Fatal("expected error for missing file")
	}
	// hasNewlineFrom with large block without newline returns false.
	noNL := filepath.Join(root, "nonl.jsonl")
	_ = os.WriteFile(noNL, []byte("no-newline-here"), 0o644)
	if f, err := os.Open(noNL); err == nil {
		if hasNewlineFrom(f, 0, 15) {
			_ = f.Close()
			t.Fatal("expected hasNewlineFrom=false")
		}
		_ = f.Close()
	}
}

func TestCovMiscHookWebhookEdges(t *testing.T) {
	var sendMu sync.Mutex
	var sent []AgentActivity
	var forwarded []string
	var panicOnce = true
	h := NewHookWebhook(HookWebhookOptions{
		Port:                 0, // default overwritten by Start with free port? Use negative? Actually pass 0 gets DefaultHooksPort; skip Start if busy or use direct HandleRaw.
		BackgroundShellGrace: 25 * time.Millisecond,
		BackgroundWorkGrace:  25 * time.Millisecond,
		StoppedByDaemon:      func(id string) bool { return id == "cmd-daemon" },
		Send: func(m Message) {
			if a, ok := m.(AgentActivity); ok {
				sendMu.Lock()
				sent = append(sent, a)
				sendMu.Unlock()
			}
		},
		OnActivity: func(commandID, state string) {
			sendMu.Lock()
			doPanic := panicOnce
			if doPanic {
				panicOnce = false
			}
			sendMu.Unlock()
			if doPanic {
				panic("listener panic")
			}
			sendMu.Lock()
			forwarded = append(forwarded, commandID+":"+state)
			sendMu.Unlock()
		},
	})
	// Port before Start is 0.
	if h.Port() != 0 {
		t.Fatalf("expected port 0 before start, got %d", h.Port())
	}

	// Nil option defaults constructor.
	hDef := NewHookWebhook(HookWebhookOptions{})
	hDef.HandleRaw("c", []byte(`{"hook_event_name":"SessionStart"}`))
	hDef.Close()

	// Undecodable / null JSON / unknown event / blank commandId.
	h.HandleRaw("cmd-1", []byte(`{bad json`))
	h.HandleRaw("cmd-1", []byte(`null`))
	h.Handle("Unknown", nil, "cmd-1")
	h.Handle("SessionStart", nil, "   ")
	h.Killed("  ", EventKilled, 137, "ignored")

	// UserPromptSubmit -> InFlight true; listener panic recovered.
	h.HandleRaw("cmd-1", []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"s1","transcript_path":"/t"}`))
	if !h.InFlight("cmd-1") {
		t.Fatal("expected cmd-1 in flight")
	}
	if h.InFlight("") || h.InFlight("unknown") {
		t.Fatal("empty/unknown should not be in flight")
	}

	// Notification permission_prompt holds subsequent Stop with background shell.
	h.HandleRaw("cmd-1", []byte(`{"hook_event_name":"Notification","notification_type":"permission_prompt"}`))
	h.HandleRaw("cmd-1", []byte(`{"hook_event_name":"Stop","background_tasks":[{"type":"shell"}],"session_crons":[]}`))

	// Non-shell background work (cron) sets BackgroundWorkGrace; wait for grace expiry.
	h.HandleRaw("cmd-2", []byte(`{"hook_event_name":"UserPromptSubmit"}`))
	h.HandleRaw("cmd-2", []byte(`{"hook_event_name":"Stop","background_tasks":[],"session_crons":[{"id":"c1"}]}`))
	time.Sleep(60 * time.Millisecond)

	// Invalid background_tasks item type flips onlyShells to false.
	h.HandleRaw("cmd-3", []byte(`{"hook_event_name":"Stop","background_tasks":["not-an-obj"],"session_crons":[]}`))
	// Non-shell task type flips onlyShells to false.
	h.HandleRaw("cmd-4", []byte(`{"hook_event_name":"Stop","background_tasks":[{"type":"agent"}],"session_crons":[]}`))
	// Stop with empty tasks and crons sets awaitingInput=true.
	h.HandleRaw("cmd-5", []byte(`{"hook_event_name":"Stop","background_tasks":[],"session_crons":[]}`))
	// Stop missing keys yields empty verdict.
	h.HandleRaw("cmd-6", []byte(`{"hook_event_name":"Stop"}`))

	// ReportCurrent replays tracked commands.
	sendMu.Lock()
	before := len(sent)
	sendMu.Unlock()
	h.ReportCurrent()
	sendMu.Lock()
	after := len(sent)
	sendMu.Unlock()
	if after <= before {
		t.Fatal("expected ReportCurrent to replay activities")
	}

	// SessionEnd stopped by daemon -> nil AwaitingInput.
	h.HandleRaw("cmd-daemon", []byte(`{"hook_event_name":"SessionEnd"}`))
	// Killed with prior activity carries session_id & transcript_path.
	h.Killed("cmd-1", EventKilled, 137, "oom")

	// rawJSONArray / rawJSONString / optJSONString edge cases.
	if _, ok := rawJSONArray(map[string]json.RawMessage{"k": json.RawMessage(`"str"`)}, "k"); ok {
		t.Fatal("string should not parse as array")
	}
	if s := rawJSONString(map[string]json.RawMessage{"k": json.RawMessage(`123`)}, "k"); s != "" {
		t.Fatalf("expected empty for non-string, got %q", s)
	}
	if s := optJSONString(map[string]json.RawMessage{"k": json.RawMessage(`123`)}, "k"); s != nil {
		t.Fatalf("expected nil for non-string, got %v", *s)
	}
	if awaitingInputForNotification(map[string]json.RawMessage{"notification_type": json.RawMessage(`"idle_prompt"`)}) != nil {
		t.Fatal("idle_prompt should return nil awaitingInput")
	}
	if awaiting := h.awaitingInputFor("Stop", map[string]json.RawMessage{}, "c"); awaiting != nil {
		t.Fatal("expected nil for Stop without arrays")
	}
	if awaiting := h.awaitingInputFor("Other", map[string]json.RawMessage{}, "c"); awaiting != nil {
		t.Fatal("expected nil for unknown event")
	}
	if awaiting := h.awaitingInputFor("SessionStart", map[string]json.RawMessage{}, "c"); awaiting != nil {
		t.Fatal("expected nil for SessionStart")
	}

	// Close cancels pending timers and blocks further Handle/Killed calls.
	h.HandleRaw("cmd-7", []byte(`{"hook_event_name":"Stop","background_tasks":[{"type":"shell"}],"session_crons":[]}`))
	h.Close()
	h.Handle("SessionStart", nil, "cmd-after")
	h.Killed("cmd-after", EventKilled, 137, "after close")

	// Start/Close on a real ephemeral port via HookWebhook (use free port? DefaultHooksPort may be busy; skip error if port already in use).
	hReal := NewHookWebhook(HookWebhookOptions{Port: 19877})
	if err := hReal.Start(); err == nil {
		if hReal.Port() == 0 {
			t.Fatal("expected non-zero bound port")
		}
		hReal.Close()
	}
}

func TestCovMiscControlSocketDispatch(t *testing.T) {
	var sentMu sync.Mutex
	var sent []Message
	pulled := make(chan string, 1)
	resynced := make(chan TranscriptResync, 1)
	reported := make(chan struct{}, 1)
	shipConnected := make(chan struct{}, 1)
	ran := make(chan RunCommand, 1)

	cs := NewControlSocket(Config{
		URL:                   "ws://127.0.0.1:1/ws",
		Token:                 "tok",
		WorkspaceID:           "ws-1",
		RepoID:                "repo-1",
		HeartbeatIntervalMS:   0,
		ReconnectMaxBackoffMS: 0,
	}, ControlSocketHandlers{
		WorkspaceID:   "ws-1",
		RepoID:        "repo-1",
		BuildVersion:  "1.2.3",
		BuildTime:     "2026-01-01",
		OnPullBranch:  func(b string) { pulled <- b },
		OnResync:      func(r TranscriptResync) { resynced <- r },
		OnReportHooks: func() { reported <- struct{}{} },
		OnShipConnect: func() { shipConnected <- struct{}{} },
		OnRunCommand: func(cmd RunCommand, emit func(Message)) {
			sentMu.Lock()
			sent = append(sent, cmd)
			sentMu.Unlock()
			ran <- cmd
		},
	}, nil)
	defer cs.Close()

	if cs.Connected() {
		t.Fatal("should not be connected")
	}
	if cs.TunnelManager() == nil {
		t.Fatal("expected non-nil TunnelManager")
	}
	if hb := cs.buildHeartbeat(); len(hb) == 0 {
		t.Fatal("expected non-empty heartbeat")
	}
	if cs.SendIfConnected(Ack{}) {
		t.Fatal("SendIfConnected should be false when disconnected")
	}
	// Unencodable message paths.
	cs.Send(TranscriptResync{SessionID: S("bad/id")})
	if cs.SendIfConnected(TranscriptResync{SessionID: S("bad/id")}) {
		t.Fatal("expected false for unencodable message")
	}

	// isStickyFrame classification.
	for _, msg := range []Message{
		Provisioned{WorkspaceID: S("w")},
		ProvisionFailed{WorkspaceID: S("w")},
		AgentBranchPushed{AgentID: S("a")},
		AgentHarnessExit{CommandID: S("c")},
		AgentActivity{CommandID: S("c"), ExitCode: func() *int { v := 137; return &v }()},
	} {
		raw, err := Encode(msg)
		if err != nil || !isStickyFrame(raw) {
			t.Fatalf("expected sticky frame for %T", msg)
		}
	}
	if isStickyFrame([]byte("not-json")) {
		t.Fatal("invalid json should not be sticky")
	}
	if raw, _ := Encode(Ack{}); isStickyFrame(raw) {
		t.Fatal("Ack should not be sticky")
	}

	// onConnect sends hello + log and invokes hooks/ship callbacks.
	var connectedFrames [][]byte
	cs.onConnect(context.Background(), func(b []byte) error {
		connectedFrames = append(connectedFrames, b)
		return nil
	})
	if len(connectedFrames) != 2 {
		t.Fatalf("expected 2 frames on connect, got %d", len(connectedFrames))
	}
	// onConnect send error stops early.
	cs.onConnect(context.Background(), func([]byte) error { return errors.New("write err") })

	// onMessage dispatch for every frame type.
	cs.onMessage([]byte("{bad"))
	for _, m := range []Message{
		Ack{},
		RunCommand{CorrelationID: S("c1"), Argv: []string{"echo", "hi"}},
		Describe{CorrelationID: S("d1")},
		DescribeConfig{CorrelationID: S("dc1")},
		PullBranch{Branch: S("main")},
		OpenStream{Nonce: S("n1"), Path: S("/x"), Target: TargetAPI},
		TranscriptResync{SessionID: S("s1"), File: S(TranscriptMain), Size: 0},
		Hello{WorkspaceID: S("w")}, // unhandled default
	} {
		raw, err := Encode(m)
		if err != nil {
			t.Fatalf("encode %T: %v", m, err)
		}
		cs.onMessage(raw)
	}
	cs.onMessage([]byte(`{"type":"openStream","nonce":"n2","path":"/x","target":"bogus"}`))
	<-ran
	<-resynced
	<-reported
	<-shipConnected
	// Drain sent reference cleanly.
	sentMu.Lock()
	_ = len(sent)
	sentMu.Unlock()
	// PullBranch without handler.
	csNoHandlers := NewControlSocket(Config{URL: "ws://127.0.0.1:1/ws", Token: "t"}, ControlSocketHandlers{}, nil)
	if raw, _ := Encode(PullBranch{Branch: S("main")}); len(raw) > 0 {
		csNoHandlers.onMessage(raw)
	}
	// OpenStream with LocalAPIAddr returning valid addr attempts tunnel open (fails dial, logs warn).
	csLocal := NewControlSocket(Config{URL: "ws://127.0.0.1:1/ws", Token: "t"}, ControlSocketHandlers{
		LocalAPIAddr: func() string { return "127.0.0.1:1" },
		ConfigState:  func() ConfigState { return ConfigState{ConfigJSON: "{}"} },
	}, nil)
	if raw, _ := Encode(OpenStream{Nonce: S("n1"), Path: S("/p"), Target: TargetAPI}); len(raw) > 0 {
		csLocal.onMessage(raw)
	}
	if raw, _ := Encode(DescribeConfig{CorrelationID: S("dc2")}); len(raw) > 0 {
		csLocal.onMessage(raw)
	}
	csLocal.Close()
	csNoHandlers.Close()
	_ = sent
	_ = pulled
	_ = resynced
	_ = reported
	_ = shipConnected
	_ = ran
}

func TestCovMiscAgentKillWatchEdges(t *testing.T) {
	store := commands.NewCommandStore()
	cgDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(cgDir, "memory.events"), []byte("low 0\noom_kill 0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cgDir, "memory.max"), []byte("536870912\n"), 0o644)
	cg := NewCgroupMemory(cgDir)

	var exits []AgentHarnessExit
	var killed []string
	claudeDir := t.TempDir()
	w := NewAgentKillWatch(store, cg,
		func(commandID, hookEvent string, exitCode int, message string) {
			killed = append(killed, commandID+":"+hookEvent)
		},
		func(commandID string) *KillWatchOwner {
			if commandID == "c-remove" {
				return &KillWatchOwner{AgentID: "a1", StoppedBy: "remove"}
			}
			if commandID == "c-yield" {
				return &KillWatchOwner{AgentID: "a2", StoppedBy: "yield"}
			}
			return &KillWatchOwner{AgentID: "a3"}
		},
		func(exit AgentHarnessExit) { exits = append(exits, exit) },
		claudeDir,
	)
	w.SetLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	w.SetLogger(nil)

	// Nil receiver / nil store / nil callbacks safety.
	var nilWatch *AgentKillWatch
	nilWatch.CommandsChanged()
	defWatch := NewAgentKillWatch(store, nil, nil, nil, nil, "")
	defWatch.CommandsChanged()

	now := time.Now().UTC()
	// killWatchLaunchSession validation.
	if killWatchLaunchSession(commands.Command{}) != "" {
		t.Fatal("empty sessions should return empty")
	}
	dotsCmd := commands.Command{}.WithSession(commands.AgentSessionRef{SessionID: "..", Source: apigen.AgentSessionSourcePinned, RecordedAt: now})
	if killWatchLaunchSession(dotsCmd) != "" {
		t.Fatal("all-dots session id should be rejected")
	}
	okCmd := commands.Command{}.WithSession(commands.AgentSessionRef{SessionID: "sess-1", Source: apigen.AgentSessionSourcePinned, RecordedAt: now})
	if got := killWatchLaunchSession(okCmd); got != "sess-1" {
		t.Fatalf("expected sess-1, got %q", got)
	}

	// Add running Claude command, baseline OOM count, then bump OOM count and kill with 137.
	cOom := commands.NewRunningCommand("c-oom", apigen.CommandKindChat, "b", "", "", "a", "echo", false, "CLAUDE", "ticket.dispatch", "", now).
		WithSession(commands.AgentSessionRef{SessionID: "sess-oom", Source: apigen.AgentSessionSourcePinned, RecordedAt: now})
	cRem := commands.NewRunningCommand("c-remove", apigen.CommandKindChat, "b", "", "", "a", "echo", false, "CLAUDE", "ticket.dispatch", "", now)
	cYield := commands.NewRunningCommand("c-yield", apigen.CommandKindChat, "b", "", "", "a", "echo", false, "CLAUDE", "ticket.dispatch", "", now)
	cNonAgent := commands.NewRunningCommand("c-non-agent", apigen.CommandKindChat, "b", "", "", "a", "echo", false, "", "", "", now)

	store.Put(cOom)
	store.Put(cRem)
	store.Put(cYield)
	store.Put(cNonAgent)
	w.CommandsChanged()

	// Write a remote control log showing unarchived session.
	rcLog := codingagents.ResolveRemoteControlLog(claudeDir, codingagents.ContainerCwd, "sess-oom")
	_ = os.MkdirAll(filepath.Dir(rcLog), 0o755)
	_ = os.WriteFile(rcLog, []byte("https://claude.ai/code/session_01abc\n"), 0o644)

	_ = os.WriteFile(filepath.Join(cgDir, "memory.events"), []byte("oom_kill 1\n"), 0o644)
	store.Update("c-oom", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusExited, SIGKILLExit, now)
	})
	store.Update("c-remove", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusExited, 0, now)
	})
	store.Update("c-yield", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusExited, 0, now)
	})
	store.Update("c-non-agent", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusExited, 0, now)
	})
	w.CommandsChanged()
	if len(exits) != 3 || len(killed) != 1 || killed[0] != "c-oom:"+EventOomKilled {
		t.Fatalf("unexpected exits=%+v killed=%+v", exits, killed)
	}

	// Swap store with an empty one to exercise pruning settled/baselines maps.
	w.baselines["gone"] = 0
	w.store = commands.NewCommandStore()
	w.CommandsChanged()

	// A session left open, of a command without an owner.
	var logs bytes.Buffer
	w.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	w.logExit(commands.Command{ID: "cmd-open"}, nil, &codingagents.RemoteControlOutcome{Session: "s", Archive: "failed"})
	if !strings.Contains(logs.String(), "remoteSession=s remoteArchive=failed") {
		t.Fatalf("no warning of the open session: %s", &logs)
	}
}

func TestCovMiscSessionFilesGitExecGuardsHarnessAuthCgroupCodec(t *testing.T) {
	// SessionFiles error paths.
	sf := NewSessionFiles(t.TempDir())
	if _, err := sf.Write("/d", "bad/id", TranscriptMain, 0, "x", true); err == nil {
		t.Fatal("expected invalid session error")
	}
	if _, err := sf.Write("/d", "s1", TranscriptMain, -1, "x", true); err == nil {
		t.Fatal("expected negative offset error")
	}
	sfEmpty := NewSessionFiles("  ")
	if _, err := sfEmpty.Write("/d", "s1", TranscriptMain, 0, "x", true); err == nil {
		t.Fatal("expected missing mount error")
	}
	// Subagent write + OffsetMismatchError + existing target non-overwrite.
	res, err := sf.Write("/d", "s1", TranscriptSubagents+"/agent-1.jsonl", 0, "a\n", false)
	if err != nil || res.Restored || res.Size != 2 {
		t.Fatalf("unexpected subagent stage write: %+v %v", res, err)
	}
	if _, err := sf.Write("/d", "s1", TranscriptSubagents+"/agent-1.jsonl", 99, "b\n", true); err == nil {
		t.Fatal("expected OffsetMismatchError")
	} else if !strings.Contains(err.Error(), "holds 2 bytes") {
		t.Fatalf("unexpected error: %v", err)
	}
	res2, err := sf.Write("/d", "s1", TranscriptSubagents+"/agent-1.jsonl", 2, "b\n", true)
	if err != nil || !res2.Restored || res2.Size != 4 {
		t.Fatalf("unexpected final write: %+v %v", res2, err)
	}
	res3, err := sf.Write("/d", "s1", TranscriptSubagents+"/agent-1.jsonl", 0, "c\n", true)
	if err != nil || res3.Restored || res3.Size != 4 {
		t.Fatalf("existing file must not be overwritten: %+v %v", res3, err)
	}

	// GitExec edge cases: WorkspaceCredential, OnlyEnv(nil), GitRunWithLimit cap, GitRunContext expired/live, killProcessGroup(nil).
	t.Setenv("QITS_TOKEN", "secret-tok")
	if cred := WorkspaceCredential(); cred["QITS_TOKEN"] != "secret-tok" {
		t.Fatalf("expected WorkspaceCredential token, got %v", cred)
	}
	if got := OnlyEnv(nil, []string{"QITS_TOKEN"}); len(got) != 0 {
		t.Fatalf("expected empty map for nil env, got %v", got)
	}
	// Capped output (both over-cap and limit=0).
	outCap := GitRunWithLimit(t.TempDir(), nil, 5*time.Second, 4, "--version")
	if !outCap.OK() || len(outCap.Stdout) != 4 {
		t.Fatalf("expected capped stdout len 4, got %q", outCap.Stdout)
	}
	outUncap := GitRunWithLimit(t.TempDir(), nil, 5*time.Second, 0, "--version")
	if !outUncap.OK() || len(outUncap.Stdout) <= 4 {
		t.Fatalf("expected uncapped stdout, got %q", outUncap.Stdout)
	}
	// GitRunContext with already-expired deadline.
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if out := GitRunContext(expiredCtx, t.TempDir(), nil, "--version"); !out.TimedOut() {
		t.Fatalf("expected timeout on expired ctx, got %+v", out)
	}
	// GitRunContext with future deadline.
	liveCtx, liveCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer liveCancel()
	if out := GitRunContext(liveCtx, t.TempDir(), nil, "--version"); !out.OK() {
		t.Fatalf("expected ok on live ctx, got %+v", out)
	}
	killProcessGroup(nil)
	// GitRun with non-existent command via PATH override.
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	if out := GitRun(t.TempDir(), nil, 2*time.Second, "--version"); out.OK() || out.Exit != 127 {
		t.Fatalf("expected exit 127 when git missing, got %+v", out)
	}
	t.Setenv("PATH", origPath)

	// GitConfigGuard edge cases.
	if got := GitConfigViolationsUnder(filepath.Join(t.TempDir(), "missing")); len(got) != 0 {
		t.Fatalf("expected empty for missing gitdir, got %v", got)
	}
	deepDir := t.TempDir()
	deep := deepDir
	for i := 0; i < 14; i++ {
		deep = filepath.Join(deep, "d")
	}
	_ = os.MkdirAll(deep, 0o755)
	_ = os.WriteFile(filepath.Join(deep, "config"), []byte("[core]\n\tsshCommand = bad\n"), 0o644)
	_ = os.WriteFile(filepath.Join(deepDir, "not-config"), []byte("x"), 0o644)
	if got := GitConfigViolationsUnder(deepDir); len(got) != 0 {
		t.Fatalf("expected depth > 12 skipped, got %v", got)
	}
	if IsForeignPromisor("remote.origin.other", "true") {
		t.Fatal("non-promisor key should return false")
	}
	if got := GitConfigViolations(t.TempDir(), "https://expected"); len(got) != 0 {
		t.Fatalf("expected empty for non-repo, got %v", got)
	}

	// CommitGuard on non-git dir logs warning and returns cleanly.
	InstallCommitGuard(t.TempDir(), "main", t.TempDir(), "wrapper")

	// CgroupMemory edge cases.
	cgBad := t.TempDir()
	_ = os.WriteFile(filepath.Join(cgBad, "memory.events"), []byte("oom_kill notnum\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cgBad, "memory.max"), []byte("notnum\n"), 0o644)
	cm := NewCgroupMemory(cgBad)
	if _, ok := cm.OOMKills(); ok {
		t.Fatal("bad memory.events should return false")
	}
	if _, ok := cm.LimitBytes(); ok {
		t.Fatal("bad memory.max should return false")
	}

	// HarnessAuthOverlay edge cases.
	var nilOverlay *HarnessAuthOverlay
	if got := nilOverlay.Get(); len(got) != 0 {
		t.Fatalf("nil overlay should return empty, got %+v", got)
	}
	nilOverlay.Invalidate()
	emptyOverlay := NewHarnessAuthOverlay(func() []codingagents.HarnessCapabilities { return nil }, nil)
	if got := emptyOverlay.Get(); len(got) != 0 {
		t.Fatalf("empty boot should return empty, got %+v", got)
	}
	ov := NewHarnessAuthOverlayWithClock(
		func() []codingagents.HarnessCapabilities {
			return []codingagents.HarnessCapabilities{{Harness: apigen.AgentType{}}, {Harness: apigen.AgentTypeClaude}}
		},
		nil,
		time.Minute,
		nil,
	)
	got := ov.Get()
	if len(got) != 2 {
		t.Fatalf("expected 2 entries, got %+v", got)
	}
	// Second read hits cache.
	got2 := ov.Get()
	if len(got2) != 2 {
		t.Fatalf("expected 2 cached entries, got %+v", got2)
	}

	// Config LoadConfig with nil getenv.
	cfgNil := LoadConfig(nil)
	if cfgNil.URL != "" {
		t.Fatalf("expected empty URL for nil getenv, got %q", cfgNil.URL)
	}

	// Codec edge cases.
	if _, err := Encode(TranscriptResync{SessionID: S("s1"), File: S(TranscriptMain), Size: -1}); err == nil {
		t.Fatal("expected error encoding negative resync size")
	}
	if _, err := Decode([]byte(`{"type":"openStream","target":"bad"}`)); err == nil {
		t.Fatal("expected error decoding bad openStream target")
	}
	if _, err := Decode([]byte(`{"type":"transcriptResync","sessionId":"s1","file":"transcript","size":-5}`)); err == nil {
		t.Fatal("expected error decoding negative resync size")
	}
	if _, err := Decode([]byte(`{"type":"transcriptResync","sessionId":"s1","file":"transcript","size":"nope"}`)); err == nil {
		t.Fatal("expected error decoding non-numeric resync size")
	}
	if _, err := Decode([]byte(`{"type":"unknownFrame"}`)); err == nil {
		t.Fatal("expected error decoding unknown type")
	}
	if _, err := Decode([]byte(`{"type":"runCommand","argv":"notlist","env":"notmap"}`)); err != nil {
		t.Fatalf("non-list/non-map should degrade gracefully: %v", err)
	}
	// intOf / longOf float overflow & NaN.
	if got := intOf(json.Number("1e30")); got != 2147483647 {
		t.Fatalf("intOf overflow = %d", got)
	}
	if got := intOf(json.Number("-1e30")); got != -2147483648 {
		t.Fatalf("intOf underflow = %d", got)
	}
	if got := intOf(json.Number("notnum")); got != 0 {
		t.Fatalf("intOf bad = %d", got)
	}
	if got := longOf(json.Number("1e30")); got != 9223372036854775807 {
		t.Fatalf("longOf overflow = %d", got)
	}
	if got := longOf(json.Number("-1e30")); got != -9223372036854775808 {
		t.Fatalf("longOf underflow = %d", got)
	}
	if got := longOf(json.Number("notnum")); got != 0 {
		t.Fatalf("longOf bad = %d", got)
	}
	if (jsonFields{"b": json.RawMessage(`"nope"`)}).boolObj("b") != nil {
		t.Fatal("non-bool should return nil")
	}
}
