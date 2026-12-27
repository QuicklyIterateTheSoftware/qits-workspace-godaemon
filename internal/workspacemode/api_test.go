package workspacemode

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

type fakeProcessRunner struct {
	exec func(argv []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error)
}

func (f fakeProcessRunner) Exec(argv []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error) {
	if f.exec != nil {
		return f.exec(argv, cwd, env, timeout)
	}
	return codingagents.ProcessResult{ExitCode: 0}, nil
}

func TestHarnessAuthOverlayTTLAndInvalidation(t *testing.T) {
	probes := 0
	signedIn := false
	now := time.Unix(1000, 0)
	boot := []codingagents.HarnessCapabilities{
		codingagents.ShippedHarnessCapabilities(apigen.AgentTypeClaude, "boot"),
	}
	auth := codingagents.NewAgentAuthStatus(fakeProcessRunner{
		exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			probes++
			if signedIn {
				return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
			}
			return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":false}`}, nil
		},
	}, t.TempDir(), t.TempDir())

	overlay := NewHarnessAuthOverlayWithClock(func() []codingagents.HarnessCapabilities { return boot }, auth, 10*time.Second, func() time.Time { return now })

	r1 := overlay.Get()
	if r1[0].Authenticated || probes != 1 {
		t.Fatalf("expected unauthenticated & 1 probe, got auth=%v probes=%d", r1[0].Authenticated, probes)
	}
	// Within TTL: cached.
	signedIn = true
	now = now.Add(5 * time.Second)
	r2 := overlay.Get()
	if r2[0].Authenticated || probes != 1 {
		t.Fatalf("expected cached answer within TTL, got auth=%v probes=%d", r2[0].Authenticated, probes)
	}
	// Invalidate forces live re-probe immediately.
	overlay.Invalidate()
	r3 := overlay.Get()
	if !r3[0].Authenticated || probes != 2 {
		t.Fatalf("expected live authenticated after invalidate, got auth=%v probes=%d", r3[0].Authenticated, probes)
	}
	// Past TTL re-probes again.
	now = now.Add(11 * time.Second)
	_ = overlay.Get()
	if probes != 3 {
		t.Fatalf("expected re-probe past TTL, got probes=%d", probes)
	}
}

