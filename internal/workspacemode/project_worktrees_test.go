package workspacemode

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// manyProjects is a filled workspace of the project "whole" beside "other". Both wrappers have the repositories
// part and, in it, nested at the same paths, with the same commits. The daemon's parts are made by restart.
type manyProjects struct {
	*filledWorkspace
	fx   covARRepoFixture
	rt   *AgentRuntime
	api  *WorkspaceAPI
	sync *OriginSync
	sent []Message
	// bases is where the other projects are looked for; "" for a workspace that was not filled.
	bases string
}

const itsBranch = "epic/whole-1"

func newManyProjects(t *testing.T) *manyProjects {
	t.Helper()
	x := &manyProjects{filledWorkspace: newFilledWorkspace(t), fx: covARSetupRepo(t)}
	for _, repo := range []string{"part", "nested"} {
		if err := os.CopyFS(filepath.Join(x.git, "p-2", repo), os.DirFS(filepath.Join(x.git, "p-1", repo))); err != nil {
			t.Fatal(err)
		}
	}
	x.push("p-2/other-other", func(w string) { x.addSubmodule(w, "part", "components/part") })
	runTestGit(t, x.path("other"), "pull", "--quiet")
	runTestGit(t, x.path("other"), "-c", "protocol.file.allow=always", "submodule", "--quiet", "update", "--init", "--recursive")
	x.fx.base, x.fx.agentsRoot, x.bases = x.path("whole"), filepath.Join(x.ws, "agents"), x.path()
	x.restart()
	return x
}

// restart makes the daemon's parts anew: they know only what is on the disk.
func (x *manyProjects) restart() {
	x.t.Helper()
	x.rt, _, _, _, _ = covARNewHarness(x.t, x.fx, nil, nil, false)
	own := NewAgentWorktrees(x.path("whole"), x.fx.agentsRoot, "whole-whole")
	own.Filled()
	x.rt.worktrees, x.rt.projects = own, NewProjectWorktrees(own, "whole", x.bases, "file://"+x.git, nil)
	x.api = NewWorkspaceAPI(nil)
	x.api.WireWorktrees(own, nil)
	x.api.agents = x.rt
	x.sync = NewOriginSync(OriginSyncConfig{Worktrees: own, Projects: x.rt.projects, AutoPush: true, MaxAttempts: 1,
		Emit:             func(m Message) { x.sent = append(x.sent, m) },
		AgentEnvironment: func(string) (map[string]string, bool) { return map[string]string{AgentCredentialEnv: "a-token"}, true }})
}

func (x *manyProjects) begin(projects ...string) AgentStarted {
	x.t.Helper()
	started, err := x.rt.Start(AgentStartRequest{AgentID: "agent-1", WorkID: "w-1", WrapperBranch: itsBranch, Projects: projects})
	if err != nil {
		x.t.Fatal(err)
	}
	return started
}

func (x *manyProjects) agent(parts ...string) string {
	return filepath.Join(append([]string{x.fx.agentsRoot, "agent-1"}, parts...)...)
}

