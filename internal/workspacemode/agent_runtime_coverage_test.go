package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

type covARNoopChatProtocol struct{}

func (covARNoopChatProtocol) Start(_ commands.ChatWire, onEnd func()) {
	go onEnd()
}
func (covARNoopChatProtocol) SendUser(string)    {}
func (covARNoopChatProtocol) Rename(string) bool { return true }
func (covARNoopChatProtocol) Close() error       { return nil }

type covARProcessRunner struct {
	exec func(argv []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error)
}

func (f covARProcessRunner) Exec(argv []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error) {
	if f.exec != nil {
		return f.exec(argv, cwd, env, timeout)
	}
	return codingagents.ProcessResult{ExitCode: 0}, nil
}

type covARFakeAgentCommands struct {
	mu              sync.Mutex
	store           *commands.CommandStore
	launchErr       error
	launchSeq       atomic.Int64
	chatSendOK      bool
	chatRenameOK    bool
	keystrokesOK    bool
	hasDraft        bool
	guarded         commands.GuardedInput
	reportErr       error
	ownsSession     bool
	agentType       string
	agentTypeOK     bool
	lastScript      string
	lastEnv         map[string]string
	lastInteractive bool
	lastChat        bool
	lastCommandID   string
	lastName        string
	lastRename      string
	lastChatText    string
	lastReport      string
	launchKind      apigen.CommandKind
	onLaunch        func(cmd commands.Command)
}

func (f *covARFakeAgentCommands) newCmd(id, name string, kind apigen.CommandKind, agentType string, sess *commands.AgentSessionRef) commands.Command {
	if id == "" {
		id = fmt.Sprintf("cov-ar-cmd-%d", f.launchSeq.Add(1))
	}
	if kind.IsZero() {
		kind = apigen.CommandKindChat
	}
	cmd := commands.Command{
		ID:         id,
		ActionName: name,
		Kind:       kind,
		Status:     apigen.CommandStatusRunning,
		AgentType:  agentType,
		LaunchedAt: time.Now().UTC(),
	}
	if sess != nil {
		cp := *sess
		cmd.AgentSessions = []commands.AgentSessionRef{cp}
	}
	if f.store != nil {
		f.store.Put(cmd)
	}
	if f.onLaunch != nil {
		f.onLaunch(cmd)
	}
	return cmd
}

func (f *covARFakeAgentCommands) LaunchAgent(
	name, script string,
	interactive bool,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	_ commands.CommandExitListener,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastName = name
	f.lastScript = script
	f.lastEnv = environment
	f.lastInteractive = interactive
	f.lastChat = false
	f.lastCommandID = commandID
	if f.launchErr != nil {
		return commands.Command{}, f.launchErr
	}
	kind := f.launchKind
	if kind.IsZero() {
		kind = apigen.CommandKindTerminal
	}
	return f.newCmd(commandID, name, kind, agent.AgentType, agentSession), nil
}

func (f *covARFakeAgentCommands) LaunchChat(
	name, script string,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	_ commands.CommandExitListener,
	_ commands.ChatProtocolFactory,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastName = name
	f.lastScript = script
	f.lastEnv = environment
	f.lastChat = true
	f.lastCommandID = commandID
	if f.launchErr != nil {
		return commands.Command{}, f.launchErr
	}
	return f.newCmd(commandID, name, apigen.CommandKindChat, agent.AgentType, agentSession), nil
}

func (f *covARFakeAgentCommands) ChatSend(commandID, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCommandID = commandID
	f.lastChatText = text
	return f.chatSendOK
}

func (f *covARFakeAgentCommands) ChatRename(commandID, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCommandID = commandID
	f.lastRename = name
	return f.chatRenameOK
}

func (f *covARFakeAgentCommands) SendKeystrokes(commandID, text string) commands.GuardedInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCommandID = commandID
	f.lastChatText = text
	if !f.keystrokesOK {
		return commands.GuardedInputNotRunning
	}
	return commands.GuardedInputWritten
}

func (f *covARFakeAgentCommands) HasDraft(string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hasDraft
}

func (f *covARFakeAgentCommands) SendKeystrokesUnlessDraft(string, string) commands.GuardedInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.guarded
}

func (f *covARFakeAgentCommands) ReportAgentSession(commandID, sessionID, transcriptPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReport = commandID + ":" + sessionID + ":" + transcriptPath
	return f.reportErr
}

func (f *covARFakeAgentCommands) OwnsSession(string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ownsSession
}

func (f *covARFakeAgentCommands) AgentTypeForSession(string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agentType, f.agentTypeOK
}

type covARFakePlugins struct {
	mu         sync.Mutex
	installed  map[string]struct{}
	listErr    error
	installErr error
	calls      []string
}

func (p *covARFakePlugins) Marketplace(harness apigen.AgentType) string {
	if harness == apigen.AgentTypeAgy {
		return codingagents.AgyPluginMarketplace
	}
	return codingagents.PluginMarketplace
}

func (p *covARFakePlugins) InstalledIDs(apigen.AgentType) (map[string]struct{}, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listErr != nil {
		return nil, p.listErr
	}
	out := make(map[string]struct{}, len(p.installed))
	for k := range p.installed {
		out[k] = struct{}{}
	}
	return out, nil
}

func (p *covARFakePlugins) Install(_ apigen.AgentType, pluginID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, pluginID)
	if p.installErr != nil {
		return p.installErr
	}
	if p.installed == nil {
		p.installed = map[string]struct{}{}
	}
	p.installed[pluginID+AgentMarketplaceSuffix] = struct{}{}
	return nil
}

type covARRepoFixture struct {
	tmp         string
	origin      string
	base        string
	agentsRoot  string
	claudeMount string
	cfgRoot     string
	cfgOrigin   string
}