func TestWorkspaceAPIRoutesAndGoldenShapes(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsRoot := filepath.Join(tmp, "agents")
	claudeMount := filepath.Join(tmp, "claude")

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

	signedIn := true
	procs := fakeProcessRunner{
		exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
			if len(argv) >= 2 && argv[0] == "claude" && argv[1] == "auth" {
				if signedIn {
					return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":true}`}, nil
				}
				return codingagents.ProcessResult{ExitCode: 0, Stdout: `{"loggedIn":false}`}, nil
			}
			return codingagents.ProcessResult{ExitCode: 0, Stdout: "refined prompt"}, nil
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
		Commands:    shared,
		ClaudeMount: claudeMount,
		Factory: func(seat AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(seat.Commands, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, "")
		},
	})
	defer agents.Close()

	api := NewWorkspaceAPI(nil)
	// Before wiring -> 503.
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent-worktrees", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when unwired, got %d", rec.Code)
	}

	api.WireWorktrees(wt, nil)
	api.WireCommands(cmdSvc, reg, wsCtx)
	api.WireAgents(
		agents,
		codingagents.NewAgentLaunchService(shared, auth, transcripts, tail, defaults, mcp, wsCtx, claudeMount, 13337, ""),
		codingagents.NewAgentSessionQueryService(store, sessStore),
		plugins,
		codingagents.NewPromptRefinementService(procs, wsCtx, defaults, claudeMount, tmp),
		defaults,
		"contract",
		func() []codingagents.HarnessCapabilities {
			return []codingagents.HarnessCapabilities{codingagents.ShippedHarnessCapabilities(apigen.AgentTypeClaude, "")}
		},
	)

	doReq := func(method, target, body string) *httptest.ResponseRecorder {
		r := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		api.ServeHTTP(r, req)
		return r
	}

	// GET /agents/available matches golden master fields.
	av := doReq(http.MethodGet, "/agents/available", "")
	if av.Code != http.StatusOK {
		t.Fatalf("GET /agents/available: %d %s", av.Code, av.Body.String())
	}
	var avMap map[string]any
	_ = json.Unmarshal(av.Body.Bytes(), &avMap)
	if avMap["reportedBy"] != "qits-workspace-daemon" || avMap["defaultAgent"] != "CLAUDE" || avMap["imageVersion"] != "contract" {
		t.Fatalf("unexpected /agents/available: %s", av.Body.String())
	}

	// GET /agent-worktrees empty -> JSON array [].
	list := doReq(http.MethodGet, "/agent-worktrees", "")
	if list.Code != http.StatusOK || list.Body.String() != "[]" {
		t.Fatalf("expected [], got %d %q", list.Code, list.Body.String())
	}

	// Unknown agent cleanup-check -> 404 {"message":...}
	cc404 := doReq(http.MethodGet, "/agent-worktrees/a1/cleanup-check", "")
	if cc404.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d %s", cc404.Code, cc404.Body.String())
	}

	// Create worktree directly and verify files, dirty cleanup-check, 409 delete, force delete.
	dir, err := wt.Ensure("a1", "ticket/t-1")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("wip"), 0o644)

	cc := doReq(http.MethodGet, "/agent-worktrees/a1/cleanup-check", "")
	if cc.Code != http.StatusOK {
		t.Fatalf("cleanup-check failed: %d %s", cc.Code, cc.Body.String())
	}
	var ccMap map[string]any
	_ = json.Unmarshal(cc.Body.Bytes(), &ccMap)
	if ccMap["clean"] != false || ccMap["delivered"] != false || ccMap["busy"] != false {
		t.Fatalf("unexpected cleanup-check shape: %s", cc.Body.String())
	}

	inBase := filepath.Join(wt.base, "in-base.txt")
	writeTestFile(t, inBase, "")
	for query, want := range map[string][2]bool{"": {true, false}, "?whole=true": {true, true}, "?whole=false": {false, false}, "?whole=maybe": {true, false}} {
		for method, path := range map[string]string{http.MethodGet: "/agent-worktrees/a1/cleanup-check", http.MethodDelete: "/agent-worktrees/a1"} {
			said := doReq(method, path+query, "").Body.String()
			if base, whole := strings.Contains(said, `"`+wt.base+`"`), strings.Contains(said, `"whole":true`); base != want[0] || whole != want[1] {
				t.Fatalf("%s %s: %s", method, query, said)
			}
		}
	}
	_ = os.Remove(inBase)

	delRefused := doReq(http.MethodDelete, "/agent-worktrees/a1", "")
	if delRefused.Code != http.StatusConflict {
		t.Fatalf("expected 409 on dirty delete, got %d %s", delRefused.Code, delRefused.Body.String())
	}

	filesRes := doReq(http.MethodGet, "/agent-worktrees/a1/files", "")
	if filesRes.Code != http.StatusOK {
		t.Fatalf("files listing failed: %d %s", filesRes.Code, filesRes.Body.String())
	}

	// Restorable start with missing session -> 409 session-missing.
	startRes := doReq(http.MethodPost, "/agent-worktrees", `{
		"agentId":"a1","workId":"proj-1","wrapperBranch":"ticket/t-1",
		"harness":"CLAUDE","sessionId":"00000000-0000-4000-8000-000000000100","restorable":true
	}`)
	if startRes.Code != http.StatusConflict {
		t.Fatalf("expected 409 session-missing, got %d %s", startRes.Code, startRes.Body.String())
	}
	var sm map[string]any
	_ = json.Unmarshal(startRes.Body.Bytes(), &sm)
	if sm["error"] != "session-missing" {
		t.Fatalf("expected error=session-missing, got %s", startRes.Body.String())
	}

	// POST /agent-worktrees/a1/session-files restores the file.
	sfRes := doReq(http.MethodPost, "/agent-worktrees/a1/session-files", `{
		"sessionId":"00000000-0000-4000-8000-000000000100","file":"main","offset":0,"data":"{\"ok\":true}\n","last":true
	}`)
	if sfRes.Code != http.StatusOK {
		t.Fatalf("session-files failed: %d %s", sfRes.Code, sfRes.Body.String())
	}

	// POST /agent-worktrees/a1/interrupt with no running harness -> 409 {"error":"The agent has no running harness."}
	intRes := doReq(http.MethodPost, "/agent-worktrees/a1/interrupt", "")
	if intRes.Code != http.StatusConflict || intRes.Body.String() != `{"error":"The agent has no running harness."}` {
		t.Fatalf("unexpected interrupt 409: %d %q", intRes.Code, intRes.Body.String())
	}

	// POST /agent-worktrees/a1/turn blank -> 400
	turn400 := doReq(http.MethodPost, "/agent-worktrees/a1/turn", `{"text":"   "}`)
	if turn400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blank turn, got %d", turn400.Code)
	}

	// POST /agent-worktrees/a1/entity preserves explicit nulls for title/status/blockSource.
	entRes := doReq(http.MethodPost, "/agent-worktrees/a1/entity", `{"blocked":false}`)
	if entRes.Code != http.StatusOK || entRes.Body.String() != `{"title":null,"status":null,"blocked":false,"blockSource":null,"renamed":0}` {
		t.Fatalf("unexpected entity response: %d %q", entRes.Code, entRes.Body.String())
	}

	// POST /agent-worktrees/a1/blocked
	blkRes := doReq(http.MethodPost, "/agent-worktrees/a1/blocked", `{"blocked":true}`)
	if blkRes.Code != http.StatusOK || blkRes.Body.String() != `{"blocked":true,"renamed":0}` {
		t.Fatalf("unexpected blocked response: %d %q", blkRes.Code, blkRes.Body.String())
	}

	// POST /agent-worktrees/a1/yield
	yldRes := doReq(http.MethodPost, "/agent-worktrees/a1/yield", "")
	if yldRes.Code != http.StatusOK || yldRes.Body.String() != `{"agentId":"a1","yielded":false}` {
		t.Fatalf("unexpected yield response: %d %q", yldRes.Code, yldRes.Body.String())
	}

	// GET /agent-worktrees/a1 verifies null fields are present.
	getRes := doReq(http.MethodGet, "/agent-worktrees/a1", "")
	if getRes.Code != http.StatusOK {
		t.Fatalf("GET /agent-worktrees/a1: %d %s", getRes.Code, getRes.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(getRes.Body.Bytes(), &gm)
	for _, key := range []string{"agentId", "workQualifiedId", "wrapperBranch", "path", "harnessRunning", "commandId", "sessionId", "branches", "dirty", "unpushed"} {
		if _, exists := gm[key]; !exists {
			t.Fatalf("missing key %q in AgentWorktree JSON: %s", key, getRes.Body.String())
		}
	}

	// Force delete removes the worktree.
	delOK := doReq(http.MethodDelete, "/agent-worktrees/a1?force=true", "")
	if delOK.Code != http.StatusOK || delOK.Body.String() != `{"agentId":"a1","removed":true}` {
		t.Fatalf("unexpected force delete response: %d %q", delOK.Code, delOK.Body.String())
	}

	// Commands, sessions, plugins, prompt-refinements smoke checks.
	if r := doReq(http.MethodGet, "/commands", ""); r.Code != http.StatusOK || r.Body.String() != `{"entries":[]}` {
		t.Fatalf("unexpected /commands: %d %q", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodGet, "/agent-sessions", ""); r.Code != http.StatusOK || r.Body.String() != `{"sessions":[]}` {
		t.Fatalf("unexpected /agent-sessions: %d %q", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodGet, "/agent-plugins", ""); r.Code != http.StatusOK || r.Body.String() != `{"installed":[]}` {
		t.Fatalf("unexpected /agent-plugins: %d %q", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodPost, "/prompt-refinements", `{"transcript":"um fix login"}`); r.Code != http.StatusOK {
		t.Fatalf("unexpected /prompt-refinements: %d %q", r.Code, r.Body.String())
	}
}

// A 404 that says the daemon holds nothing of the agent, or has not started it, has a code beside its
// message (qits-4385). The two are apart: an agent that is only not started may have worktrees with
// unsaved work, so its code never says the agent is gone.
func TestAMissingAgentIsNamedByItsCode(t *testing.T) {
	api, _, _, _, _, _, _ := covAPISetup(t, true)
	notStarted := "Agent gone is not started in this workspace; POST agent-worktrees starts it"
	for _, tc := range []struct{ method, path, body, code, message string }{
		{http.MethodGet, "/bad..id!", "", "NO_SUCH_AGENT", "No such agent"},
		{http.MethodGet, "/gone/files", "", "NO_SUCH_AGENT", "No such agent"},
		{http.MethodGet, "/gone", "", "NO_SUCH_AGENT", notStarted},
		{http.MethodDelete, "/gone", "", "NO_SUCH_AGENT", notStarted},
		{http.MethodGet, "/gone/cleanup-check", "", "NO_SUCH_AGENT", notStarted},
		{http.MethodPost, "/gone/turn", `{"text":"hi"}`, "AGENT_NOT_STARTED", notStarted},
		{http.MethodPost, "/gone/entity", `{"blocked":false}`, "AGENT_NOT_STARTED", notStarted},
		{http.MethodPost, "/gone/blocked", `{"blocked":true}`, "AGENT_NOT_STARTED", notStarted},
		{http.MethodPost, "/gone/yield", "", "AGENT_NOT_STARTED", notStarted},
		{http.MethodPost, "/gone/interrupt", "", "AGENT_NOT_STARTED", notStarted},
	} {
		r := covAPIDo(api, tc.method, "/agent-worktrees"+tc.path, strings.NewReader(tc.body))
		var got map[string]any
		if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if r.Code != http.StatusNotFound || len(got) != 2 || got["code"] != tc.code || got["message"] != tc.message {
			t.Errorf("%s %s = %d %v, want 404 %s %q", tc.method, tc.path, r.Code, got, tc.code, tc.message)
		}
	}
	if r := covAPIDo(api, http.MethodGet, "/nope", nil); r.Code != http.StatusNotFound || strings.Contains(r.Body.String(), "code") {
		t.Errorf("no such endpoint = %d %s, want no code", r.Code, r.Body.String())
	}
}
