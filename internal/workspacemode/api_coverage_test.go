package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

type covAPIProcessRunner struct {
	exec func(argv []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error)
}

func (f covAPIProcessRunner) Exec(argv []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error) {
	if f.exec != nil {
		return f.exec(argv, cwd, env, timeout)
	}
	return codingagents.ProcessResult{ExitCode: 0}, nil
}

type covAPIerrReader struct{}

func (covAPIerrReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

type covAPIFakeCmds struct {
	store *commands.CommandStore
}

func (f *covAPIFakeCmds) LaunchAgent(name, _ string, _ bool, _ map[string]string, id string, _ *commands.AgentSessionRef, _ commands.CommandExitListener, a commands.AgentLaunchMetadata) (commands.Command, error) {
	if id == "" {
		id = "cov-api-cmd-1"
	}
	cmd := commands.Command{ID: id, ActionName: name, Kind: commands.CommandKindTerminal, Status: commands.CommandStatusRunning, AgentType: a.AgentType, LaunchedAt: time.Now().UTC()}
	f.store.Put(cmd)
	return cmd, nil
}
func (f *covAPIFakeCmds) LaunchChat(name, _ string, _ map[string]string, id string, _ *commands.AgentSessionRef, _ commands.CommandExitListener, _ commands.ChatProtocolFactory, a commands.AgentLaunchMetadata) (commands.Command, error) {
	if id == "" {
		id = "cov-api-chat-1"
	}
	cmd := commands.Command{ID: id, ActionName: name, Kind: commands.CommandKindChat, Status: commands.CommandStatusRunning, AgentType: a.AgentType, LaunchedAt: time.Now().UTC()}
	f.store.Put(cmd)
	return cmd, nil
}
func (f *covAPIFakeCmds) ChatSend(string, string) bool                                     { return true }
func (f *covAPIFakeCmds) ChatRename(string, string) bool                                   { return true }
func (f *covAPIFakeCmds) SendKeystrokes(string, string) commands.GuardedInput             { return commands.GuardedInputWritten }
func (f *covAPIFakeCmds) HasDraft(string) bool                                             { return false }
func (f *covAPIFakeCmds) SendKeystrokesUnlessDraft(string, string) commands.GuardedInput   { return commands.GuardedInputWritten }
func (f *covAPIFakeCmds) ReportAgentSession(string, string, string) error                  { return nil }
func (f *covAPIFakeCmds) OwnsSession(string) bool                                          { return false }
func (f *covAPIFakeCmds) AgentTypeForSession(string) (string, bool)                        { return "", false }

func covAPISetup(t *testing.T, withConfig bool) (*WorkspaceAPI, *AgentRuntime, *commands.CommandStore, *AgentWorktrees, *AgentConfigCheckout, *bool, string) {
	t.Helper()
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsRoot := filepath.Join(tmp, "agents")
	claudeMount := filepath.Join(tmp, "claude")

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	_ = os.WriteFile(filepath.Join(seed, "README.md"), []byte("hi\n"), 0o644)
	_ = os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module example.com/test\n\ngo 1.22\n"), 0o644)
	mustGit(t, seed, "add", ".")
	mustGit(t, seed, "commit", "-m", "init")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, tmp, "clone", origin, base)
	mustGit(t, base, "remote", "set-head", "origin", "main")

	var cfgCheckout *AgentConfigCheckout
	if withConfig {
		cfgOrigin := filepath.Join(tmp, "proj", "qits-agent-config.git")
		cfgSeed := filepath.Join(tmp, "cfg-seed")
		_ = os.MkdirAll(filepath.Dir(cfgOrigin), 0o755)
		mustGit(t, tmp, "init", "--bare", "-b", "main", cfgOrigin)
		mustGit(t, tmp, "clone", cfgOrigin, cfgSeed)
		_ = os.WriteFile(filepath.Join(cfgSeed, "settings.json"), []byte(`{"enabledPlugins":{}}`), 0o644)
		mustGit(t, cfgSeed, "add", "settings.json")
		mustGit(t, cfgSeed, "commit", "-m", "cfg init")
		mustGit(t, cfgSeed, "push", "origin", "main")
		cfgCheckout = NewAgentConfigCheckout(filepath.Join(tmp, "agent-config"), "file://"+tmp, nil)
		t.Cleanup(cfgCheckout.Close)
	}

	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(tmp, time.Second)
	t.Cleanup(func() { reg.Shutdown(time.Second) })
	logs := commands.NewCommandLogService(store, nil)
	life := commands.NewCommandLifecycleService(store, nil)
	wsCtx := NewDaemonWorkspaceContext("repo-1", "ws-1", func() string { return "main" }, func() string { return "abc" })
	cmdSvc := commands.NewCommandService(store, reg, life, logs, wsCtx, noActions{})
	fakeCmds := &covAPIFakeCmds{store: store}

	signedIn := true
	procs := covAPIProcessRunner{
		exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			if len(argv) >= 2 && argv[0] == "claude" && argv[1] == "auth" {
				if signedIn {
					return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
				}
				return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":false}`}, nil
			}
			return codingagents.ProcessResult{ExitCode: 0, Stdout: "refined"}, nil
		},
	}
	auth := codingagents.NewAgentAuthStatus(procs, claudeMount, tmp)
	sessStore := codingagents.NewAgentSessionStore(50)
	transcripts := codingagents.NewAgentTranscriptService(store, logs, sessStore, claudeMount, nil)
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, time.Second)
	defaults := &DaemonAgentDefaults{daemonDefault: codingagents.AgentTypeClaude}
	mcp := agentMCPServersAdapter{inner: NewWorkspaceMCPServers("", "")}
	plugins := codingagents.NewAgentPluginService(procs, claudeMount, tmp, defaults)

	agents := NewAgentRuntime(AgentRuntimeConfig{
		Worktrees:    wt,
		Store:        store,
		Registry:     reg,
		Commands:     fakeCmds,
		ClaudeMount:  claudeMount,
		ReadyTimeout: 50 * time.Millisecond,
		Configs:      cfgCheckout,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Factory: func(seat AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(seat.Commands, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, "")
		},
	})
	t.Cleanup(agents.Close)

	api := NewWorkspaceAPI(slog.New(slog.NewTextHandler(io.Discard, nil)))
	api.WireWorktrees(wt, func() []detection.DeclaredFramework { return nil })
	api.WireCommands(cmdSvc, reg, wsCtx)
	api.WireAgents(
		agents,
		codingagents.NewAgentLaunchService(fakeCmds, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, ""),
		codingagents.NewAgentSessionQueryService(store, sessStore),
		plugins,
		codingagents.NewPromptRefinementService(procs, wsCtx, defaults, claudeMount, tmp),
		defaults,
		"test-ver",
		nil,
	)
	return api, agents, store, wt, cfgCheckout, &signedIn, tmp
}