func (x *manyProjects) put(agentID, body string) (int, string) {
	x.t.Helper()
	rec := covAPIDo(x.api, http.MethodPut, "/agent-worktrees/"+agentID+"/projects", strings.NewReader(body))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

// commit commits on a branch of its own in the agent's checkout at dir. Two in the same state get the same id.
func (x *manyProjects) commit(dir string) string {
	x.t.Helper()
	x.t.Setenv("GIT_AUTHOR_DATE", "2026-12-27T10:00:00Z")
	x.t.Setenv("GIT_COMMITTER_DATE", "2026-12-27T10:00:00Z")
	if on := strings.TrimSpace(runTestGit(x.t, dir, "branch", "--show-current")); on == "" {
		runTestGit(x.t, dir, "switch", "--quiet", "-c", itsBranch+"-part")
	}
	writeTestFile(x.t, filepath.Join(dir, "work.txt"), "work\n")
	runTestGit(x.t, dir, "add", "work.txt")
	runTestGit(x.t, dir, "commit", "--quiet", "-m", "work")
	return x.head(dir)
}

func (x *manyProjects) check() CleanupCheck {
	x.t.Helper()
	check, err := x.rt.CleanupCheck("agent-1", nil)
	if err != nil {
		x.t.Fatal(err)
	}
	return check
}

func (x *manyProjects) branch(dir string) string {
	x.t.Helper()
	return strings.TrimSpace(runTestGit(x.t, dir, "branch", "--show-current"))
}

func TestAStartMakesTheWorktreesOfOtherProjects(t *testing.T) {
	x := newManyProjects(t)
	// Nothing has fetched the other project since the workspace was filled.
	newest := x.push("p-2/part", newFile(t))
	started := x.begin("other", "other", "whole")
	if started.Path != x.agent("whole-whole") || len(started.Missing) != 0 {
		t.Errorf("the harness starts in %s, missing %+v", started.Path, started.Missing)
	}
	wrapper, part := x.agent("other-other"), x.agent("other-other", "components/part")
	if x.branch(wrapper) != itsBranch || x.branch(part) != "" || x.head(part) != newest || !there(filepath.Join(part, "webui/README.md")) {
		t.Errorf("wrapper on %q, part on %q at %s", x.branch(wrapper), x.branch(part), x.head(part))
	}
	// The guard names the branch of that project's wrapper.
	hook, _ := os.ReadFile(x.path("other", ".git/hooks/pre-commit"))
	if !strings.Contains(string(hook), "wrapper='other-other'") {
		t.Errorf("the guard is %q", hook)
	}
	// Once more, with work in it.
	writeTestFile(t, filepath.Join(part, "README.md"), "mine\n")
	at := x.head(wrapper)
	x.push("p-2/other-other", newFile(t))
	x.begin("other")
	if text, _ := os.ReadFile(filepath.Join(part, "README.md")); string(text) != "mine\n" || x.head(wrapper) != at {
		t.Errorf("a second start touched it: %s", text)
	}
}

func TestAnAgentWithoutOtherProjectsHasOnlyItsOwn(t *testing.T) {
	x := newManyProjects(t)
	x.begin()
	entries, _ := os.ReadDir(x.agent())
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{AgentMetadataFile, "whole-whole"}) {
		t.Errorf("the agent has %v", names)
	}
	if projects, lost := x.rt.projects.inUse(); len(projects) != 1 || projects[0] != x.rt.worktrees || len(lost) != 0 {
		t.Errorf("in use: %v, %v", projects, lost)
	}
	if there(x.path("other", ".git/hooks/pre-commit")) || there(x.path("other", ".git/worktrees")) {
		t.Error("the other project was touched")
	}
	writeTestFile(t, x.agent("whole-whole", "a.txt"), "a\n")
	body := covAPIDo(x.api, http.MethodGet, "/agent-worktrees/agent-1", nil).Body.String() +
		covAPIDo(x.api, http.MethodGet, "/agent-worktrees/agent-1/cleanup-check", nil).Body.String()
	if strings.Contains(body, "projectSlug") || !strings.Contains(body, `"dirty":["whole-whole"]`) {
		t.Errorf("%s", body)
	}
}

func TestProjectsAreAddedToAnAgent(t *testing.T) {
	x := newManyProjects(t)
	x.begin()
	wantMixed := `{"worktrees":[{"projectSlug":"other","directory":"` + x.agent("other-other") + `"}],"missing":[{"projectSlug":"none","code":"NO_CHECKOUT","reason":"this workspace has no checkout of project none"},{"projectSlug":"../x","code":"INVALID_SLUG","reason":"not a valid project slug"}]}`
	for range 2 {
		if status, body := x.put("agent-1", `{"projects":["other","none","../x","other"]}`); status != 200 || body != wantMixed {
			t.Fatalf("%d %s", status, body)
		}
		writeTestFile(t, x.agent("other-other", "mine.txt"), "mine\n")
	}
	wantFull := `{"worktrees":[{"projectSlug":"other","directory":"` + x.agent("other-other") + `"}]}`
	if status, body := x.put("agent-1", `{"projects":["other"]}`); status != 200 || body != wantFull {
		t.Errorf("full success should omit missing: %d %s", status, body)
	}
	if status, body := x.put("agent-1", `{"projects":[]}`); status != 200 || body != `{"worktrees":[]}` || !there(x.agent("other-other", "mine.txt")) {
		t.Errorf("none asked: %d %s", status, body)
	}
	if status, body := x.put("agent-1", `{"projects":["whole"]}`); status != 200 || !strings.Contains(body, x.agent("whole-whole")) || strings.Contains(body, `"missing"`) {
		t.Errorf("the own one: %d %s", status, body)
	}
	// An older daemon says 405, or 404 "No such endpoint": these must read otherwise.
	for _, id := range []string{"agent-2", "a%20b"} {
		if status, body := x.put(id, `{"projects":["other"]}`); status != 404 || !strings.Contains(body, `"code":"`+CodeNoSuchAgent+`"`) {
			t.Errorf("unknown agent %s: %d %s", id, status, body)
		}
	}
	for _, body := range []string{`{}`, `{"projects":"other"}`, `{"projects":[null]}`, `{"projects":[1]}`, `[]`, ``} {
		if status, said := x.put("agent-1", body); status != 400 {
			t.Errorf("%s: %d %s", body, status, said)
		}
	}
	if rec := covAPIDo(x.api, http.MethodPost, "/agent-worktrees/agent-1/projects", strings.NewReader(`{}`)); rec.Code != 405 {
		t.Errorf("POST: %d", rec.Code)
	}
	if rec := covAPIDo(x.api, http.MethodPut, "/agent-worktrees/agent-1/turn", strings.NewReader(`{}`)); rec.Code != 405 {
		t.Errorf("PUT of a turn: %d", rec.Code)
	}
	if rec := covAPIDo(x.api, http.MethodPost, "/agent-worktrees", strings.NewReader(`{"agentId":"a-3","workId":"w","wrapperBranch":"t/3","projects":"other"}`)); rec.Code != 400 {
		t.Errorf("a start with projects that are no list: %d", rec.Code)
	}
}