func covARSetupRepo(t *testing.T) covARRepoFixture {
	t.Helper()
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsRoot := filepath.Join(tmp, "agents")
	claudeMount := filepath.Join(tmp, "claude")
	cfgRoot := filepath.Join(tmp, "agent-config")
	cfgOrigin := filepath.Join(tmp, "proj", "qits-agent-config.git")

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

	if err := os.MkdirAll(filepath.Dir(cfgOrigin), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgSeed := filepath.Join(tmp, "cfg-seed")
	mustGit(t, tmp, "init", "--bare", "-b", "main", cfgOrigin)
	mustGit(t, tmp, "clone", cfgOrigin, cfgSeed)
	settings := `{"enabledPlugins":{"alpha@claude-plugins-official":true,"beta@claude-plugins-official":true,"off@claude-plugins-official":false,"other@other":true}}`
	if err := os.WriteFile(filepath.Join(cfgSeed, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, cfgSeed, "add", "settings.json")
	mustGit(t, cfgSeed, "commit", "-m", "init cfg")
	mustGit(t, cfgSeed, "push", "origin", "main")

	return covARRepoFixture{
		tmp:         tmp,
		origin:      origin,
		base:        base,
		agentsRoot:  agentsRoot,
		claudeMount: claudeMount,
		cfgRoot:     cfgRoot,
		cfgOrigin:   cfgOrigin,
	}
}

func covARNewHarness(t *testing.T, fx covARRepoFixture, fakeCmds *covARFakeAgentCommands, plugins PluginCache, withConfigs bool) (*AgentRuntime, *commands.CommandStore, *commands.CommandRegistry, *AgentConfigCheckout, *AgentWorktrees) {
	t.Helper()
	wt := NewAgentWorktrees(fx.base, fx.agentsRoot, "wrapper")
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(fx.tmp, time.Second)
	logs := commands.NewCommandLogService(store, nil)
	sessStore := codingagents.NewAgentSessionStore(50)
	transcripts := codingagents.NewAgentTranscriptService(store, logs, sessStore, fx.claudeMount, nil)
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, time.Second)
	if fakeCmds == nil {
		fakeCmds = &covARFakeAgentCommands{store: store, chatSendOK: true, keystrokesOK: true}
	} else {
		fakeCmds.store = store
	}
	procs := covARProcessRunner{
		exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
		},
	}
	agyLogin := filepath.Join(fx.claudeMount, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := errors.Join(os.MkdirAll(filepath.Dir(agyLogin), 0o700),
		os.WriteFile(agyLogin, []byte(`{"auth_method":"consumer","token":{"access_token":"a","refresh_token":"r"}}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	auth := codingagents.NewAgentAuthStatus(procs, fx.claudeMount, fx.tmp)
	defaults := &DaemonAgentDefaults{daemonDefault: apigen.AgentTypeClaude}
	mcp := agentMCPServersAdapter{inner: NewWorkspaceMCPServers("http://mcp.local/mcp", "tok-1")}
	wsCtx := NewDaemonWorkspaceContext("ws-1", func() string { return "ticket/t-1" }, func() string { return "deadbeef" })

	var cfgCheckout *AgentConfigCheckout
	if withConfigs {
		cfgCheckout = NewAgentConfigCheckout(fx.cfgRoot, "file://"+fx.tmp, nil)
		t.Cleanup(cfgCheckout.Close)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var inFlight atomic.Bool
	rt := NewAgentRuntime(AgentRuntimeConfig{
		Worktrees:    wt,
		Store:        store,
		Registry:     reg,
		Commands:     fakeCmds,
		ClaudeMount:  fx.claudeMount,
		ImagesDir:    filepath.Join(fx.tmp, "images"),
		ReadyTimeout: 50 * time.Millisecond,
		InFlight:     func(string) bool { return inFlight.Load() },
		Configs:      cfgCheckout,
		Plugins:      plugins,
		Logger:       logger,
		Factory: func(seat AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(seat.Commands, auth, transcripts, tail, defaults, mcp, wsCtx, fx.claudeMount, 13337, "")
		},
	})
	t.Cleanup(rt.Close)
	return rt, store, reg, cfgCheckout, wt
}

func covARWriteSessionFile(t *testing.T, rt *AgentRuntime, dir, sessionID string) string {
	t.Helper()
	p, ok := rt.sessionFiles.MainFile(dir, sessionID)
	if !ok {
		t.Fatalf("expected main session file path for %s", sessionID)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"type":"user"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCovARStartResumeRestoreYieldTurnInterruptAndRemove(t *testing.T) {
	fx := covARSetupRepo(t)
	plugins := &covARFakePlugins{installed: map[string]struct{}{"alpha@claude-plugins-official": {}}}
	fakeCmds := &covARFakeAgentCommands{chatSendOK: true, chatRenameOK: true, keystrokesOK: true}
	rt, store, reg, cfgCheckout, wt := covARNewHarness(t, fx, fakeCmds, plugins, true)

	// Invalid requests.
	if _, err := rt.Start(AgentStartRequest{AgentID: "a1"}); err == nil {
		t.Fatal("expected workId required error")
	}
	if _, err := rt.Start(AgentStartRequest{AgentID: "a1", WorkID: "w1", SessionID: "../bad"}); err == nil {
		t.Fatal("expected invalid sessionId error")
	}
	if _, err := rt.Start(AgentStartRequest{AgentID: "../bad", Standing: true}); err == nil {
		t.Fatal("expected invalid standing agentId error")
	}
	if _, err := rt.Start(AgentStartRequest{AgentID: "../bad", WorkID: "w1", WrapperBranch: "main"}); err == nil {
		t.Fatal("expected invalid non-standing agentId error")
	}

	// Pre-seed metadata to cover metadata restore path for harness & sessionId.
	agentDir, err := wt.AgentDir("a1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedSess := "00000000-0000-4000-8000-000000000001"
	metaBytes, _ := json.Marshal(agentMetadata{
		AgentID:   "a1",
		Harness:   S("CLAUDE"),
		SessionID: S(seedSess),
	})
	if err := os.WriteFile(filepath.Join(agentDir, AgentMetadataFile), metaBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Restorable start with missing session -> SessionMissingError.
	_, err = rt.Start(AgentStartRequest{
		AgentID:       "a1",
		WorkID:        "PROJ-1",
		EntityID:      "PROJ-1",
		WrapperBranch: "ticket/t-1",
		Env:           map[string]string{AgentCredentialEnv: "cred-1"},
		Entity:        &codingagents.EntityFacts{Title: "Fix", Status: "OPEN", Blocked: false},
		AgentConfig:   &AgentConfig{RepositoryID: "cfg-1", RepositoryPath: "proj/qits-agent-config"},
		Restorable:    true,
	})
	var missing *SessionMissingError
	if !errors.As(err, &missing) || missing.SessionID != seedSess {
		t.Fatalf("expected SessionMissingError(%s), got %v", seedSess, err)
	}
	if !strings.Contains(missing.Error(), seedSess) {
		t.Fatalf("unexpected SessionMissingError text: %s", missing.Error())
	}
	// Plugin beta installed, alpha already installed.
	if !slices.Contains(plugins.calls, "beta") || slices.Contains(plugins.calls, "alpha") {
		t.Fatalf("unexpected plugin install calls: %v", plugins.calls)
	}
	if tree, ok := rt.ConfigTree("a1"); !ok || tree == "" {
		t.Fatalf("expected config tree for a1, got %q %v", tree, ok)
	}
	if _, ok := rt.ConfigTree("missing"); ok {
		t.Fatal("expected false config tree for missing agent")
	}

	// RestoreSessionFile error cases and success.
	if _, err := rt.RestoreSessionFile("missing", seedSess, "main", 0, "x", true); err == nil {
		t.Fatal("expected unknown agent error")
	}
	if _, err := rt.RestoreSessionFile("a1", "other", "main", 0, "x", true); err == nil {
		t.Fatal("expected wrong sessionId error")
	}
	if _, err := rt.RestoreSessionFile("a1", seedSess, "../evil", 0, "x", true); err == nil {
		t.Fatal("expected invalid file error")
	}
	if _, err := rt.RestoreSessionFile("a1", seedSess, "main", 99, "x", true); err == nil {
		t.Fatal("expected offset mismatch error")
	} else {
		var om *OffsetMismatchError
		if !errors.As(err, &om) {
			t.Fatalf("expected OffsetMismatchError, got %T %v", err, err)
		}
	}
	written, err := rt.RestoreSessionFile("a1", seedSess, "main", 0, "{\"ok\":true}\n", true)
	if err != nil || !written.Restored {
		t.Fatalf("expected restored session file, got %+v err=%v", written, err)
	}

	// Now start resumes the restored session.
	started, err := rt.Start(AgentStartRequest{
		AgentID:       "a1",
		WorkID:        "PROJ-1",
		EntityID:      "PROJ-1",
		WrapperBranch: "ticket/t-1",
		Env:           map[string]string{AgentCredentialEnv: "cred-1"},
		Instruction:   "go",
		Mode:          apigen.AgentLaunchModeChat,
		Surface:       apigen.AgentSurfaceTicketDispatch,
	})
	if err != nil || !started.Launched || !started.Resumed || started.CommandID == "" {
		t.Fatalf("unexpected started: %+v err=%v", started, err)
	}

	// Already running returns Launched=false.
	again, err := rt.Start(AgentStartRequest{
		AgentID:       "a1",
		WorkID:        "PROJ-1",
		WrapperBranch: "ticket/t-1",
	})
	if err != nil || again.Launched || again.CommandID != started.CommandID {
		t.Fatalf("expected already-running response, got %+v err=%v", again, err)
	}

	// RestoreSessionFile refused while running.
	if _, err := rt.RestoreSessionFile("a1", seedSess, "main", 0, "x", true); err == nil {
		t.Fatal("expected conflict while running")
	}

	// AgentOf, Environment, Entity, SetEntity, SetBlocked.
	if got := rt.AgentOf(started.CommandID); got != "a1" {
		t.Fatalf("AgentOf = %q, want a1", got)
	}
	if rt.AgentOf("") != "" {
		t.Fatal("expected empty AgentOf for empty commandID")
	}
	if env, ok := rt.Environment("a1"); !ok || env == nil {
		t.Fatalf("expected env for a1, got %v %v", env, ok)
	}
	if _, ok := rt.Environment("nope"); ok {
		t.Fatal("expected no env for unknown agent")
	}
	if _, err := rt.Entity("nope"); err == nil {
		t.Fatal("expected unknown agent error from Entity")
	}
	if _, err := rt.SetEntity("nope", codingagents.EntityFacts{}); err == nil {
		t.Fatal("expected unknown agent error from SetEntity")
	}
	if _, err := rt.SetBlocked("nope", true, "owner"); err == nil {
		t.Fatal("expected unknown agent error from SetBlocked")
	}
	if _, err := rt.SetEntity("a1", codingagents.EntityFacts{Title: "New", Status: "ACTIVE", Blocked: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.SetBlocked("a1", true, "ci"); err != nil {
		t.Fatal(err)
	}
	if ent, err := rt.Entity("a1"); err != nil || !ent.Blocked || ent.BlockSource != "ci" {
		t.Fatalf("unexpected entity: %+v err=%v", ent, err)
	}

	// Interrupt on a CHAT command returns NotTerminal.
	if out, err := rt.Interrupt("a1"); err != nil || out != InterruptOutcomeNotTerminal {
		t.Fatalf("expected NotTerminal, got %v err=%v", out, err)
	}

	// Turn on fake CHAT command (not registered in reg) restarts the harness.
	turnRes, err := rt.Turn("a1", "next prompt")
	if err != nil || !turnRes.Delivered || !turnRes.Restarted || turnRes.CommandID == started.CommandID {
		t.Fatalf("unexpected chat turn restart: %+v err=%v", turnRes, err)
	}

	// Register a real chat session in reg to cover the live ChatSend delivered branch.
	chatID := "cov-ar-live-chat"
	_, chatErr := reg.StartChat(commands.CommandSpec{
		ID:     chatID,
		Script: "sleep 30",
	}, func(commands.ChatProcess, string) commands.ChatProtocol {
		return covARNoopChatProtocol{}
	})
	if chatErr != nil {
		t.Fatalf("StartChat failed: %v", chatErr)
	}
	store.Put(commands.Command{
		ID:         chatID,
		ActionName: "chat",
		Kind:       apigen.CommandKindChat,
		Status:     apigen.CommandStatusRunning,
		LaunchedAt: time.Now().UTC(),
	})
	rt.mu.Lock()
	rt.agents["a1"].commandID = chatID
	rt.mu.Unlock()
	turnLive, err := rt.Turn("a1", "delivered live")
	if err != nil || !turnLive.Delivered || turnLive.Restarted || turnLive.CommandID != chatID {
		t.Fatalf("expected live chat turn delivered, got %+v err=%v", turnLive, err)
	}
	reg.Terminate(chatID)

	// Switch back to fake command to keep rest of test deterministic.
	turnRes2, err := rt.Turn("a1", "retry prompt")
	if err != nil || !turnRes2.Delivered || !turnRes2.Restarted {
		t.Fatalf("expected restarted turn, got %+v err=%v", turnRes2, err)
	}

	// Tag & OnActivity.
	untagged := AgentActivity{CommandID: S(turnRes2.CommandID), HookEvent: S("SessionStart"), State: S(StateBusy), SessionID: S("00000000-0000-4000-8000-000000000002")}
	tagged, ok := rt.Tag(untagged).(AgentActivity)
	if !ok || V(tagged.AgentID) != "a1" {
		t.Fatalf("expected tagged AgentActivity, got %#v", tagged)
	}
	// Already tagged passes through.
	if _, ok := rt.Tag(tagged).(AgentActivity); !ok {
		t.Fatal("expected passthrough")
	}
	// Non-activity passes through.
	if _, ok := rt.Tag(DaemonLog{Message: S("hi")}).(DaemonLog); !ok {
		t.Fatal("expected DaemonLog passthrough")
	}
	// Unknown command passes through untagged.
	if u := rt.Tag(AgentActivity{CommandID: S("unknown")}).(AgentActivity); u.AgentID != nil {
		t.Fatalf("expected nil AgentID for unknown cmd, got %v", u.AgentID)
	}
	// CleanupCheck with dirty config checkout BEFORE OnActivity(StateIdle) triggers background sync.
	if tree, ok := cfgCheckout.Tree("a1"); ok {
		if err := os.WriteFile(filepath.Join(tree, "settings.json"), []byte(`{"dirty":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rt.CleanupCheck("missing", nil); err == nil {
		t.Fatal("expected unknown error from CleanupCheck")
	}
	cc, err := rt.CleanupCheck("a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cc.Dirty, AgentConfigRepository) {
		t.Fatalf("expected %s in dirty list, got %v", AgentConfigRepository, cc.Dirty)
	}

	// Non-force Remove refused when worktree is dirty (Remove syncs agent-config first).
	wtDir, _ := wt.WrapperDir("a1")
	if err := os.WriteFile(filepath.Join(wtDir, "dirty.txt"), []byte("wip"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused, err := rt.Remove("a1", false, nil)
	if err != nil || refused == nil {
		t.Fatalf("expected refused remove, got refused=%v err=%v", refused, err)
	}

	// Now trigger OnActivity(StateIdle) after checking dirty state.
	rt.OnActivity(turnRes2.CommandID, StateIdle)
	rt.OnActivity("unknown", StateIdle)

	// Yield stops running harness and records StoppedByDaemon + ExitOwner.
	yielded, err := rt.Yield("a1")
	if err != nil || !yielded {
		t.Fatalf("expected yielded=true, got %v err=%v", yielded, err)
	}
	if !rt.StoppedByDaemon(turnRes2.CommandID) {
		t.Fatal("expected StoppedByDaemon=true")
	}
	if rt.StoppedByDaemon("") {
		t.Fatal("expected StoppedByDaemon(empty)=false")
	}
	owner := rt.ExitOwner(turnRes2.CommandID)
	if owner == nil || owner.AgentID != "a1" || owner.StoppedBy != "yield" {
		t.Fatalf("unexpected ExitOwner: %+v", owner)
	}
	// Second ExitOwner falls back to commandAgents.
	owner2 := rt.ExitOwner(turnRes2.CommandID)
	if owner2 == nil || owner2.AgentID != "a1" || owner2.StoppedBy != "" {
		t.Fatalf("unexpected second ExitOwner: %+v", owner2)
	}
	if rt.ExitOwner("") != nil || rt.ExitOwner("nonexistent") != nil {
		t.Fatal("expected nil ExitOwner for empty/unknown")
	}

	// Mark command exited so Yield returns false.
	store.Update(turnRes2.CommandID, func(c commands.Command) commands.Command {
		c.Status = apigen.CommandStatusExited
		return c
	})
	if y2, err := rt.Yield("a1"); err != nil || y2 {
		t.Fatalf("expected yielded=false when stopped, got %v err=%v", y2, err)
	}
	if _, err := rt.Yield("nope"); err == nil {
		t.Fatal("expected unknown error from Yield")
	}
	if _, err := rt.Interrupt("nope"); err == nil {
		t.Fatal("expected unknown error from Interrupt")
	}
	if out, err := rt.Interrupt("a1"); err != nil || out != InterruptOutcomeNoHarness {
		t.Fatalf("expected InterruptOutcomeNoHarness, got %v err=%v", out, err)
	}
	if _, err := rt.Turn("nope", "hi"); err == nil {
		t.Fatal("expected unknown error from Turn")
	}

	// Tag ENDED forgets held turns.
	rt.Tag(AgentActivity{CommandID: S(turnRes2.CommandID), State: S(StateEnded)})

	// List & View on live agent.
	views := rt.List()
	if len(views) != 1 || views[0].AgentID != "a1" {
		t.Fatalf("expected 1 view for a1, got %+v", views)
	}
	// Credential change when stopped rebuilds launch service.
	fakeCmds.mu.Lock()
	fakeCmds.chatSendOK = true
	fakeCmds.mu.Unlock()
	restarted, err := rt.Start(AgentStartRequest{
		AgentID:       "a1",
		WorkID:        "PROJ-1",
		WrapperBranch: "ticket/t-1",
		Env:           map[string]string{AgentCredentialEnv: "cred-2"},
		Harness:       apigen.AgentTypeClaude,
	})
	if err != nil || !restarted.Launched {
		t.Fatalf("expected relaunch after cred change, got %+v err=%v", restarted, err)
	}
	// Force remove while running terminates and cleans up.
	if refused, err := rt.Remove("a1", true, nil); err != nil || refused != nil {
		t.Fatalf("expected force remove ok, got refused=%v err=%v", refused, err)
	}
	if !rt.StoppedByDaemon(restarted.CommandID) {
		t.Fatal("expected StoppedByDaemon for force-removed running command")
	}
	if _, err := rt.Remove("a1", false, nil); err == nil {
		t.Fatal("expected unknown error after remove")
	}
	_ = reg
	rt.SyncConfigLater("a1")
}

func TestCovARStandingTerminalInterruptAndLaunchErrors(t *testing.T) {
	fx := covARSetupRepo(t)
	fakeCmds := &covARFakeAgentCommands{
		launchKind:   apigen.CommandKindTerminal,
		keystrokesOK: true,
	}
	rt, store, _, _, _ := covARNewHarness(t, fx, fakeCmds, nil, false)

	// Launch error path.
	fakeCmds.launchErr = errors.New("boom")
	if _, err := rt.Start(AgentStartRequest{
		AgentID:  "stand-1",
		Standing: true,
		Mode:     apigen.AgentLaunchModeInteractive,
	}); err == nil {
		t.Fatal("expected launch error")
	}
	fakeCmds.launchErr = nil

	// Standing start with missing sessionId starts new session (non-restorable).
	started, err := rt.Start(AgentStartRequest{
		AgentID:   "stand-1",
		Standing:  true,
		SessionID: "00000000-0000-4000-8000-000000000099",
		Mode:      apigen.AgentLaunchModeInteractive,
	})
	if err != nil || !started.Launched || started.Resumed {
		t.Fatalf("unexpected standing start: %+v err=%v", started, err)
	}
	if !slices.Equal(rt.StandingAgentIDs(), []string{"stand-1"}) {
		t.Fatalf("StandingAgentIDs = %q", rt.StandingAgentIDs())
	}
	if !rt.IsStanding("stand-1") {
		t.Fatal("expected stand-1 to be standing")
	}
	if rt.standingExists("../bad") {
		t.Fatal("expected false for invalid agentId")
	}

	// Interrupt before SessionStart -> NotStarted.
	if out, err := rt.Interrupt("stand-1"); err != nil || out != InterruptOutcomeNotStarted {
		t.Fatalf("expected NotStarted, got %v err=%v", out, err)
	}
	rt.terminalTurns.Started(started.CommandID)
	// Registry doesn't own the fake command, so Interrupt returns NoHarness.
	if out, err := rt.Interrupt("stand-1"); err != nil || out != InterruptOutcomeNoHarness {
		t.Fatalf("expected NoHarness for fake registry cmd, got %v err=%v", out, err)
	}

	// Standing Turn on running terminal command.
	tres, err := rt.Turn("stand-1", "hello terminal")
	if err != nil || !tres.Delivered || tres.Restarted {
		t.Fatalf("unexpected terminal turn: %+v err=%v", tres, err)
	}

	// Standing CleanupCheck, View, List.
	cc, err := rt.CleanupCheck("stand-1", nil)
	if err != nil || !cc.Clean() {
		t.Fatalf("unexpected standing cleanup check: %+v err=%v", cc, err)
	}
	v, err := rt.View("stand-1")
	if err != nil || v.Path != fx.base {
		t.Fatalf("unexpected standing view: %+v err=%v", v, err)
	}
	// Simulate cold view by dropping from in-memory map.
	rt.mu.Lock()
	delete(rt.agents, "stand-1")
	rt.mu.Unlock()
	if !rt.IsStanding("stand-1") {
		t.Fatal("expected standingExists via metadata")
	}
	if cold, err := rt.View("stand-1"); err != nil || cold.AgentID != "stand-1" {
		t.Fatalf("unexpected cold view: %+v err=%v", cold, err)
	}
	if list := rt.List(); len(list) != 1 {
		t.Fatalf("expected 1 standing agent in list, got %+v", list)
	}
	if _, err := rt.Remove("stand-1", false, nil); err != nil {
		t.Fatalf("standing remove failed: %v", err)
	}
	if len(rt.StandingAgentIDs()) != 0 {
		t.Fatal("expected no StandingAgentIDs after remove")
	}
	_ = store
}

func TestCovARInterruptWithRealPTY(t *testing.T) {
	fx := covARSetupRepo(t)
	wt := NewAgentWorktrees(fx.base, fx.agentsRoot, "wrapper")
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(fx.tmp, time.Second)
	defer reg.Shutdown(time.Second)

	_, err := reg.Start(commands.CommandSpec{
		ID:     "cov-pty-1",
		Script: "sleep 30",
	})
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	const ptyID = "cov-pty-1"
	defer reg.Terminate(ptyID)
	store.Put(commands.Command{
		ID:         ptyID,
		ActionName: "term-test",
		Kind:       apigen.CommandKindTerminal,
		Status:     apigen.CommandStatusRunning,
		LaunchedAt: time.Now().UTC(),
	})

	rt := NewAgentRuntime(AgentRuntimeConfig{
		Worktrees:    wt,
		Store:        store,
		Registry:     reg,
		Commands:     &covARFakeAgentCommands{store: store, keystrokesOK: true},
		ClaudeMount:  fx.claudeMount,
		ReadyTimeout: 50 * time.Millisecond,
	})
	defer rt.Close()

	rt.agents["pty-1"] = &runtimeAgent{
		agentID:   "pty-1",
		commandID: ptyID,
		launch:    &codingagents.AgentLaunchService{},
	}
	rt.commandAgents[ptyID] = "pty-1"
	// Whoever learns of the session start from the hook may interrupt at once (qits-4845).
	rt.Tag(AgentActivity{CommandID: S(ptyID), HookEvent: S("SessionStart"), State: S(StateIdle)})
	out, err := rt.Interrupt("pty-1")
	if err != nil || out != InterruptOutcomeInterrupted {
		t.Fatalf("expected InterruptOutcomeInterrupted, got %v err=%v", out, err)
	}
}

func TestCovARSessionFilesExistPluginsAndMetadata(t *testing.T) {
	fx := covARSetupRepo(t)
	rt, _, _, _, _ := covARNewHarness(t, fx, nil, nil, false)

	// Blank mount / unsafe session.
	emptyRT := NewAgentRuntime(AgentRuntimeConfig{Worktrees: rt.worktrees, Store: rt.store, Registry: rt.registry, Commands: &covARFakeAgentCommands{}})
	defer emptyRT.Close()
	if emptyRT.SessionFilesExist(apigen.AgentTypeClaude, fx.base, "s1") {
		t.Fatal("expected false for blank claudeMount")
	}
	if rt.SessionFilesExist(apigen.AgentTypeClaude, fx.base, "../evil") {
		t.Fatal("expected false for unsafe session")
	}

	// Kimi sessions dir missing, then present.
	if rt.SessionFilesExist(apigen.AgentTypeKimi, fx.base, "kimi-1") {
		t.Fatal("expected false for missing kimi sessions dir")
	}
	kimiDir := filepath.Join(fx.claudeMount, ".kimi-code", "sessions", "group-a", "kimi-1")
	if err := os.MkdirAll(kimiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !rt.SessionFilesExist(apigen.AgentTypeKimi, fx.base, "kimi-1") {
		t.Fatal("expected true for existing kimi session dir")
	}
	if rt.SessionFilesExist(apigen.AgentTypeKimi, fx.base, "kimi-missing") {
		t.Fatal("expected false for missing kimi session")
	}
	// Deep directory should be skipped without matching.
	deepDir := filepath.Join(fx.claudeMount, ".kimi-code", "sessions", "group-a", "sub", "kimi-deep")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if rt.SessionFilesExist(apigen.AgentTypeKimi, fx.base, "kimi-deep") {
		t.Fatal("expected false for deep kimi dir")
	}

	// Claude session file present vs absent.
	if rt.SessionFilesExist(apigen.AgentTypeClaude, fx.base, "00000000-0000-4000-8000-000000000010") {
		t.Fatal("expected false for missing claude session")
	}
	covARWriteSessionFile(t, rt, fx.base, "00000000-0000-4000-8000-000000000010")
	if !rt.SessionFilesExist(apigen.AgentTypeClaude, fx.base, "00000000-0000-4000-8000-000000000010") {
		t.Fatal("expected true for existing claude session")
	}
	// restoreWanted edge cases.
	if rt.restoreWanted(&runtimeAgent{harness: apigen.AgentTypeKimi, sessionID: "k1", directory: fx.base}) {
		t.Fatal("expected restoreWanted=false for kimi")
	}
	if rt.restoreWanted(&runtimeAgent{harness: apigen.AgentTypeClaude, sessionID: "", directory: fx.base}) {
		t.Fatal("expected restoreWanted=false for empty session")
	}
	if rt.restoreWanted(&runtimeAgent{harness: apigen.AgentTypeClaude, sessionID: "../bad", directory: fx.base}) {
		t.Fatal("expected restoreWanted=false for invalid session")
	}

	// enabledPluginsInTree edge cases.
	tree := t.TempDir()
	if got := enabledPluginsInTree(tree, AgentMarketplaceSuffix); got != nil {
		t.Fatalf("expected nil for missing settings.json, got %v", got)
	}
	if err := os.WriteFile(filepath.Join(tree, "settings.json"), []byte("not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := enabledPluginsInTree(tree, AgentMarketplaceSuffix); got != nil {
		t.Fatalf("expected nil for invalid json, got %v", got)
	}
	if err := os.WriteFile(filepath.Join(tree, "settings.json"), []byte(`{"enabledPlugins":{"b@claude-plugins-official":true,"a@claude-plugins-official":true,"@claude-plugins-official":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := enabledPluginsInTree(tree, AgentMarketplaceSuffix); !slices.Equal(got, []string{"a@claude-plugins-official", "b@claude-plugins-official"}) {
		t.Fatalf("unexpected enabled plugins: %v", got)
	}

	// installEnabledPlugins error branches.
	errPlugins := &covARFakePlugins{listErr: errors.New("list fail")}
	rt.plugins = errPlugins
	rt.installEnabledPlugins("a1", apigen.AgentTypeClaude, tree)
	errPlugins2 := &covARFakePlugins{installErr: errors.New("install fail")}
	rt.plugins = errPlugins2
	rt.installEnabledPlugins("a1", apigen.AgentTypeClaude, tree)
	if len(errPlugins2.calls) != 2 {
		t.Fatalf("expected 2 install attempts, got %v", errPlugins2.calls)
	}

	// An Antigravity agent gets the plugins of its own marketplace.
	if err := os.WriteFile(filepath.Join(tree, "settings.json"),
		[]byte(`{"enabledPlugins":{"a@claude-plugins-official":true,"gdocs@antigravity-plugins-official":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	agyPlugins := &covARFakePlugins{}
	rt.plugins = agyPlugins
	rt.installEnabledPlugins("a1", apigen.AgentTypeAgy, tree)
	if !slices.Equal(agyPlugins.calls, []string{"gdocs"}) {
		t.Fatalf("installs for Antigravity: %v", agyPlugins.calls)
	}

	// harnessEnvironment helper.
	envNil := harnessEnvironment(&runtimeAgent{agentID: "a1", workID: "w1", standing: true, directory: "/d"}, "wrap", false)
	if envNil[AgentIDEnvVar] != "a1" || envNil[WorkIDEnvVar] != "w1" || envNil[WorktreeCheckoutEnvVar] != "/d" || envNil[WorktreeWrapperEnvVar] != "wrap" {
		t.Fatalf("unexpected standing harnessEnvironment: %v", envNil)
	}
	envPreset := harnessEnvironment(&runtimeAgent{
		agentID:  "a2",
		standing: true,
		env:      map[string]string{WorktreeCheckoutEnvVar: "/custom", WorktreeWrapperEnvVar: "cw"},
	}, "wrap", false)
	if envPreset[WorktreeCheckoutEnvVar] != "/custom" || envPreset[WorktreeWrapperEnvVar] != "cw" {
		t.Fatalf("expected preset env preserved, got %v", envPreset)
	}

	// readMetadata invalid agentId.
	if _, ok := rt.readMetadata("../bad"); ok {
		t.Fatal("expected false for invalid agentId")
	}
	// UnknownAgentError message.
	if msg := (&UnknownAgentError{AgentID: "z1"}).Error(); !strings.Contains(msg, "z1") {
		t.Fatalf("unexpected UnknownAgentError: %s", msg)
	}
	// pluginServiceCache.
	pluginsSvc := codingagents.NewAgentPluginService(covARProcessRunner{
		exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
		},
	}, fx.claudeMount, fx.tmp, &DaemonAgentDefaults{})
	if err := os.MkdirAll(filepath.Join(fx.claudeMount, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.claudeMount, ".claude", "settings.json"), []byte(`{"enabledPlugins":{"p1@claude-plugins-official":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := pluginServiceCache{svc: pluginsSvc}
	ids, err := cache.InstalledIDs(apigen.AgentTypeClaude)
	if err != nil {
		t.Fatalf("InstalledIDs error: %v", err)
	}
	if _, ok := ids["p1@claude-plugins-official"]; !ok {
		t.Fatalf("expected p1 in InstalledIDs, got %v", ids)
	}
	if err := cache.Install(apigen.AgentTypeClaude, "p2"); err != nil {
		t.Fatalf("Install error: %v", err)
	}
	// agentCredential blank.
	if agentCredential(nil) != "" || agentCredential(map[string]string{AgentCredentialEnv: "   "}) != "" {
		t.Fatal("expected empty credential")
	}
	// writeMetadata on invalid agentId does not panic.
	rt.writeMetadata(&runtimeAgent{agentID: "../bad"})
	// readMetadata on malformed json returns false.
	badDir, _ := rt.worktrees.AgentDir("bad-meta")
	_ = os.MkdirAll(badDir, 0o755)
	_ = os.WriteFile(filepath.Join(badDir, AgentMetadataFile), []byte("{bad"), 0o644)
	if _, ok := rt.readMetadata("bad-meta"); ok {
		t.Fatal("expected false for malformed metadata")
	}
	// AgentWorktreeError Error() and cleanupCheck helpers.
	if newAgentWorktreeError(http.StatusBadRequest, "bad").Error() != "bad" {
		t.Fatal("unexpected AgentWorktreeError.Error")
	}
}

func TestCovARTerminalTurnGate(t *testing.T) {
	var mu sync.Mutex
	var typed []string
	allow := commands.GuardedInputWritten
	gate := NewTerminalTurnGate(func(cmdID, text string) commands.GuardedInput {
		mu.Lock()
		defer mu.Unlock()
		typed = append(typed, cmdID+":"+text)
		return allow
	}, 0, nil)
	defer gate.Close()

	// Empty calls are safe no-ops.
	gate.Started("")
	gate.Forget("")
	if gate.IsStarted("c1") {
		t.Fatal("expected c1 not started")
	}
	// Type holds before Started.
	if gate.Type("c1", "first") != commands.GuardedInputWritten || gate.Type("c1", "second") != commands.GuardedInputWritten {
		t.Fatal("expected Type to hold")
	}
	// Started flushes held turns.
	gate.Started("c1")
	deadline := time.Now().Add(time.Second)
	for !gate.IsStarted("c1") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	got := slices.Clone(typed)
	mu.Unlock()
	if !slices.Equal(got, []string{"c1:first", "c1:second"}) {
		t.Fatalf("unexpected flushed turns: %v", got)
	}
	// Subsequent Type delivers immediately.
	gate.Type("c1", "third")
	// Started again is no-op.
	gate.Started("c1")
	// Forget drops held turns.
	gate.Type("c2", "drop-me")
	gate.Forget("c2")
	if gate.IsStarted("c2") {
		t.Fatal("expected c2 forgotten")
	}
	shortGate := NewTerminalTurnGate(func(cmdID, text string) commands.GuardedInput {
		return commands.GuardedInputNotRunning // stops flushing remaining held turns
	}, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	shortGate.Type("c3", "one")
	shortGate.Type("c3", "two")
	shortGate.flush("c3")
	// timedOut on closed gate / wrong held pointer is ignored.
	shortGate.Close()
	shortGate.timedOut("c3", &heldTurns{})
	// Started after Close is no-op.
	shortGate.Started("c4")
}

func TestCovARScopedCommandsDefaultsMCPMaterializeAndRunCommand(t *testing.T) {
	t.Setenv("QITS_EGRESS_PROXY", "proxy.local:8080")
	fake := &covARFakeAgentCommands{
		chatSendOK:   true,
		chatRenameOK: true,
		keystrokesOK: true,
		hasDraft:     true,
		guarded:      commands.GuardedInputWritten,
		ownsSession:  false,
		agentType:    "",
		agentTypeOK:  false,
	}
	var launched []string
	var typedCalls []string
	scoped := &AgentScopedCommands{
		delegate:         fake,
		workingDirectory: "/tmp/it's dir",
		environment: func() map[string]string {
			return map[string]string{"QITS_TOKEN": "tok+with/chars=="}
		},
		ownedSession: func() string { return "sess-owned" },
		harness:      func() string { return "CLAUDE" },
		launched: func(id string, _ *commands.Command) {
			launched = append(launched, id)
		},
		typed: func(id, text string) commands.GuardedInput {
			typedCalls = append(typedCalls, id+":"+text)
			return commands.GuardedInputWritten
		},
	}

	if _, err := scoped.LaunchAgent("a", "echo hi", true, map[string]string{"FOO": "bar"}, "pre-1", nil, nil, commands.AgentLaunchMetadata{AgentType: "CLAUDE"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fake.lastScript, `'/tmp/it'\''s dir'`) {
		t.Fatalf("unexpected escaped script: %s", fake.lastScript)
	}
	if !strings.Contains(fake.lastEnv["HTTPS_PROXY"], "tok%2Bwith%2Fchars%3D%3D@proxy.local:8080") {
		t.Fatalf("unexpected proxy url: %q", fake.lastEnv["HTTPS_PROXY"])
	}
	if _, err := scoped.LaunchChat("c", "echo chat", nil, "pre-2", nil, nil, nil, commands.AgentLaunchMetadata{AgentType: "CLAUDE"}); err != nil {
		t.Fatal(err)
	}
	if !scoped.ChatSend("pre-2", "hi") || !scoped.ChatRename("pre-2", "nm") || scoped.SendKeystrokes("pre-1", "k") != commands.GuardedInputWritten {
		t.Fatal("expected scoped delegates to succeed")
	}
	if !scoped.HasDraft("pre-1") || scoped.SendKeystrokesUnlessDraft("pre-1", "k") != commands.GuardedInputWritten {
		t.Fatal("expected draft delegates")
	}
	if err := scoped.ReportAgentSession("pre-1", "s1", "/t"); err != nil {
		t.Fatal(err)
	}
	if !scoped.OwnsSession("sess-owned") || scoped.OwnsSession("other") {
		t.Fatal("unexpected OwnsSession")
	}
	if ht, ok := scoped.AgentTypeForSession("sess-owned"); !ok || ht != "CLAUDE" {
		t.Fatalf("unexpected AgentTypeForSession: %q %v", ht, ok)
	}
	if _, ok := scoped.AgentTypeForSession("other"); ok {
		t.Fatal("expected false AgentTypeForSession for other")
	}
	fake.ownsSession = true
	fake.agentType = "KIMI"
	fake.agentTypeOK = true
	if !scoped.OwnsSession("any") {
		t.Fatal("expected delegate OwnsSession")
	}
	if ht, ok := scoped.AgentTypeForSession("any"); !ok || ht != "KIMI" {
		t.Fatalf("expected delegate AgentTypeForSession, got %q %v", ht, ok)
	}
	if len(launched) < 2 || len(typedCalls) != 1 {
		t.Fatalf("unexpected launched=%v typed=%v", launched, typedCalls)
	}

	// DaemonWorkspaceContext with nil callbacks.
	wsCtx := NewDaemonWorkspaceContext("w1", nil, nil)
	if wsCtx.WorkspaceID() != "w1" || wsCtx.Branch() != "" || wsCtx.CommitHash() != "" {
		t.Fatalf("unexpected DaemonWorkspaceContext")
	}

	// DaemonAgentDefaults.
	facts := AmbientFactsOf("proj-a", "", "repo-a", "ws-a", "ticket/proj-1")
	if facts["project"] != "proj-a" || facts["repository"] != "repo-a" || facts["workspace"] != "ws-a" || facts["ticket"] != "proj-1" {
		t.Fatalf("unexpected AmbientFactsOf: %v", facts)
	}
	facts2 := AmbientFactsOf("proj-a", "named-repo", "repo-a", "ws-a", "epic/ep-1")
	if facts2["repository"] != "named-repo" || facts2["epic"] != "ep-1" {
		t.Fatalf("unexpected AmbientFactsOf(epic): %v", facts2)
	}
	dt := "KIMI"
	at := false
	rm := "sonnet-test"
	d := &DaemonAgentDefaults{
		configFn: func() DaemonQitsConfig {
			return DaemonQitsConfig{
				Agent: &AgentSection{
					DefaultType:      &dt,
					ActivityTracking: &at,
					RefinementModel:  &rm,
				},
			}
		},
		daemonDefault:    apigen.AgentTypeClaude,
		activityTracking: true,
		refinementModel:  "fallback",
		ambientFacts:     facts,
		entityID:         "proj-42",
		entityBlocked:    true,
		entityTitle:      "Title",
		entityStatus:     "OPEN",
		platformDomain:   "example.com",
		workLinkProjects: codingagents.NewWorkLinkProjectsWithFetch(
			"example.com",
			func() string { return "tok" },
			func(string, string) (string, error) { return `["extra"]`, nil },
			nil,
		),
	}
	if d.DefaultAgentType() != apigen.AgentTypeKimi || d.ActivityTrackingEnabled() || d.RefinementModel() != "sonnet-test" {
		t.Fatalf("unexpected declared defaults")
	}
	if d.Resolve(apigen.AgentType{}) != apigen.AgentTypeKimi || d.Resolve(apigen.AgentTypeClaude) != apigen.AgentTypeClaude {
		t.Fatalf("unexpected Resolve")
	}
	if d.SurfaceConfigurations() == nil || d.AmbientFacts()["project"] != "proj-a" {
		t.Fatalf("unexpected SurfaceConfigurations/AmbientFacts")
	}
	if d.EntityID() != "proj-42" || !d.EntityBlocked() || d.EntityTitle() != "Title" || d.EntityStatus() != "OPEN" || d.PlatformDomain() != "example.com" || !d.WorkLinksEnabled() {
		t.Fatalf("unexpected entity/domain accessors")
	}
	d.workLinkProjects.Slugs() // trigger async fetch if any
	if projs := d.WorkLinkProjects(); len(projs) == 0 {
		t.Fatal("expected non-empty WorkLinkProjects")
	}
	emptyD := &DaemonAgentDefaults{}
	if emptyD.DefaultAgentType() != apigen.AgentTypeClaude || emptyD.WorkLinkProjects() != nil {
		t.Fatalf("unexpected empty DaemonAgentDefaults")
	}

	// agentMCPServersAdapter.
	mcp := agentMCPServersAdapter{inner: NewWorkspaceMCPServers("http://mcp.local", "tok")}
	if len(mcp.ServersFor(codingagents.AgentMcpScopeRepository)) != 1 {
		t.Fatal("expected 1 mcp server")
	}
	if s, ok := mcp.ServerFor(PlatformMCPKey, codingagents.AgentMcpScopeRepository); !ok || s.Key != PlatformMCPKey {
		t.Fatalf("expected qits server, got %+v %v", s, ok)
	}
	if _, ok := mcp.ServerFor("missing", codingagents.AgentMcpScopeRepository); ok {
		t.Fatal("expected missing server")
	}
	if len(mcp.LocalServers()) != 1 || mcp.PlatformHeaders()["Authorization"] != "Bearer tok" {
		t.Fatalf("unexpected local servers / headers")
	}

	// MaterializeAgentConfigFile.
	if p, err := MaterializeAgentConfigFile("", ""); err != nil || p != "" {
		t.Fatalf("expected empty, got %q %v", p, err)
	}
	if _, err := MaterializeAgentConfigFile("", "/tmp/x"); err == nil {
		t.Fatal("expected error for missing doc")
	}
	if _, err := MaterializeAgentConfigFile("{}", ""); err == nil {
		t.Fatal("expected error for missing path")
	}
	dirTarget := t.TempDir()
	if _, err := MaterializeAgentConfigFile("{}", dirTarget); err == nil {
		t.Fatal("expected write error when target is a directory")
	}
	fileTarget := filepath.Join(t.TempDir(), "sub", "agent.json")
	if p, err := MaterializeAgentConfigFile(`{"a":1}`, fileTarget); err != nil || p != fileTarget {
		t.Fatalf("expected materialized %s, got %q %v", fileTarget, p, err)
	}

	// noActions.
	var na noActions
	if _, ok := na.Resolve("x"); ok || na.Actions() != nil {
		t.Fatal("unexpected noActions behavior")
	}

	// ExecuteRunCommand.
	collect := func(req RunCommand) []Message {
		var mu sync.Mutex
		var msgs []Message
		ExecuteRunCommand(req, func(m Message) {
			mu.Lock()
			msgs = append(msgs, m)
			mu.Unlock()
		})
		return msgs
	}
	if msgs := collect(RunCommand{CorrelationID: S("e1")}); len(msgs) != 2 {
		t.Fatalf("expected 2 frames for empty argv, got %v", msgs)
	}
	if msgs := collect(RunCommand{CorrelationID: S("e2"), Argv: []string{"/definitely/missing/bin-xyz"}}); msgs[len(msgs)-1].(CommandExit).ExitCode != 127 {
		t.Fatalf("expected exit 127, got %v", msgs)
	}
	cwd := t.TempDir()
	val := "hello-env"
	msgs := collect(RunCommand{
		CorrelationID: S("e3"),
		Argv:          []string{"sh", "-c", "printf '%s:%s' \"$MY_VAR\" \"$PWD\"; printf 'err' >&2"},
		Cwd:           S(cwd),
		Env:           []EnvVar{{Name: "MY_VAR", Value: &val}},
	})
	var outBuf, errBuf bytes.Buffer
	var exitCode int
	for _, m := range msgs {
		switch x := m.(type) {
		case CommandChunk:
			if x.Stream == StreamStdout {
				outBuf.WriteString(V(x.Text))
			} else {
				errBuf.WriteString(V(x.Text))
			}
		case CommandExit:
			exitCode = x.ExitCode
		}
	}
	if exitCode != 0 || !strings.Contains(outBuf.String(), "hello-env:") || errBuf.String() != "err" {
		t.Fatalf("unexpected run command result: code=%d out=%q err=%q", exitCode, outBuf.String(), errBuf.String())
	}
	// Non-zero exit code.
	nz := collect(RunCommand{CorrelationID: S("e4"), Argv: []string{"sh", "-c", "exit 7"}})
	if nz[len(nz)-1].(CommandExit).ExitCode != 7 {
		t.Fatalf("expected exit 7, got %v", nz)
	}
	// Signaled exit code (128 + signal).
	sig := collect(RunCommand{CorrelationID: S("e5"), Argv: []string{"sh", "-c", "kill -TERM $$"}})
	if code := sig[len(sig)-1].(CommandExit).ExitCode; code != 128+15 {
		t.Fatalf("expected exit 143, got %d", code)
	}
	_ = exec.ErrNotFound
}