func covAPIDo(api *WorkspaceAPI, method, target string, body io.Reader) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(method, target, body))
	return rec
}

func TestCovAPICommandsAndSockets(t *testing.T) {
	// Unwired sockets & commands -> 503.
	unwired := NewWorkspaceAPI(nil)
	if unwired.Sockets() != nil {
		t.Fatal("expected nil Sockets before WireCommands")
	}
	unwired.CommandsChanged()
	if r := covAPIDo(unwired, http.MethodGet, "/commands/c1/stream", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired socket, got %d", r.Code)
	}
	if r := covAPIDo(unwired, http.MethodGet, "/commands", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired commands, got %d", r.Code)
	}
	if r := covAPIDo(unwired, http.MethodGet, "/agents/available", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired agents, got %d", r.Code)
	}
	if r := covAPIDo(unwired, http.MethodGet, "/nope", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}

	// WireCommands with nil registry sets sockets nil.
	unwired.WireCommands(nil, nil, nil)
	if unwired.Sockets() != nil {
		t.Fatal("expected nil sockets when registry is nil")
	}

	api, _, store, _, _, _, _ := covAPISetup(t, false)
	if api.Sockets() == nil {
		t.Fatal("expected non-nil Sockets")
	}
	api.CommandsChanged()

	// Seed a command and log line.
	cmd := commands.Command{
		ID:         "cmd-cov-1",
		ActionName: "build",
		Kind:       commands.CommandKindTerminal,
		Status:     commands.CommandStatusRunning,
		LaunchedAt: time.Now().UTC(),
	}
	store.Put(cmd)
	store.Log("cmd-cov-1").Append(commands.CommandLogLine{
		Channel:   commands.LogChannelOutput,
		Severity:  commands.LogSeverityInfo,
		Content:   "line1",
		Timestamp: time.Now().UTC(),
	})

	// Method checks & query validation.
	if r := covAPIDo(api, http.MethodDelete, "/commands", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/commands", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands?status=NOPE", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands?status=RUNNING", nil); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "cmd-cov-1") {
		t.Fatalf("unexpected filtered commands: %d %s", r.Code, r.Body.String())
	}

	// GET /commands/{id}
	if r := covAPIDo(api, http.MethodPost, "/commands/cmd-cov-1", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/cmd-cov-1", nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/missing", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}

	// GET /commands/{id}/log
	if r := covAPIDo(api, http.MethodPost, "/commands/cmd-cov-1/log", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/cmd-cov-1/log?severity=BAD", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/cmd-cov-1/log?channel=BAD", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/cmd-cov-1/log?severity=INFO&channel=OUTPUT", nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/missing/log", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}

	// POST /commands/{id}/terminate
	if r := covAPIDo(api, http.MethodGet, "/commands/cmd-cov-1/terminate", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/commands/cmd-cov-1/terminate", nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := covAPIDo(api, http.MethodPost, "/commands/missing/terminate", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/commands/cmd-cov-1/unknown", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}
}