func TestAProjectWithoutAWorktreeStopsNoStart(t *testing.T) {
	outside := func(x *manyProjects) string { return filepath.Join(x.ws, "outside") }
	for name, c := range map[string]struct {
		slug   string
		code   apigen.AgentProjectWorktreeMissingCode
		reason string // exact reason when non-empty
		spoil  func(x *manyProjects)
	}{
		"unknown":       {"none", apigen.AgentProjectWorktreeMissingCodeNoCheckout, "this workspace has no checkout of project none", func(*manyProjects) {}},
		"a path":        {"../base/other", apigen.AgentProjectWorktreeMissingCodeInvalidSlug, "not a valid project slug", func(*manyProjects) {}},
		"upper case":    {"Other", apigen.AgentProjectWorktreeMissingCodeInvalidSlug, "not a valid project slug", func(*manyProjects) {}},
		"not filled":    {"other", apigen.AgentProjectWorktreeMissingCodeNoOtherProjects, "this workspace has no checkouts of other projects", func(x *manyProjects) { x.bases = ""; x.restart() }},
		"broken":        {"other", apigen.AgentProjectWorktreeMissingCodeFailed, "", func(x *manyProjects) { remove(x.t, x.path("other", ".git/HEAD")) }},
		"other origin":  {"other", apigen.AgentProjectWorktreeMissingCodeOriginNotAtGitHost, "its origin is not at the git host", func(x *manyProjects) { runTestGit(x.t, x.path("other"), "remote", "set-url", "origin", "file:///x") }},
		"base is link":  {"linked", apigen.AgentProjectWorktreeMissingCodeNoCheckout, "this workspace has no checkout of project linked", func(x *manyProjects) { symlink(x.t, x.path("other"), x.path("linked")) }},
		"its .git link": {"linked", apigen.AgentProjectWorktreeMissingCodeNoCheckout, "this workspace has no checkout of project linked", func(x *manyProjects) { symlink(x.t, x.path("other", ".git"), x.path("linked", ".git")) }},
		"target is link": {"other", apigen.AgentProjectWorktreeMissingCodeFailed, "", func(x *manyProjects) {
			x.begin()
			_ = os.MkdirAll(outside(x), 0o755)
			symlink(x.t, outside(x), x.agent("other-other"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			x := newManyProjects(t)
			if name == "its .git link" {
				_ = os.MkdirAll(x.path("linked"), 0o755)
			}
			c.spoil(x)
			started := x.begin(c.slug)
			if started.Path != x.agent("whole-whole") || !started.Launched && name != "target is link" {
				t.Errorf("started %+v", started)
			}
			if len(started.Missing) != 1 || started.Missing[0].Slug != c.slug || started.Missing[0].Code != c.code || started.Missing[0].Reason == "" {
				t.Errorf("start missing: %+v, want slug=%q code=%s", started.Missing, c.slug, c.code)
			} else if c.reason != "" && started.Missing[0].Reason != c.reason {
				t.Errorf("start missing reason: %q, want %q", started.Missing[0].Reason, c.reason)
			}
			status, body := x.put("agent-1", `{"projects":["`+c.slug+`"]}`)
			if status != 200 {
				t.Fatalf("%d %s", status, body)
			}
			var got apigen.AgentProjectWorktrees
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("unmarshal %s: %v", body, err)
			}
			if len(got.Worktrees) != 0 || len(got.Missing) != 1 || got.Missing[0].ProjectSlug != c.slug || got.Missing[0].Code != c.code || got.Missing[0].Reason == "" {
				t.Errorf("put answer: %s (parsed %+v), want code %s", body, got, c.code)
			} else if c.reason != "" && got.Missing[0].Reason != c.reason {
				t.Errorf("put missing reason: %q, want %q", got.Missing[0].Reason, c.reason)
			}
			if there(x.agent("linked-linked")) || there(filepath.Join(outside(x), ".git")) || there(x.path("other", ".git/worktrees")) {
				t.Error("a worktree was made")
			}
			// The base clones, which are broken here on purpose, are the last agent's to answer for otherwise.
			stays := false
			if check, err := x.rt.CleanupCheck("agent-1", &stays); err != nil || !check.Clean() || check.Busy {
				t.Errorf("%+v %v", check, err)
			}
		})
	}
}

// Both projects have a repository "part" at one path, here with one branch at one commit.
func TestAPushNamesTheProject(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	head := x.commit(x.agent("whole-whole", "components/part"))
	if its := x.commit(x.agent("other-other", "components/part")); its != head {
		t.Fatalf("not the same commit: %s, %s", head, its)
	}
	// The host of one of them refuses.
	hook := filepath.Join(x.git, "p-1/part/hooks/pre-receive")
	writeTestFile(t, hook, "#!/bin/sh\necho no >&2\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	x.sync.PushCycle()
	said := map[string]string{}
	for _, m := range x.sent {
		switch m := m.(type) {
		case AgentBranchPushed:
			said["pushed "+V(m.ProjectSlug)] = V(m.Repository) + " " + V(m.Branch) + " " + V(m.SHA)
		case AgentPushRefused:
			said["refused "+V(m.ProjectSlug)] = V(m.Repository) + " " + V(m.Branch) + " " + V(m.SHA)
		}
	}
	want := "part " + itsBranch + "-part " + head
	if len(x.sent) != 2 || said["pushed other"] != want || said["refused whole"] != want {
		t.Fatalf("%v", said)
	}
	if got := strings.TrimSpace(runTestGit(t, filepath.Join(x.git, "p-2/part"), "rev-parse", itsBranch+"-part")); got != head {
		t.Errorf("at the host: %s", got)
	}
	// The state that is answered tells them apart too.
	view, err := x.rt.View("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	branches := map[string]bool{}
	for _, b := range toAgentWorktreeJSON(view).Branches {
		branches[b.ProjectSlug+":"+b.Repository] = b.Pushed
	}
	if len(branches) != 4 || !branches["other:part"] || branches[":part"] {
		t.Errorf("%v", branches)
	}
}

func TestATamperedConfigOfAnotherProjectStopsItsPushAlone(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	for _, w := range []string{"whole-whole", "other-other"} {
		x.commit(x.agent(w))
	}
	x.sync.inUse()[1].Repositories()
	runTestGit(t, x.path("other"), "config", "remote.origin.pushurl", "file:///x")
	if pushed := x.sync.PushCycle(); len(pushed) != 1 || V(pushed[0].ProjectSlug) != "whole" {
		t.Fatalf("%+v", pushed)
	}
	if x.sync.WarningCount("push:other: the wrapper") != 1 || x.sync.WarningCount("push:the wrapper") != 0 {
		t.Error("not warned of, or of the wrong project")
	}
}

// An origin that somebody edited before the daemon first looked at it is no origin to fetch from or push to.
func TestASubmoduleWithAnotherOriginGetsNoWorktree(t *testing.T) {
	x := newManyProjects(t)
	runTestGit(t, x.path("other", "components/part"), "remote", "set-url", "origin", "file:///x/part")
	x.begin("other")
	if there(x.agent("other-other", "components/part/.git")) || !there(x.agent("other-other", ".git")) {
		t.Error("it has a worktree, or its wrapper has none")
	}
}

func TestWorkInAnotherProjectKeepsTheAgent(t *testing.T) {
	for name, c := range map[string]struct {
		work     func(x *manyProjects)
		dirty    string
		unpushed string
	}{
		"edited wrapper":    {func(x *manyProjects) { writeTestFile(x.t, x.agent("other-other", "a"), "a") }, "other: other-other", ""},
		"edited submodule":  {func(x *manyProjects) { writeTestFile(x.t, x.agent("other-other", "components/part/a"), "a") }, "other: part", ""},
		"commit in nested":  {func(x *manyProjects) { x.commit(x.agent("other-other", "components/part/webui")) }, "", "nested"},
		"commit in wrapper": {func(x *manyProjects) { x.commit(x.agent("other-other")) }, "", "other-other"},
		"base is gone": {func(x *manyProjects) {
			writeTestFile(x.t, x.agent("other-other", "a"), "a")
			if err := os.RemoveAll(x.path("other")); err != nil {
				x.t.Fatal(err)
			}
		}, "other: the wrapper (could not be read: ", ""},
		"base was made anew": {func(x *manyProjects) {
			if err := os.RemoveAll(x.path("other")); err != nil {
				x.t.Fatal(err)
			}
			runTestGit(x.t, "", "clone", "--quiet", x.url("p-2/other-other"), x.path("other"))
		}, "other: the wrapper (could not be read: ", ""},
		"a clone it ignores": {func(x *manyProjects) {
			writeTestFile(x.t, x.agent("other-other", ".gitignore"), "tmp/\n.gitignore\n")
			clone := x.agent("other-other", "tmp/mine")
			runTestGit(x.t, "", "clone", "--quiet", x.url("p-2/nested"), clone)
			x.commit(clone)
		}, "", "tmp/mine"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newManyProjects(t)
			x.begin("other")
			if check := x.check(); !check.Delivered() || check.Busy {
				t.Fatalf("before: %+v", check)
			}
			c.work(x)
			x.restart() // no agent was started since: what is on the disk counts
			check := x.check()
			if check.Clean() || c.dirty != "" && !strings.Contains(strings.Join(check.Dirty, "\n"), c.dirty) || c.dirty == "" && len(check.Dirty) != 0 {
				t.Errorf("dirty: %q", check.Dirty)
			}
			if c.unpushed != "" && (len(check.Unpushed) != 1 || check.Unpushed[0].Repository != c.unpushed || check.Unpushed[0].ProjectSlug != "other") {
				t.Errorf("unpushed: %+v", check.Unpushed)
			}
			if refused, err := x.rt.Remove("agent-1", false, nil); err != nil || refused == nil || !there(x.agent("other-other")) {
				t.Errorf("removed: %+v, %v", refused, err)
			}
			if view, err := x.rt.View("agent-1"); err != nil || !toAgentWorktreeJSON(view).Dirty && !toAgentWorktreeJSON(view).Unpushed &&
				name != "a clone it ignores" && name != "base was made anew" { // the check alone tells these, as in the own project
				t.Errorf("the view knows nothing of it: %v", err)
			}
			// A person can discard it all the same.
			if refused, err := x.rt.Remove("agent-1", true, nil); err != nil || refused != nil || there(x.agent()) {
				t.Errorf("force: %+v, %v", refused, err)
			}
		})
	}
}

// The base clones of all projects go with the last agent, and with the whole workspace every agent (qits-5499). Work in
// another project's worktree is named then too, as that of its agent, and not once more as the base clone's.
func TestTheEndOfTheWorkspaceNamesWorkInOtherProjectsOnce(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	if _, err := x.rt.Start(AgentStartRequest{AgentID: "agent-2", WorkID: "w-2", WrapperBranch: "epic/whole-2", Projects: []string{"other"}}); err != nil {
		t.Fatal(err)
	}
	yes := true
	check := func(id string, whole *bool) CleanupCheck {
		t.Helper()
		c, err := x.rt.CleanupCheck(id, whole)
		if err != nil || c.Busy {
			t.Fatalf("%+v %v", c, err)
		}
		return c
	}
	for _, id := range []string{"agent-1", "agent-2"} {
		if c := check(id, &yes); !c.Delivered() {
			t.Fatalf("nothing is there: %+v", c)
		}
	}
	x.commit(x.agent("other-other", "components/part/webui"))
	x.commit(x.agent("other-other"))
	writeTestFile(t, x.agent("other-other", "components/part/a"), "a")

	is := func(when string, c CleanupCheck, of string) {
		t.Helper()
		if !slices.Equal(c.Dirty, []string{"other: part" + of}) || len(c.Unpushed) != 2 ||
			c.Unpushed[0].Repository != "other-other"+of || c.Unpushed[1].Repository != "nested"+of ||
			c.Unpushed[0].ProjectSlug != "other" || c.Unpushed[1].ProjectSlug != "other" {
			t.Fatalf("%s: %+v", when, c)
		}
	}
	is("not the last one", check("agent-1", nil), "")
	is("all of it goes", check("agent-1", &yes), "")
	is("all of it goes, asked of the other one", check("agent-2", &yes), " (agent agent-1)")
	if c := check("agent-2", nil); !c.Clean() {
		t.Fatalf("the other one has nothing itself: %+v", c)
	}
	if refused, err := x.rt.Remove("agent-2", false, &yes); err != nil || refused == nil || !there(x.agent("other-other")) {
		t.Fatalf("removed: %+v %v", refused, err)
	}
	if refused, err := x.rt.Remove("agent-2", false, nil); err != nil || refused != nil {
		t.Fatalf("%+v %v", refused, err)
	}
	is("the last one", check("agent-1", nil), "")
	// What is only in the base clone of the other project is found beside it.
	writeTestFile(t, x.path("other", "b"), "b")
	if c := check("agent-1", nil); !slices.Equal(c.Dirty, []string{"other: part", x.path("other")}) || len(c.Unpushed) != 2 {
		t.Fatalf("with work in the base clone: %+v", c)
	}
	if refused, err := x.rt.Remove("agent-1", false, nil); err != nil || refused == nil || !there(x.agent("other-other")) {
		t.Fatalf("removed: %+v %v", refused, err)
	}
}

// Worktrees that are still being made hold up the end of the workspace.
func TestTheEndOfTheWorkspaceWaitsForAnotherAgentsWorktrees(t *testing.T) {
	x := newManyProjects(t)
	x.begin()
	if _, err := x.rt.Start(AgentStartRequest{AgentID: "agent-2", WorkID: "w-2", WrapperBranch: "epic/whole-2"}); err != nil {
		t.Fatal(err)
	}
	x.rt.projects.making["agent-1\x00other"] = 1
	yes := true
	for whole, busy := range map[*bool]bool{&yes: true, nil: false} {
		if c, err := x.rt.CleanupCheck("agent-2", whole); err != nil || c.Busy != busy {
			t.Errorf("whole %v: %+v %v", whole != nil, c, err)
		}
	}
}

// A submodule stands at a release: a commit that only a tag of its origin has.
func TestAWorktreeOfAnotherProjectAtAReleaseIsNoWork(t *testing.T) {
	x := newManyProjects(t)
	w := filepath.Join(t.TempDir(), "w")
	runTestGit(t, "", "clone", "--quiet", x.url("p-2/part"), w)
	runTestGit(t, w, "commit", "--quiet", "--allow-empty", "-m", "release")
	runTestGit(t, w, "push", "--quiet", "origin", "HEAD:refs/tags/v0")
	released := x.head(w)
	x.bump("p-2/other-other", "components/part", released)
	x.begin("other")
	part := x.agent("other-other", "components/part")
	runTestGit(t, part, "fetch", "--quiet", "origin", "refs/tags/v0")
	runTestGit(t, part, "checkout", "--quiet", "--detach", released)
	yes := true
	for _, whole := range []*bool{nil, &yes} {
		if c, err := x.rt.CleanupCheck("agent-1", whole); err != nil || !c.Clean() || c.Busy {
			t.Errorf("%+v %v", c, err)
		}
	}
	if refused, err := x.rt.Remove("agent-1", false, &yes); err != nil || refused != nil {
		t.Errorf("%+v %v", refused, err)
	}
}

// What was pushed but is not on the default branch is no loss, and not delivered.
func TestWorkOfAnotherProjectInReleaseIsToldApart(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	x.commit(x.agent("other-other", "components/part"))
	x.sync.PushCycle()
	check := x.check()
	if !check.Clean() || check.Delivered() || len(check.InRelease) != 1 || check.InRelease[0].ProjectSlug != "other" {
		t.Errorf("%+v", check)
	}
}

// What a daemon before qits-5430 answers when it comes back over these worktrees: it looks at them as at any
// directory beside its own.
func TestAnOlderDaemonDoesNotOverlookTheWork(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	writeTestFile(t, x.agent("other-other", "a"), "a")
	x.commit(x.agent("other-other", "components/part"))
	check := NewAgentWorktrees(x.path("whole"), x.fx.agentsRoot, "whole-whole").CleanupCheck("agent-1")
	if len(check.Dirty) != 1 || len(check.Unpushed) != 1 {
		t.Errorf("%+v", check)
	}
}

func TestARemovalTakesTheWorktreesOutOfEveryBase(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	runTestGit(t, x.agent("other-other", "components/part"), "switch", "--quiet", "-c", itsBranch+"-part")
	if refused, err := x.rt.Remove("agent-1", false, nil); err != nil || refused != nil {
		t.Fatalf("%+v, %v", refused, err)
	}
	if there(x.agent()) {
		t.Error("the agent's directory is there")
	}
	for _, slug := range []string{"whole", "other"} {
		for _, dir := range []string{x.path(slug), x.path(slug, "components/part"), x.path(slug, "components/part/webui")} {
			if left := ListWorktrees(dir); len(left) != 1 {
				t.Errorf("%s has the worktrees %+v", dir, left)
			}
			if out := runTestGit(t, dir, "branch", "--list", "epic/*"); out != "" {
				t.Errorf("%s has the branches %s", dir, out)
			}
		}
	}
}

func TestARestartForgetsNoProject(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	head := x.commit(x.agent("other-other"))
	// The daemon was killed while it made this one.
	part := x.agent("other-other", "components/part")
	remove(t, filepath.Join(gitDirOf(part), "index"), filepath.Join(part, "README.md"))

	x.restart()
	x.begin() // names no project
	if !there(filepath.Join(part, "README.md")) {
		t.Error("what was cut off was not completed")
	}
	pushed := x.sync.PushCycle()
	if len(pushed) != 1 || V(pushed[0].ProjectSlug) != "other" || V(pushed[0].SHA) != head {
		t.Errorf("pushed %+v", pushed)
	}
	newest := x.push("p-2/part", newFile(t))
	if failures := x.sync.FetchAll(); failures != 0 {
		t.Errorf("%d fetches failed", failures)
	}
	if got := strings.TrimSpace(runTestGit(t, part, "rev-parse", "origin/main")); got != newest {
		t.Errorf("not fetched: %s", got)
	}
}

// The next start of a daemon, and the follower of the releases, move the checkouts that the worktrees are from.
func TestAMovedCheckoutLeavesTheWorktreesAlone(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	part := x.agent("other-other", "components/part")
	mine := x.commit(part)
	writeTestFile(t, filepath.Join(part, "README.md"), "mine\n")
	held := func(when string) {
		t.Helper()
		if text, _ := os.ReadFile(filepath.Join(part, "README.md")); string(text) != "mine\n" || x.head(part) != mine || x.branch(x.agent("other-other")) != itsBranch {
			t.Errorf("%s: %q at %s", when, text, x.head(part))
		}
		if check := x.check(); len(check.Dirty) != 1 || len(check.Unpushed) != 1 {
			t.Errorf("%s: %+v", when, check)
		}
	}
	whole := x.bump("p-2/other-other", "components/part", x.push("p-2/part", newFile(t)))
	x.start(true)
	if x.head(x.path("other")) != whole {
		t.Fatalf("the checkout was not moved: %v", x.warnings())
	}
	held("after a start")
	first := strings.TrimSpace(runTestGit(t, x.path("other"), "rev-parse", "HEAD^"))
	runTestGit(t, x.path("other"), "checkout", "--quiet", "--detach", first)
	runTestGit(t, x.path("other"), "-c", "protocol.file.allow=always", "submodule", "--quiet", "update", "--init", "--recursive", "--force")
	held("after the follower")
}

// OtherProjects deletes the checkout of a project that is gone, but not under a worktree.
func TestTheCheckoutOfAGoneProjectStaysForAWorktree(t *testing.T) {
	x := newManyProjects(t)
	x.begin("other")
	writeTestFile(t, x.path("other", ".git", otherProjectMarker), "p-2\n")
	o := newOthers(t)
	o.o.cfg.Dir = x.path()
	o.projects()
	remove(t, x.agent("other-other", ".git")) // that of the submodule is enough
	o.o.pass()
	if !there(x.path("other", "README.md")) || !o.heard("is a worktree of it") {
		t.Fatalf("deleted: %v", o.said)
	}
	if _, err := x.rt.Remove("agent-1", true, nil); err != nil {
		t.Fatal(err)
	}
	o.o.pass()
	if there(x.path("other")) {
		t.Error("it stays although nothing needs it")
	}
}

// A git host that hangs holds a start up for a short time only, and nobody takes a half-made worktree for one.
func TestAStartDoesNotWaitLongForAnotherProject(t *testing.T) {
	// Before the project's wrapper has a worktree, and after.
	t.Run("fetch", func(t *testing.T) { startWhileGitHangs(t, "", "fetch") })
	t.Run("submodule", func(t *testing.T) { startWhileGitHangs(t, "components/part", "worktree add") })
}

func startWhileGitHangs(t *testing.T, in, command string) {
	x := newManyProjects(t)
	before := []time.Duration{startWaitsForProjects, askWaitsForProjects, waitForMaking}
	startWaitsForProjects, askWaitsForProjects, waitForMaking = 300*time.Millisecond, 300*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { startWaitsForProjects, askWaitsForProjects, waitForMaking = before[0], before[1], before[2] })
	path, gate := os.Getenv("PATH"), filepath.Join(t.TempDir(), "gate")
	t.Setenv("PATH", covOSFakeGitDir(t, `case "$PWD $*" in "`+x.path("other", in)+`"*"`+command+`"*) while [ ! -e "`+gate+`" ]; do sleep 0.05; done;; esac
PATH="`+path+`" exec git "$@"`)+string(os.PathListSeparator)+path)
	began := time.Now()
	started := x.begin("other")
	if !started.Launched {
		t.Errorf("%+v", started)
	}
	if len(started.Missing) != 1 || started.Missing[0].Slug != "other" || started.Missing[0].Code != apigen.AgentProjectWorktreeMissingCodeMaking || started.Missing[0].Reason != "still being made" {
		t.Errorf("start missing while making: %+v", started.Missing)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the start took %s", took)
	}
	wantMaking := `{"worktrees":[],"missing":[{"projectSlug":"other","code":"MAKING","reason":"still being made"}]}`
	if status, body := x.put("agent-1", `{"projects":["other"]}`); status != 200 || body != wantMaking {
		t.Errorf("%d %s", status, body)
	}
	for _, force := range []bool{false, true} {
		if refused, err := x.rt.Remove("agent-1", force, nil); err != nil || refused == nil || !refused.Busy {
			t.Errorf("removed while a worktree was being made (force %v): %+v, %v", force, refused, err)
		}
	}
	writeTestFile(t, gate, "")
	for deadline := time.Now().Add(20 * time.Second); x.rt.projects.makingOf("agent-1", ""); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it is never made")
		}
	}
	if _, body := x.put("agent-1", `{"projects":["other"]}`); !strings.Contains(body, x.agent("other-other")) || strings.Contains(body, `"missing"`) || !there(x.agent("other-other", "components/part/README.md")) {
		t.Errorf("%s", body)
	}
}

