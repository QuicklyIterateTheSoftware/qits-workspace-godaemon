package workspacemode

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// personTerminal is an AgentCommands whose terminal has a person's input line.
type personTerminal struct {
	*covARFakeAgentCommands
	mu    sync.Mutex
	draft bool
	typed []string
}

func (p *personTerminal) SendKeystrokesUnlessDraft(_, text string) commands.GuardedInput {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draft {
		return commands.GuardedInputHeldForDraft
	}
	p.typed = append(p.typed, text)
	return commands.GuardedInputWritten
}

func (p *personTerminal) setDraft(draft bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.draft = draft
}

func (p *personTerminal) awaitTyped(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for range 250 {
		p.mu.Lock()
		got = slices.Clone(p.typed)
		p.mu.Unlock()
		if slices.Equal(got, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("typed %q, want %q", got, want)
}

func adhocRuntime(t *testing.T) (*AgentRuntime, *personTerminal, covARRepoFixture) {
	t.Helper()
	fx := covARSetupRepo(t)
	fake := &covARFakeAgentCommands{}
	rt, store, _, _, _ := covARNewHarness(t, fx, fake, nil, true)
	fake.store = store
	terminal := &personTerminal{covARFakeAgentCommands: fake}
	rt.commands = terminal
	rt.heldTurnRetry = 10 * time.Millisecond
	rt.terminalTurns.timeout = time.Hour
	return rt, terminal, fx
}

func (r *AgentRuntime) hook(commandID, event, state string, awaiting *bool) {
	r.Tag(AgentActivity{CommandID: S(commandID), HookEvent: S(event), State: S(state), AwaitingInput: awaiting})
}

func endCommand(t *testing.T, store *commands.CommandStore, id string) {
	t.Helper()
	cmd, ok := store.Find(id)
	if !ok {
		t.Fatalf("no command %s", id)
	}
	cmd.Status = commands.CommandStatusExited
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
	if err != nil || view.WorkID != nil || !view.Adhoc || len(view.Repositories) != 1 || V(view.Repositories[0].Branch) != "external/one" {
		t.Fatalf("view %+v %v", view, err)
	}
	if again, err := rt.Start(adhocStart("one")); err != nil || again.Launched || again.CommandID != one.CommandID {
		t.Fatalf("a second start: %+v %v", again, err)
	}

	// The daemon came up again: only the metadata is known.
	delete(rt.agents, "one")
	view, err = rt.View("one")
	if err != nil || view.WorkID != nil || !view.Adhoc || view.HarnessRunning || view.SessionID == nil {
		t.Fatalf("view after a restart %+v %v", view, err)
	}
	covARWriteSessionFile(t, rt, one.Path, *one.SessionID)
	if resumed, err := rt.Start(adhocStart("one")); err != nil || !resumed.Resumed || V(resumed.SessionID) != *one.SessionID {
		t.Fatalf("resume %+v %v", resumed, err)
	}

	if err := os.WriteFile(filepath.Join(one.Path, "new.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if check, err := rt.CleanupCheck("one"); err != nil || check.Clean() || check.Busy {
		t.Fatalf("cleanup check %+v %v", check, err)
	}
	if refused, err := rt.Remove("one", false); err != nil || refused == nil {
		t.Fatalf("removal lost work: %+v %v", refused, err)
	}
	if refused, err := rt.Remove("two", false); err != nil || refused != nil {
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
	req.Surface = codingagents.AgentSurfaceWorkspaceChat // a surface with a Remote Control name
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(terminal.lastScript, "qits workspace.chat") {
		t.Fatalf("the session's name without an item: %s", terminal.lastScript)
	}
	req.WorkID, req.EntityID = "qits-7", "qits-7"
	req.Entity = &codingagents.EntityFacts{Title: "A title"}
	if again, err := rt.Start(req); err != nil || again.Launched || again.CommandID != started.CommandID {
		t.Fatalf("%+v %v", again, err)
	}
	if view, _ := rt.View("one"); V(view.WorkID) != "qits-7" {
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

func TestAdhocAgentTurnsWaitForThePersonsInputLine(t *testing.T) {
	rt, terminal, _ := adhocRuntime(t)
	started, err := rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	turn := func(text string, held bool) {
		t.Helper()
		said, err := rt.Turn("one", text)
		if err != nil || !said.Delivered || said.Restarted || said.Held != held || said.Kind != "TERMINAL" {
			t.Fatalf("%s: %+v %v", text, said, err)
		}
	}
	turn("while it starts", true)
	time.Sleep(50 * time.Millisecond)
	terminal.awaitTyped(t)
	rt.hook(started.CommandID, "SessionStart", StateIdle, nil)
	terminal.awaitTyped(t, "while it starts")

	terminal.setDraft(true)
	turn("during a draft", true)
	turn("after it", true)
	time.Sleep(50 * time.Millisecond)
	terminal.awaitTyped(t, "while it starts")
	terminal.setDraft(false)
	terminal.awaitTyped(t, "while it starts", "during a draft", "after it")

	rt.hook(started.CommandID, "Notification", StateWaiting, boolPtr(true))
	turn("during a dialog", true)
	time.Sleep(50 * time.Millisecond)
	terminal.awaitTyped(t, "while it starts", "during a draft", "after it")
	rt.hook(started.CommandID, "Stop", StateIdle, boolPtr(true))
	terminal.awaitTyped(t, "while it starts", "during a draft", "after it", "during a dialog")

	rt.hook(started.CommandID, "Notification", StateWaiting, nil) // idle_prompt opens no dialog
	turn("while it idles", false)
}

func TestAdhocAgentKeepsHeldTurnsForTheNextSession(t *testing.T) {
	rt, terminal, _ := adhocRuntime(t)
	started, err := rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first", "second"} {
		if _, err := rt.Turn("one", text); err != nil {
			t.Fatal(err)
		}
	}
	endCommand(t, rt.store, started.CommandID)
	time.Sleep(50 * time.Millisecond) // the retry ends with the harness

	terminal.launchErr = errors.New("no")
	if _, err := rt.Turn("one", "third"); err == nil {
		t.Fatal("no error")
	}
	terminal.launchErr = nil
	said, err := rt.Turn("one", "third")
	if err != nil || !said.Restarted || !said.Held {
		t.Fatalf("%+v %v", said, err)
	}
	if !strings.Contains(terminal.lastScript, "'first'") {
		t.Fatalf("the oldest turn opens the session: %s", terminal.lastScript)
	}
	rt.hook(said.CommandID, "SessionStart", StateIdle, nil)
	terminal.awaitTyped(t, "second", "third")

	// A removed agent's and a closed daemon's held turns are not typed.
	terminal.setDraft(true)
	if _, err := rt.Turn("one", "never"); err != nil {
		t.Fatal(err)
	}
	rt.Close()
	terminal.setDraft(false)
	time.Sleep(50 * time.Millisecond)
	terminal.awaitTyped(t, "second", "third")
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
	rt, terminal, _ := adhocRuntime(t)
	started, err := rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Turn("one", "waiting"); err != nil {
		t.Fatal(err)
	}
	endCommand(t, rt.store, started.CommandID)
	req := adhocStart("one")
	req.Mode = codingagents.AgentLaunchModeChat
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
			terminal.awaitTyped(t)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the chat got %q", proto.prompt())
}

func TestAdhocStartRequest(t *testing.T) {
	req, err := parseStartRequest(`{"agentId":"a","wrapperBranch":"external/a","adhoc":true}`)
	if err != nil || !req.Adhoc || req.WorkID != "" {
		t.Fatalf("%+v %v", req, err)
	}
	if _, err := parseStartRequest(`{"agentId":"a","wrapperBranch":"external/a","adhoc":"yes"}`); err == nil {
		t.Fatal("a word is no boolean")
	}
	if _, err := parseStartRequest(`{"agentId":"a","adhoc":true}`); err == nil {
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
	if got := call(http.MethodGet, "/agent-worktrees/person", ""); string(got["adhoc"]) != "true" || string(got["workId"]) != "null" {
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