func TestCovAPIWorktreesFilesAndValidation(t *testing.T) {
	api, agents, store, wt, _, signedIn, tmp := covAPISetup(t, true)
	_ = tmp

	// Method not allowed & invalid agentId.
	if r := covAPIDo(api, http.MethodPut, "/agent-worktrees", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodDelete, "/agent-worktrees", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/agent-worktrees/bad..id!", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees", covAPIerrReader{}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on read error, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees", strings.NewReader("{bad")); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad json, got %d", r.Code)
	}

	// parseStartRequest edge cases via POST /agent-worktrees.
	badPayloads := []string{
		`{}`,
		`{"agentId":"a1","standing":"yes"}`,
		`{"agentId":"a1"}`,
		`{"agentId":"a1","wrapperBranch":"main","env":"bad"}`,
		`{"agentId":"a1","wrapperBranch":"main","env":{"K":123}}`,
		`{"agentId":"a1","wrapperBranch":"main","harness":"NOPE"}`,
		`{"agentId":"a1","wrapperBranch":"main","surface":"NOPE"}`,
		`{"agentId":"a1","wrapperBranch":"main","mode":"NOPE"}`,
		`{"agentId":"a1","wrapperBranch":"main","entityBlocked":"nope"}`,
		`{"agentId":"a1","wrapperBranch":"main","agentConfig":"bad"}`,
		`{"agentId":"a1","wrapperBranch":"main","agentConfig":{"repositoryId":"r1"}}`,
		`{"agentId":"a1","wrapperBranch":"main","agentConfig":{"repositoryId":"r1","repositoryPath":"invalid"}}`,
		`{"agentId":"a1","wrapperBranch":"main","restorable":"nope"}`,
	}
	for _, p := range badPayloads {
		r := covAPIDo(api, http.MethodPost, "/agent-worktrees", strings.NewReader(p))
		if r.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for payload %s, got %d %s", p, r.Code, r.Body.String())
		}
	}

	// Not signed in -> 409 not-signed-in.
	*signedIn = false
	rNotSigned := covAPIDo(api, http.MethodPost, "/agent-worktrees", strings.NewReader(`{
		"agentId":"a-ns","workId":"w1","wrapperBranch":"ticket/ns","harness":"CLAUDE","mode":"CHAT","surface":"ticket.dispatch",
		"env":{"K":"V"},"entityTitle":"T","entityStatus":"OPEN","entityBlocked":false
	}`))
	if rNotSigned.Code != http.StatusConflict || !strings.Contains(rNotSigned.Body.String(), "not-signed-in") {
		t.Fatalf("expected 409 not-signed-in, got %d %s", rNotSigned.Code, rNotSigned.Body.String())
	}
	*signedIn = true

	// Successful start with agentConfig, mode=INTERACTIVE.
	startOK := covAPIDo(api, http.MethodPost, "/agent-worktrees", strings.NewReader(`{
		"agentId":"a1","workId":"PROJ-1","entityId":"PROJ-1","wrapperBranch":"ticket/t-1",
		"harness":"CLAUDE","mode":"INTERACTIVE","surface":"ticket.dispatch",
		"env":{"QITS_TOKEN":"t1"},"entityTitle":"Title","entityStatus":"OPEN","entityBlocked":true,"blockSource":"ci",
		"agentConfig":{"repositoryId":"cfg-1","repositoryPath":"proj/qits-agent-config"}
	}`))
	if startOK.Code != http.StatusOK {
		t.Fatalf("start a1 failed: %d %s", startOK.Code, startOK.Body.String())
	}

	// List includes a1.
	list := covAPIDo(api, http.MethodGet, "/agent-worktrees", nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"agentId":"a1"`) {
		t.Fatalf("unexpected list: %d %s", list.Code, list.Body.String())
	}

	// Standing agent for files route on base.
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees", strings.NewReader(`{"agentId":"stand-1","standing":true}`)); r.Code != http.StatusOK {
		t.Fatalf("standing start failed: %d %s", r.Code, r.Body.String())
	}

	// Files, content, detection, component-map on both worktree and standing agent.
	for _, id := range []string{"a1", "stand-1"} {
		for _, suffix := range []string{"/files", "/files/content?path=README.md", "/detection", "/component-map"} {
			r := covAPIDo(api, http.MethodGet, "/agent-worktrees/"+id+suffix, nil)
			if r.Code != http.StatusOK {
				t.Fatalf("GET %s%s failed: %d %s", id, suffix, r.Code, r.Body.String())
			}
		}
	}
	if r := covAPIDo(api, http.MethodGet, "/agent-worktrees/a1/files/content?path=missing.txt", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 missing file, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/agent-worktrees/missing/files", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 missing agent files, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees/a1/files", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}

	// Per-agent verb method checks & error paths.
	checks := []struct {
		method string
		path   string
		body   io.Reader
		want   int
	}{
		{http.MethodPost, "/agent-worktrees/a1", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/agent-worktrees/missing", nil, http.StatusNotFound},
		{http.MethodDelete, "/agent-worktrees/missing", nil, http.StatusNotFound},
		{http.MethodGet, "/agent-worktrees/a1/yield", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agent-worktrees/missing/yield", nil, http.StatusNotFound},
		{http.MethodGet, "/agent-worktrees/a1/interrupt", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agent-worktrees/missing/interrupt", nil, http.StatusNotFound},
		{http.MethodGet, "/agent-worktrees/a1/turn", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agent-worktrees/a1/turn", covAPIerrReader{}, http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/turn", strings.NewReader("{bad"), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/missing/turn", strings.NewReader(`{"text":"hi"}`), http.StatusNotFound},
		{http.MethodGet, "/agent-worktrees/a1/entity", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agent-worktrees/a1/entity", covAPIerrReader{}, http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/entity", strings.NewReader("{bad"), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/entity", strings.NewReader(`{}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/entity", strings.NewReader(`{"blocked":false,"title":123}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/entity", strings.NewReader(`{"blocked":false,"status":123}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/entity", strings.NewReader(`{"blocked":false,"blockSource":123}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/missing/entity", strings.NewReader(`{"blocked":false}`), http.StatusNotFound},
		{http.MethodGet, "/agent-worktrees/a1/blocked", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agent-worktrees/a1/blocked", covAPIerrReader{}, http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/blocked", strings.NewReader("{bad"), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/blocked", strings.NewReader(`{}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/blocked", strings.NewReader(`{"blocked":true,"blockSource":123}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/missing/blocked", strings.NewReader(`{"blocked":true}`), http.StatusNotFound},
		{http.MethodPost, "/agent-worktrees/a1/cleanup-check", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/agent-worktrees/a1/session-files", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agent-worktrees/a1/session-files", covAPIerrReader{}, http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/session-files", strings.NewReader("{bad"), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/a1/session-files", strings.NewReader(`{"sessionId":"s"}`), http.StatusBadRequest},
		{http.MethodPost, "/agent-worktrees/missing/session-files", strings.NewReader(`{"sessionId":"s","file":"main","offset":0,"data":"x","last":true}`), http.StatusNotFound},
		{http.MethodGet, "/agent-worktrees/a1/unknown", nil, http.StatusNotFound},
	}
	for _, tc := range checks {
		r := covAPIDo(api, tc.method, tc.path, tc.body)
		if r.Code != tc.want {
			t.Fatalf("%s %s: got %d (%s), want %d", tc.method, tc.path, r.Code, r.Body.String(), tc.want)
		}
	}

	// Interrupt outcomes: NotStarted & NotTerminal.
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees/a1/interrupt", nil); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "not started") {
		t.Fatalf("expected not-started 409, got %d %s", r.Code, r.Body.String())
	}
	// Turn on a1 succeeds.
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees/a1/turn", strings.NewReader(`{"text":"hello"}`)); r.Code != http.StatusOK {
		t.Fatalf("turn failed: %d %s", r.Code, r.Body.String())
	}
	// Switch a1's running command to CHAT so Interrupt returns NotTerminal.
	a1View, _ := agents.View("a1")
	store.Update(V(a1View.CommandID), func(c commands.Command) commands.Command {
		c.Kind = commands.CommandKindChat
		return c
	})
	if r := covAPIDo(api, http.MethodPost, "/agent-worktrees/a1/interrupt", nil); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "cannot be interrupted") {
		t.Fatalf("expected not-terminal 409, got %d %s", r.Code, r.Body.String())
	}

	// Test toAgentWorktreeJSON with dirty + unpushed + branch.
	br := "ticket/x"
	j := toAgentWorktreeJSON(AgentView{
		AgentID: "z1",
		Repositories: []RepoState{{
			Repository:      "r1",
			Path:            "",
			Branch:          &br,
			Head:            "abc",
			Dirty:           true,
			UnpushedCommits: 2,
		}},
	})
	if !j.Dirty || !j.Unpushed || len(j.Branches) != 1 {
		t.Fatalf("unexpected agentWorktreeJSON: %+v", j)
	}
	// toCleanupCheckJSON with nil slices.
	ccj := toCleanupCheckJSON(CleanupCheck{})
	if ccj.Dirty == nil || ccj.Unpushed == nil || ccj.InRelease == nil {
		t.Fatal("expected non-nil empty slices")
	}

	// Agent plugins per-agent routes.
	if r := covAPIDo(api, http.MethodGet, "/agent-plugins?agentId=missing", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing agent config tree, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodGet, "/agent-plugins?agentId=a1", nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for a1 plugins, got %d %s", r.Code, r.Body.String())
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-plugins/alpha/install?agentId=missing", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing agent config install, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-plugins/alpha/install?agentId=a1", nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for a1 plugin enable, got %d %s", r.Code, r.Body.String())
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-plugins/alpha/install", nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for shared plugin install, got %d %s", r.Code, r.Body.String())
	}
	if r := covAPIDo(api, http.MethodGet, "/agent-plugins/alpha/other", nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid plugin verb, got %d", r.Code)
	}
	if r := covAPIDo(api, http.MethodPost, "/agent-plugins", nil); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", r.Code)
	}

	// Force delete removes cached agentFiles entry.
	if r := covAPIDo(api, http.MethodDelete, "/agent-worktrees/a1?force=true", nil); r.Code != http.StatusOK {
		t.Fatalf("force delete failed: %d %s", r.Code, r.Body.String())
	}
	// Worktrees wired but agents nil -> 503 for non-files route.
	onlyWT := NewWorkspaceAPI(nil)
	onlyWT.WireWorktrees(wt, nil)
	if r := covAPIDo(onlyWT, http.MethodGet, "/agent-worktrees", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when agents nil, got %d", r.Code)
	}
}

func TestCovAPIAgentRoutesAndDomainErrors(t *testing.T) {
	api, _, _, _, _, _, _ := covAPISetup(t, false)

	// Method checks & validation on agent routes.
	cases := []struct {
		method string
		path   string
		body   io.Reader
		want   int
	}{
		{http.MethodDelete, "/agents/available", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agents/available", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/agents/sign-in", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agents/sign-in", covAPIerrReader{}, http.StatusBadRequest},
		{http.MethodPost, "/agents/sign-in", strings.NewReader("{bad"), http.StatusBadRequest},
		{http.MethodPost, "/agents/sign-in", strings.NewReader(`{"agentType":"NOPE"}`), http.StatusBadRequest},
		{http.MethodPost, "/agents/sign-in", strings.NewReader(`{"agentType":"CLAUDE"}`), http.StatusOK},
		{http.MethodPost, "/agent-sessions", nil, http.StatusMethodNotAllowed},
		{http.MethodGet, "/prompt-refinements", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/prompt-refinements", covAPIerrReader{}, http.StatusBadRequest},
		{http.MethodPost, "/prompt-refinements", strings.NewReader("{bad"), http.StatusBadRequest},
		{http.MethodPost, "/prompt-refinements", strings.NewReader(`{"transcript":"fix","preamble":"ctx"}`), http.StatusOK},
	}
	for _, tc := range cases {
		r := covAPIDo(api, tc.method, tc.path, tc.body)
		if r.Code != tc.want {
			t.Fatalf("%s %s: got %d (%s), want %d", tc.method, tc.path, r.Code, r.Body.String(), tc.want)
		}
	}

	// writeDomainError branches.
	errs := []struct {
		err  error
		want int
	}{
		{newAgentWorktreeError(http.StatusConflict, "wt conflict"), http.StatusConflict},
		{&UnknownAgentError{AgentID: "u1"}, http.StatusNotFound},
		{files.NewError(files.ErrInvalidPath, "bad path", nil), http.StatusBadRequest},
		{commands.ErrCommandNotFound, http.StatusNotFound},
		{commands.ErrInvalidCommandRequest, http.StatusBadRequest},
		{&codingagents.AgentNotSignedInError{Harness: codingagents.AgentTypeClaude}, http.StatusConflict},
		{&SessionMissingError{SessionID: "s1"}, http.StatusConflict},
		{&OffsetMismatchError{Size: 12}, http.StatusConflict},
		{errors.New("unexpected boom"), http.StatusInternalServerError},
	}
	for _, tc := range errs {
		rec := httptest.NewRecorder()
		api.writeDomainError(rec, "/test", tc.err)
		if rec.Code != tc.want {
			t.Fatalf("writeDomainError(%T): got %d (%s), want %d", tc.err, rec.Code, rec.Body.String(), tc.want)
		}
	}

	// readBodyString nil body & oversized body.
	if s, err := readBodyString(&http.Request{}); err != nil || s != "" {
		t.Fatalf("expected empty nil body, got %q %v", s, err)
	}
	big := bytes.NewReader(bytes.Repeat([]byte("a"), int(httpapi.DefaultMaxBodyBytes)+2))
	if _, err := readBodyString(&http.Request{Body: io.NopCloser(big)}); err == nil {
		t.Fatal("expected body too large error")
	}
	// objRequiredInt64 float branch & invalid.
	if n, ok := objRequiredInt64(map[string]json.RawMessage{"o": json.RawMessage(`12.0`)}, "o"); !ok || n != 12 {
		t.Fatalf("expected 12, got %d %v", n, ok)
	}
	if _, ok := objRequiredInt64(map[string]json.RawMessage{"o": json.RawMessage(`"nope"`)}, "o"); ok {
		t.Fatal("expected false for string int64")
	}
	if _, ok := objRequiredString(map[string]json.RawMessage{"s": json.RawMessage(`123`)}, "s"); ok {
		t.Fatal("expected false for non-string")
	}
	if _, ok := objRequiredBool(map[string]json.RawMessage{"b": json.RawMessage(`"x"`)}, "b"); ok {
		t.Fatal("expected false for non-bool")
	}
	if _, ok := objOptionalBool(map[string]json.RawMessage{"b": json.RawMessage(`"x"`)}, "b"); ok {
		t.Fatal("expected false for non-bool")
	}
	if _, ok := objNullableString(map[string]json.RawMessage{"s": json.RawMessage(`123`)}, "s"); ok {
		t.Fatal("expected false for non-string")
	}
}