func TestAStandingAgentGetsNoProjects(t *testing.T) {
	x := newManyProjects(t)
	started, err := x.rt.Start(AgentStartRequest{AgentID: "agent-1", Standing: true, Projects: []string{"other"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(started.Missing) != 1 || started.Missing[0].Slug != "other" || started.Missing[0].Code != apigen.AgentProjectWorktreeMissingCodeStandingAgent {
		t.Errorf("start missing: %+v", started.Missing)
	}
	wantStanding := `{"worktrees":[],"missing":[{"projectSlug":"other","code":"STANDING_AGENT","reason":"a standing agent gets no worktrees in projects"}]}`
	if status, body := x.put("agent-1", `{"projects":["other"]}`); status != 200 || body != wantStanding || there(x.agent("other-other")) {
		t.Errorf("%d %s", status, body)
	}
}

func TestStartProjectsMissingWireAndRedaction(t *testing.T) {
	x := newManyProjects(t)
	// Full success over HTTP omits missing.
	rec := covAPIDo(x.api, http.MethodPost, "/agent-worktrees",
		strings.NewReader(`{"agentId":"agent-1","workId":"w-1","wrapperBranch":"`+itsBranch+`","projects":["other"]}`))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"missing"`) {
		t.Fatalf("full success start: %d %s", rec.Code, rec.Body.String())
	}

	// Unfilled workspace returns NO_OTHER_PROJECTS over HTTP and logs with daemonlog.NotConfigured.
	var logs bytes.Buffer
	x.bases = ""
	x.restart()
	x.rt.projects.logger = slog.New(slog.NewTextHandler(&logs, nil))
	rec = covAPIDo(x.api, http.MethodPost, "/agent-worktrees",
		strings.NewReader(`{"agentId":"agent-2","workId":"w-2","wrapperBranch":"epic/whole-2","projects":["nodes"]}`))
	if rec.Code != 200 {
		t.Fatalf("unfilled start: %d %s", rec.Code, rec.Body.String())
	}
	var started apigen.AgentWorktreeStarted
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatalf("unmarshal %s: %v", rec.Body.String(), err)
	}
	if len(started.Missing) != 1 || started.Missing[0].ProjectSlug != "nodes" || started.Missing[0].Code != apigen.AgentProjectWorktreeMissingCodeNoOtherProjects ||
		started.Missing[0].Reason != "this workspace has no checkouts of other projects" {
		t.Errorf("unfilled start missing: %+v", started.Missing)
	}
	if !strings.Contains(logs.String(), "reason="+string(daemonlog.NotConfigured)) || strings.Contains(logs.String(), "reason="+string(daemonlog.GitFailed)) {
		t.Errorf("expected NotConfigured log, got: %s", logs.String())
	}

	// FAILED reason redacts platform tokens and URL credentials and bounds length.
	tok := redact.TokenPrefix + strings.Repeat("A", redact.TokenBodyLength)
	redacted := projectMissingReason(os.ErrInvalid)
	if redacted == "" {
		t.Error("expected non-empty reason")
	}
	withSecret := projectMissingReason(&projectWorktreeError{reason: "fatal: https://user:pass@git.example/repo failed with " + tok + " " + strings.Repeat("x", 600)})
	if strings.Contains(withSecret, tok) || strings.Contains(withSecret, "user:pass") {
		t.Errorf("reason leaked secret: %q", withSecret)
	}
	if len(withSecret) > 510 {
		t.Errorf("reason too long: %d", len(withSecret))
	}
}

func TestWhichWorkspacesHaveOtherProjects(t *testing.T) {
	x := newFilledWorkspace(t)
	if rt := x.runtime("", ""); rt.projectBases() != x.path() || rt.ownSlug() != "whole" {
		t.Errorf("%q %q", rt.projectBases(), rt.ownSlug())
	}
	if rt := x.runtime(CheckoutRelease, ""); rt.projectBases() != "" {
		t.Errorf("the desk: %q", rt.projectBases())
	}
	runTestGit(t, "", "init", "--quiet", x.path()) // one checkout in base itself
	if rt := x.runtime("", ""); rt.projectBases() != "" || rt.ownSlug() != "whole" {
		t.Errorf("not filled: %q %q", rt.projectBases(), rt.ownSlug())
	}
	for name, want := range map[string]string{"nodes-nodes": "nodes", "a-b-a-b": "a-b", "wrapper": "", "nodes-node": "", "-": "", "": "", "..-..": ""} {
		if got := slugOfWrapper(name); got != want {
			t.Errorf("%q: %q", name, got)
		}
	}
}

func TestThePushFramesCarryTheProject(t *testing.T) {
	for _, m := range []Message{
		AgentBranchPushed{AgentID: S("a"), Repository: S("r"), Branch: S("b"), SHA: S("c"), ProjectSlug: S("nodes")},
		AgentPushRefused{AgentID: S("a"), Repository: S("r"), Branch: S("b"), SHA: S("c"), Kind: S(PushRefused), Reason: S("no"), ProjectSlug: S("nodes")},
	} {
		raw, err := Encode(m)
		if err != nil || !strings.HasSuffix(string(raw), `,"projectSlug":"nodes"}`) {
			t.Fatalf("%s, %v", raw, err)
		}
		var slug *string
		switch back, _ := Decode(raw); back := back.(type) {
		case AgentBranchPushed:
			slug = back.ProjectSlug
		case AgentPushRefused:
			slug = back.ProjectSlug
		}
		if V(slug) != "nodes" {
			t.Errorf("%s was read as %q", raw, V(slug))
		}
	}
	configs := NewAgentConfigCheckout(t.TempDir(), "", nil)
	t.Cleanup(configs.Close)
	configs.SetProject("p-1", "whole")
	if own, other := configs.slugOf(AgentConfig{RepositoryPath: "p-1/qits-agent-config"}), configs.slugOf(AgentConfig{RepositoryPath: "p-2/x"}); V(own) != "whole" || other != nil {
		t.Errorf("%v, %v", own, other)
	}
}
