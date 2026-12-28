package workspacemode

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func adhocRuntime(t *testing.T) (*AgentRuntime, *covARFakeAgentCommands, covARRepoFixture) {
	t.Helper()
	fx := covARSetupRepo(t)
	fake := &covARFakeAgentCommands{}
	rt, store, _, _, _ := covARNewHarness(t, fx, fake, nil, true)
	fake.store = store
	rt.heldTurnRetry = 10 * time.Millisecond
	rt.terminalTurns.timeout = time.Hour
	return rt, fake, fx
}

func endCommand(t *testing.T, store *commands.CommandStore, id string) {
	t.Helper()
	cmd, ok := store.Find(id)
	if !ok {
		t.Fatalf("no command %s", id)
	}
	cmd.Status = apigen.CommandStatusExited
	store.Put(cmd)
}

func adhocStart(id string) AgentStartRequest {
	return AgentStartRequest{AgentID: id, WrapperBranch: "external/" + id, Adhoc: true, Env: map[string]string{"QITS_TOKEN": "tok"}}
}

func TestAdhocAgentStartsWithoutWorkInAWorktreeOfItsOwn(t *testing.T) {
	rt, terminal, fx := adhocRuntime(t)
	one, err := rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	two, err := rt.Start(adhocStart("two"))
	if err != nil {
		t.Fatal(err)
	}
	if one.Path != filepath.Join(fx.agentsRoot, "one", "wrapper") || two.Path != filepath.Join(fx.agentsRoot, "two", "wrapper") {
		t.Fatalf("worktrees %s and %s", one.Path, two.Path)
	}
	if terminal.lastChat || !terminal.lastInteractive {
		t.Fatal("an ad-hoc agent is a terminal session unless its start says otherwise")
	}
	if _, has := terminal.lastEnv[WorkIDEnvVar]; has || terminal.lastEnv[AgentIDEnvVar] != "two" {
		t.Fatalf("env %v", terminal.lastEnv)
	}
	if strings.Contains(terminal.lastScript, "You are orchestrating this run") {
		t.Fatal("a person's agent has the prompt of an unattended run")
	}
	view, err := rt.View("one")
	if err != nil || view.WorkQualifiedID != nil || !view.Adhoc || len(view.Repositories) != 1 || V(view.Repositories[0].Branch) != "external/one" {
		t.Fatalf("view %+v %v", view, err)
	}
	if again, err := rt.Start(adhocStart("one")); err != nil || again.Launched || again.CommandID != one.CommandID {
		t.Fatalf("a second start: %+v %v", again, err)
	}

	// The daemon came up again: only the metadata is known.
	delete(rt.agents, "one")
	view, err = rt.View("one")
	if err != nil || view.WorkQualifiedID != nil || !view.Adhoc || view.HarnessRunning || view.SessionID == nil {
		t.Fatalf("view after a restart %+v %v", view, err)
	}
	covARWriteSessionFile(t, rt, one.Path, *one.SessionID)
	if resumed, err := rt.Start(adhocStart("one")); err != nil || !resumed.Resumed || V(resumed.SessionID) != *one.SessionID {
		t.Fatalf("resume %+v %v", resumed, err)
	}

	if err := os.WriteFile(filepath.Join(one.Path, "new.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if check, err := rt.CleanupCheck("one", nil); err != nil || check.Clean() || check.Busy {
		t.Fatalf("cleanup check %+v %v", check, err)
	}
	if refused, err := rt.Remove("one", false, nil); err != nil || refused == nil {
		t.Fatalf("removal lost work: %+v %v", refused, err)
	}
	if refused, err := rt.Remove("two", false, nil); err != nil || refused != nil {
		t.Fatalf("removal %+v %v", refused, err)
	}
}

func TestAdhocAgentRefusals(t *testing.T) {
	rt, _, _ := adhocRuntime(t)
	both, plain, noBranch := adhocStart("one"), adhocStart("one"), adhocStart("one")
	both.Standing, plain.Adhoc, noBranch.WrapperBranch = true, false, ""
	for name, req := range map[string]AgentStartRequest{"standing": both, "no work": plain, "no branch": noBranch} {
		var refused *AgentWorktreeError
		if _, err := rt.Start(req); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAdhocAgentGetsAWorkItemLater(t *testing.T) {
	rt, terminal, _ := adhocRuntime(t)
	req := adhocStart("one")
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(terminal.lastScript, "--remote-control 'one'") {
		t.Fatalf("the session's name without an item: %s", terminal.lastScript)
	}
	req.WorkID, req.EntityID = "qits-7", "qits-7"
	req.Entity = &codingagents.EntityFacts{Title: "A title"}
	if again, err := rt.Start(req); err != nil || again.Launched || again.CommandID != started.CommandID {
		t.Fatalf("%+v %v", again, err)
	}
	if view, _ := rt.View("one"); V(view.WorkQualifiedID) != "qits-7" {
		t.Fatalf("view %+v", view)
	}
	endCommand(t, rt.store, started.CommandID)
	if _, err := rt.Start(req); err != nil {
		t.Fatal(err)
	}
	if terminal.lastEnv[WorkIDEnvVar] != "qits-7" || !strings.Contains(terminal.lastScript, "qits-7 A title") {
		t.Fatalf("the next session does not know its item: %s", terminal.lastScript)
	}
}

// turnRecorder is a chat that remembers its last user turn.
type turnRecorder struct {
	mu   sync.Mutex
	last string
}

func (p *turnRecorder) Start(commands.ChatWire, func()) {}
func (p *turnRecorder) Rename(string) bool              { return false }
func (p *turnRecorder) Close() error                    { return nil }
func (p *turnRecorder) SendUser(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = text
}

func (p *turnRecorder) prompt() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}

func TestHeldTurnsReachAnAgentStartedAgainAsAChat(t *testing.T) {
	rt, _, _ := adhocRuntime(t)
	started, err := rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Turn("one", "waiting"); err != nil {
		t.Fatal(err)
	}
	endCommand(t, rt.store, started.CommandID)
	req := adhocStart("one")
	req.Mode = apigen.AgentLaunchModeChat
	chat, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	proto := &turnRecorder{}
	if _, err := rt.registry.StartChat(commands.CommandSpec{ID: chat.CommandID, Script: "exec cat"}, func(p commands.ChatProcess, _ string) commands.ChatProtocol {
		return proto
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.registry.TerminateAll)
	for range 250 {
		if proto.prompt() == "waiting" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the chat got %q", proto.prompt())
}

func TestAdhocStartRequest(t *testing.T) {
	req, err := parseStartRequest(membersOf(t, `{"agentId":"a","wrapperBranch":"external/a","adhoc":true}`))
	if err != nil || !req.Adhoc || req.WorkID != "" {
		t.Fatalf("%+v %v", req, err)
	}
	if _, err := parseStartRequest(membersOf(t, `{"agentId":"a","wrapperBranch":"external/a","adhoc":"yes"}`)); err == nil {
		t.Fatal("a word is no boolean")
	}
	if _, err := parseStartRequest(membersOf(t, `{"agentId":"a","adhoc":true}`)); err == nil {
		t.Fatal("an ad-hoc agent needs a branch")
	}
}

func TestOnlyAdhocAnswersNameTheNewFields(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(NewAgentWorktrees(fx.base, fx.agentsRoot, "wrapper"), nil)
	api.WireAgents(rt, nil, nil, nil, nil, nil, "", nil)
	call := func(method, path, body string) map[string]json.RawMessage {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		var out map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
		return out
	}
	call(http.MethodPost, "/agent-worktrees", `{"agentId":"person","wrapperBranch":"external/person","adhoc":true}`)
	call(http.MethodPost, "/agent-worktrees", `{"agentId":"work","workId":"qits-1","wrapperBranch":"ticket/qits-1"}`)
	if got := call(http.MethodGet, "/agent-worktrees/person", ""); string(got["adhoc"]) != "true" || string(got["workQualifiedId"]) != "null" {
		t.Fatalf("%s", got)
	}
	if got := call(http.MethodPost, "/agent-worktrees/person/turn", `{"text":"hi"}`); string(got["held"]) != "true" {
		t.Fatalf("%s", got)
	}
	if got := call(http.MethodGet, "/agent-worktrees/work", ""); got["adhoc"] != nil {
		t.Fatalf("%s", got)
	}
	raw, err := os.ReadFile(filepath.Join(fx.agentsRoot, "work", AgentMetadataFile))
	if err != nil || strings.Contains(string(raw), "adhoc") {
		t.Fatalf("%s %v", raw, err)
	}
}

// membersOf are the members of a request's body.
func membersOf(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestAdhocAgyAgentEnablesRemoteControlInInteractiveAndChatModes(t *testing.T) {
	rt, fake, _ := adhocRuntime(t)
	req := adhocStart("agy-one")
	req.Harness = apigen.AgentTypeAgy
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fake.lastScript, " --remote-control") || strings.Contains(fake.lastScript, "--remote-control '") {
		t.Fatalf("interactive ad-hoc AGY script missing boolean --remote-control:\n%s", fake.lastScript)
	}

	endCommand(t, rt.store, started.CommandID)
	req.Mode = apigen.AgentLaunchModeChat
	if _, err := rt.Start(req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fake.lastScript, " --remote-control") || strings.Contains(fake.lastScript, "--remote-control '") {
		t.Fatalf("chat ad-hoc AGY script missing boolean --remote-control:\n%s", fake.lastScript)
	}
}

// A work agent's Antigravity is refused where it would ask for its terms, by that name, and its host can say that they
// are accepted (qits-5626).
func TestAnAntigravityStartIsRefusedByNameWhereItAsksForItsTerms(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(NewAgentWorktrees(fx.base, fx.agentsRoot, "wrapper"), nil)
	api.WireAgents(rt, nil, nil, nil, nil, nil, "", nil)
	start := func(more string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-worktrees", strings.NewReader(
			`{"agentId":"work","workId":"qits-1","wrapperBranch":"ticket/qits-1","harness":"AGY","mode":"INTERACTIVE"`+more+`}`)))
		return rec
	}
	if rec := start(""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"message":"Antigravity asks for its terms`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := start(`,"agyTermsAccepted":"yes"`); rec.Code != http.StatusBadRequest {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := start(`,"agyTermsAccepted":true`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	raw, err := os.ReadFile(filepath.Join(rt.claudeMount, ".gemini", "antigravity-cli", "cache", "onboarding.json"))
	if err != nil || !strings.Contains(string(raw), `"onboardingComplete": true`) {
		t.Fatalf("%s %v", raw, err)
	}
}
