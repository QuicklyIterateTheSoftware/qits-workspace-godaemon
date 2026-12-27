package workspacemode

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lastAgent is a workspace that the real command filled and the daemon brought up to date, with the one agent a1.
type lastAgent struct {
	*filledWorkspace
	wt                        *AgentWorktrees
	base, wrapper             string
	whole, part, webui, other string // checkouts below base
	logs                      bytes.Buffer
}

func newLastAgent(t *testing.T) *lastAgent {
	t.Helper()
	a := &lastAgent{filledWorkspace: newFilledWorkspace(t)}
	// The wrapper has its submodule at a release: a commit that only a tag has.
	w := filepath.Join(t.TempDir(), "w")
	runTestGit(t, "", "clone", "--quiet", a.url("p-1/part"), w)
	runTestGit(t, w, "commit", "--quiet", "--allow-empty", "-m", "release")
	runTestGit(t, w, "push", "--quiet", "origin", "HEAD:refs/tags/v0")
	a.bump("p-1/whole-whole", "components/part", a.head(w))
	root, url := a.fill()
	a.base = filepath.Join(root, "workspaces/ws-7/base")
	a.whole, a.other = filepath.Join(a.base, "whole"), filepath.Join(a.base, "other")
	a.part = filepath.Join(a.whole, "components/part")
	a.webui = filepath.Join(a.part, "webui")
	a.provision(url)
	a.wt = NewAgentWorktrees(a.whole, filepath.Join(root, "workspaces/ws-7/agents"), "whole-whole")
	a.wt.SetLogger(slog.New(slog.NewTextHandler(&a.logs, nil)))
	a.wt.Filled()
	a.wt.InstallGuards()
	var err error
	if a.wrapper, err = a.wt.Ensure("a1", "external/a1"); err != nil {
		t.Fatal(err)
	}
	return a
}

// keep keeps the workspace and the git host as they are, for each call of restore: making them takes over a second.
func (a *lastAgent) keep() (restore func()) {
	kept := a.t.TempDir()
	dirs := []string{a.filledWorkspace.git, filepath.Dir(a.base)}
	copied := func(from, to string) {
		a.t.Helper()
		if out, err := exec.Command("cp", "-a", from, to).CombinedOutput(); err != nil {
			a.t.Fatalf("%v: %s", err, out)
		}
	}
	for i, dir := range dirs {
		copied(dir, filepath.Join(kept, fmt.Sprint(i)))
	}
	return func() {
		for i, dir := range dirs {
			_ = os.RemoveAll(dir)
			copied(filepath.Join(kept, fmt.Sprint(i)), dir)
		}
	}
}

func (a *lastAgent) provision(url string) {
	a.t.Helper()
	env := a.env()
	env.GitBaseURL = url
	if !provisionFilled(context.Background(), nil, a.whole, true, env, func(m Message) { a.messages = append(a.messages, m) }) || len(a.warnings()) > 0 {
		a.t.Fatalf("%+v", a.messages)
	}
}

// commit makes one past the guard, at a second that no other commit has.
func (a *lastAgent) commit(dir, file string) string {
	a.t.Helper()
	writeTestFile(a.t, filepath.Join(dir, file), file+"\n")
	runTestGit(a.t, dir, "add", file)
	runTestGit(a.t, dir, "-c", "core.hooksPath=/dev/null", "commit", "--quiet", "-m", file, fmt.Sprintf("--date=@%d +0000", 1500000000+len(file)))
	return a.head(dir)
}

// mergedOnDetached commits on a detached HEAD and merges the origin's newer main into it.
func (a *lastAgent) mergedOnDetached() {
	a.t.Helper()
	a.git(a.other, "switch", "--quiet", "--detach")
	a.commit(a.other, "m")
	a.push("p-2/other-other", newFile(a.t))
	a.git(a.other, "fetch", "--quiet")
	a.git(a.other, "merge", "--quiet", "--no-edit", "origin/main")
}

func (a *lastAgent) git(dir string, args ...string) { a.t.Helper(); runTestGit(a.t, dir, args...) }

func saidBy(check CleanupCheck) string {
	var said []string
	for _, d := range check.Dirty {
		said = append(said, "dirty "+d)
	}
	for _, l := range check.Unpushed {
		said = append(said, fmt.Sprintf("unpushed %d in %s on %q", l.Commits, l.Repository, V(l.Branch)))
	}
	for _, l := range check.InRelease {
		said = append(said, fmt.Sprintf("inRelease %d in %s on %q", l.Commits, l.Repository, V(l.Branch)))
	}
	return strings.Join(said, "\n")
}

// want has %w for the wrapper of the workspace's project, %p and %u for its submodules, %o for the other project's
// wrapper and %b for the base. "" is nothing at all.
func TestTheLastAgentAnswersForTheBaseClones(t *testing.T) {
	a := newLastAgent(t)
	restore := a.keep()
	for name, c := range map[string]struct {
		do   func(a *lastAgent)
		want string
	}{
		// Work.
		"an edited file in a wrapper":      {func(a *lastAgent) { writeTestFile(a.t, filepath.Join(a.whole, "README.md"), "mine\n") }, "dirty %w"},
		"an edited file in a submodule":    {func(a *lastAgent) { writeTestFile(a.t, filepath.Join(a.part, "README.md"), "mine\n") }, "dirty %p"},
		"a new file in a nested submodule": {func(a *lastAgent) { writeTestFile(a.t, filepath.Join(a.webui, "a/mine"), "") }, "dirty %u"},
		"a new file in another project":    {func(a *lastAgent) { writeTestFile(a.t, filepath.Join(a.other, "mine"), "") }, "dirty %o"},
		"a deleted file":                   {func(a *lastAgent) { remove(a.t, filepath.Join(a.other, "README.md")) }, "dirty %o"},
		"a staged file":                    {func(a *lastAgent) { writeTestFile(a.t, filepath.Join(a.other, "m"), ""); a.git(a.other, "add", "m") }, "dirty %o"},
		"a commit on main":                 {func(a *lastAgent) { a.commit(a.other, "m") }, `unpushed 1 in %o on "main"`},
		"pushed only to another remote": {func(a *lastAgent) {
			mine := filepath.Join(a.base, "mine.git")
			a.git("", "init", "--quiet", "--bare", mine)
			a.commit(a.other, "m")
			a.git(a.other, "remote", "add", "mine", mine)
			a.git(a.other, "push", "--quiet", "mine", "main")
		}, `unpushed 1 in %o on "main"`},
		"commits on a branch nobody has out": {func(a *lastAgent) {
			a.git(a.part, "switch", "--quiet", "-c", "ticket/x")
			a.commit(a.part, "m")
			a.commit(a.part, "mm")
			a.git(a.part, "switch", "--quiet", "--detach", "origin/main")
		}, `unpushed 2 in %p on "ticket/x"`},
		"a branch left by a worktree of the agent": {func(a *lastAgent) {
			its := filepath.Join(a.wrapper, "components/part")
			a.git(its, "switch", "--quiet", "-c", "ticket/x")
			a.commit(its, "m")
			a.git(its, "switch", "--quiet", "--detach", "origin/main")
		}, `unpushed 1 in %p on "ticket/x"`},
		"a commit on a detached HEAD":              {func(a *lastAgent) { a.git(a.part, "switch", "--quiet", "--detach"); a.commit(a.part, "m") }, `unpushed 1 in %p on ""`},
		"a commit on a detached HEAD, and a merge": {func(a *lastAgent) { a.mergedOnDetached() }, `unpushed 2 in %o on ""`},
		"the same, and a checkout moved it away": {func(a *lastAgent) {
			a.mergedOnDetached()
			a.git(a.other, "switch", "--quiet", "main")
		}, `unpushed 1 in %o on "reflog"`},
		"one that a checkout moved away": {func(a *lastAgent) {
			a.git(a.part, "switch", "--quiet", "--detach")
			a.commit(a.part, "m")
			a.git(a.whole, "-c", "protocol.allow=always", "submodule", "--quiet", "update")
		}, `unpushed 1 in %p on "reflog"`},
		"a stash": {func(a *lastAgent) {
			writeTestFile(a.t, filepath.Join(a.other, "README.md"), "m\n")
			a.git(a.other, "stash", "--quiet")
		}, `unpushed 2 in %o on "stash"`},
		"a packed stash of the agent": {func(a *lastAgent) {
			writeTestFile(a.t, filepath.Join(a.wrapper, "README.md"), "m\n")
			a.git(a.wrapper, "stash", "--quiet")
			a.git(a.whole, "pack-refs", "--all")
		}, `unpushed 2 in %w on "stash"`},
		"a worktree beside the checkouts": {func(a *lastAgent) {
			a.git(a.other, "worktree", "add", "--quiet", "-b", "ticket/x", filepath.Join(a.base, "worktrees/x/other"))
			writeTestFile(a.t, filepath.Join(a.base, "worktrees/x/other/m"), "")
		}, "dirty %b/worktrees/x/other"},
		"a worktree anywhere else": {func(a *lastAgent) {
			d := filepath.Join(filepath.Dir(a.base), "wt/x")
			a.git(a.other, "worktree", "add", "--quiet", "--detach", d)
			writeTestFile(a.t, filepath.Join(d, "m"), "")
		}, "dirty %b/../wt/x"},
		"a branch in a worktree beside": {func(a *lastAgent) {
			a.git(a.other, "worktree", "add", "--quiet", "-b", "ticket/x", filepath.Join(a.base, "worktrees/x/other"))
			a.commit(filepath.Join(a.base, "worktrees/x/other"), "m")
		}, `unpushed 1 in %o on "ticket/x"`},
		"a detached HEAD of one beside": {func(a *lastAgent) {
			a.git(a.other, "worktree", "add", "--quiet", "--detach", filepath.Join(a.base, "worktrees/x/other"))
			a.commit(filepath.Join(a.base, "worktrees/x/other"), "m")
		}, `unpushed 1 in %b/worktrees/x/other on ""`},
		"a branch of a deinited submodule": {func(a *lastAgent) {
			a.git(a.webui, "switch", "--quiet", "-c", "ticket/x")
			a.commit(a.webui, "m")
			a.git(a.part, "submodule", "--quiet", "deinit", "-f", "webui")
		}, `modules/part/modules/nested (a clone without a checkout) on "ticket/x"`},
		"a clone inside a checkout": {func(a *lastAgent) {
			a.git("", "clone", "--quiet", a.url("p-1/nested"), filepath.Join(a.other, "mine"))
			a.commit(filepath.Join(a.other, "mine"), "m")
		}, `unpushed 1 in %o/mine on "main"`},
		"a clone that git cannot read": {func(a *lastAgent) { writeTestFile(a.t, filepath.Join(gitDirOf(a.webui), "config"), "[broken") }, "dirty %u (could not be read: "},
		"an origin that does not answer": {func(a *lastAgent) {
			a.commit(a.other, "m")
			remove(a.t, filepath.Join(a.filledWorkspace.git, "p-2/other-other"))
		}, `unpushed 1 in %o (its origin could not be asked) on "main"`},
		"an edit in a checkout that was cut off": {func(a *lastAgent) {
			remove(a.t, filepath.Join(gitDirOf(a.part), "index"), filepath.Join(a.part, ".gitmodules"))
			writeTestFile(a.t, filepath.Join(a.part, "README.md"), "mine\n")
		}, "dirty %p"},
		// The agent's own check says it, and once is enough.
		"the branch that the agent is on": {func(a *lastAgent) { a.commit(a.wrapper, "m") }, `unpushed 1 in whole-whole on "external/a1"`},
		"one in a worktree of its own": {func(a *lastAgent) {
			d := filepath.Join(filepath.Dir(a.wrapper), "wt/x")
			a.git(a.other, "worktree", "add", "--quiet", "-b", "ticket/x", d)
			a.commit(d, "m")
		}, `unpushed 1 in ../wt/x on "ticket/x"`},

		// No work.
		"as it was filled": {func(*lastAgent) {}, ""},
		"as it was filled, with no answer from the git host since": {func(a *lastAgent) {
			a.git(a.part, "update-ref", "-d", "refs/origin-tags/v0")
			remove(a.t, a.filledWorkspace.git)
		}, ""},
		"moved to a new release by the next start": {func(a *lastAgent) {
			part := a.bump("p-1/part", "webui", a.push("p-1/nested", newFile(a.t)))
			a.bump("p-1/whole-whole", "components/part", part)
			a.provision(strings.TrimSuffix(repoOriginURL(a.whole), "/p-1/whole-whole"))
		}, ""},
		"submodules moved to main": {func(a *lastAgent) {
			a.push("p-1/part", newFile(a.t))
			a.git(a.part, "fetch", "--quiet")
			a.git(a.part, "switch", "--quiet", "main")
			a.git(a.part, "merge", "--quiet", "--ff-only", "origin/main")
		}, ""},
		"behind, and on a branch of the origin": {func(a *lastAgent) {
			a.push("p-2/other-other", newFile(a.t))
			a.git(a.other, "fetch", "--quiet")
			a.git(a.other, "branch", "x", "origin/main")
		}, ""},
		"at a tag that the origin took back": {func(a *lastAgent) {
			w := filepath.Join(a.t.TempDir(), "w")
			a.git("", "clone", "--quiet", a.url("p-2/other-other"), w)
			a.commit(w, "m")
			a.git(w, "push", "--quiet", "origin", "HEAD:refs/tags/v1")
			a.git(a.other, "fetch", "--quiet", "origin", "refs/tags/v1:refs/tags/v1", "refs/tags/v1:refs/upcoming/x")
			a.git(a.other, "checkout", "--quiet", "--detach", "v1")
			a.git(w, "push", "--quiet", "origin", ":refs/tags/v1")
		}, ""},
		"pushed, merged and deleted there": {func(a *lastAgent) {
			a.git(a.other, "switch", "--quiet", "-c", "ticket/x")
			a.commit(a.other, "m")
			bare := filepath.Join(a.filledWorkspace.git, "p-2/other-other")
			a.git(bare, "fetch", "--quiet", a.other, "ticket/x:refs/heads/main") // nobody told this clone
		}, ""},
		"only in a tag of the origin": {func(a *lastAgent) {
			a.git(a.other, "switch", "--quiet", "-c", "ticket/x")
			a.commit(a.other, "m")
			a.git(filepath.Join(a.filledWorkspace.git, "p-2/other-other"), "fetch", "--quiet", a.other, "ticket/x:refs/tags/v9")
		}, ""},
		"given up": {func(a *lastAgent) {
			a.git(a.other, "switch", "--quiet", "-c", "ticket/x")
			head := a.commit(a.other, "m")
			a.git(filepath.Join(a.filledWorkspace.git, "p-2/other-other"), "fetch", "--quiet", a.other, "ticket/x:refs/qits/given-up/ticket/x/"+head)
		}, ""},
		"a branch without a commit, and a worktree": {func(a *lastAgent) {
			a.git(a.other, "worktree", "add", "--quiet", "-b", "ticket/x", filepath.Join(a.base, "worktrees/x/other"))
		}, ""},
		"a submodule that the wrapper dropped": {func(a *lastAgent) {
			head := a.push("p-1/whole-whole", func(w string) { runTestGit(a.t, w, "rm", "--quiet", "components/part") })
			a.git(a.whole, "fetch", "--quiet")
			a.git(a.whole, "merge", "--quiet", "--ff-only", head)
			if !there(filepath.Join(a.part, "README.md")) {
				a.t.Fatal("git removed it")
			}
		}, ""},
		"what the tools write": {func(a *lastAgent) {
			writeTestFile(a.t, filepath.Join(a.other, ".claude/settings.local.json"), "{}")
			writeTestFile(a.t, filepath.Join(a.other, ".playwright-mcp/x"), "")
		}, ""},
		"a submodule that is still being checked out": {func(a *lastAgent) {
			remove(a.t, filepath.Join(gitDirOf(a.part), "index"), filepath.Join(a.part, ".gitmodules"))
			writeTestFile(a.t, filepath.Join(a.part, "README.md"), "")
		}, ""},
		"a submodule that is still being cloned": {func(a *lastAgent) {
			gitDir := filepath.Join(gitDirOf(a.whole), "modules/late")
			writeTestFile(a.t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
			writeTestFile(a.t, filepath.Join(gitDir, "objects/pack/tmp_pack_abc123"), "")
		}, ""},
		"a submodule that is cloned and not checked out yet": {func(a *lastAgent) {
			late := filepath.Join(a.whole, "late")
			a.git("", "clone", "--quiet", "--no-checkout", "--separate-git-dir", filepath.Join(gitDirOf(a.whole), "modules/late"), a.url("p-1/nested"), late)
			a.git(late, "config", "core.worktree", late)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			restore()
			a.t, a.messages = t, nil
			a.logs.Reset()
			c.do(a)
			want := strings.NewReplacer("%w", a.whole, "%p", a.part, "%u", a.webui, "%o", a.other, "%b", a.base).Replace(c.want)
			want = strings.ReplaceAll(want, a.base+"/..", filepath.Dir(a.base))
			said := saidBy(NewProjectWorktrees(a.wt, "whole", a.base, "", nil).CleanupCheckOfLast("a1", false))
			once := !strings.Contains(said, "\n") || strings.Contains(want, "could not be read") // the agent's worktree neither
			if c.want == "" && said != "" || !strings.Contains(said, want) || !once {
				t.Fatalf("the check says %q, want %q\n%s", said, want, &a.logs)
			}
		})
	}
}

// Whose work it is nobody can tell while others are there, and the base clones stay until the last one goes.
func TestOnlyTheLastAgentAnswersForTheBaseClones(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	for _, id := range []string{"one", "two"} {
		if _, err := rt.Start(adhocStart(id)); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(fx.base, "mine"), "")
	if check, err := rt.CleanupCheck("one", nil); err != nil || !check.Clean() {
		t.Fatalf("with another agent there: %+v %v", check, err)
	}
	if refused, err := rt.Remove("one", false, nil); err != nil || refused != nil {
		t.Fatalf("with another agent there: %+v %v", refused, err)
	}
	if check, err := rt.CleanupCheck("two", nil); err != nil || saidBy(check) != "dirty "+fx.base {
		t.Fatalf("the last one: %+v %v", check, err)
	}
	// Refused in any case, and asked about every few seconds.
	inFlight := rt.inFlight
	rt.inFlight = func(string) bool { return true }
	if check, err := rt.CleanupCheck("two", nil); err != nil || !check.Busy || saidBy(check) != "" {
		t.Fatalf("the base clones are read for a busy agent: %+v %v", check, err)
	}
	rt.inFlight = inFlight
	refused, err := rt.Remove("two", false, nil)
	if err != nil || refused == nil || saidBy(*refused) != "dirty "+fx.base || !rt.worktrees.Exists("two") {
		t.Fatalf("the last one is removed: %+v %v", refused, err)
	}
	if refused, err := rt.Remove("two", true, nil); err != nil || refused != nil || !there(filepath.Join(fx.base, "mine")) {
		t.Fatalf("by force: %+v %v", refused, err)
	}

	// A standing agent has no worktree: it works in the base clone.
	standing := AgentStartRequest{AgentID: "stand", Standing: true, Env: map[string]string{"QITS_TOKEN": "tok"}}
	if _, err := rt.Start(standing); err != nil {
		t.Fatal(err)
	}
	if check, err := rt.CleanupCheck("stand", nil); err != nil || saidBy(check) != "dirty "+fx.base {
		t.Fatalf("a standing agent: %+v %v", check, err)
	}
	remove(t, filepath.Join(fx.base, "mine"))
	if refused, err := rt.Remove("stand", false, nil); err != nil || refused != nil {
		t.Fatalf("a standing agent without work: %+v %v", refused, err)
	}
}

// The caller knows whether the workspace is deleted, whatever agent directories there are.
func TestTheCallerSaysWhetherTheWholeWorkspaceIsDeleted(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	for _, id := range []string{"one", "two"} {
		if _, err := rt.Start(adhocStart(id)); err != nil {
			t.Fatal(err)
		}
	}
	forgotten, err := rt.worktrees.Ensure("forgotten", "external/forgotten") // no agent that somebody knows
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	if check, err := rt.CleanupCheck("one", &yes); err != nil || !check.Clean() || !check.Whole {
		t.Fatalf("nothing is there: %+v %v", check, err)
	}
	writeTestFile(t, filepath.Join(fx.base, "mine"), "")
	writeTestFile(t, filepath.Join(forgotten, "its"), "")
	runTestGit(t, forgotten, "commit", "--quiet", "--allow-empty", "-m", "its")
	wrapper := rt.worktrees.WrapperName()
	want := "dirty " + wrapper + " (agent forgotten)\ndirty " + fx.base + "\nunpushed 1 in " + wrapper + ` (agent forgotten) on "external/forgotten"`
	if check, err := rt.CleanupCheck("one", &yes); err != nil || saidBy(check) != want || !check.Whole {
		t.Fatalf("all of it is deleted: %+v %v, want %s", check, err, want)
	}
	if refused, err := rt.Remove("one", false, &yes); err != nil || refused == nil || saidBy(*refused) != want {
		t.Fatalf("all of it is deleted: %+v %v", refused, err)
	}
	if check, err := rt.CleanupCheck("one", nil); err != nil || !check.Clean() || check.Whole {
		t.Fatalf("not said, and others are there: %+v %v", check, err)
	}
	for _, id := range []string{"two", "forgotten"} {
		if _, err := rt.Remove(id, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	if check, err := rt.CleanupCheck("one", nil); err != nil || saidBy(check) != "dirty "+fx.base || check.Whole {
		t.Fatalf("not said, and it is the last: %+v %v", check, err)
	}
	if check, err := rt.CleanupCheck("one", &no); err != nil || !check.Clean() || check.Whole {
		t.Fatalf("the workspace stays: %+v %v", check, err)
	}
	if refused, err := rt.Remove("one", false, &no); err != nil || refused != nil {
		t.Fatalf("the workspace stays: %+v %v", refused, err)
	}
}

func TestTheCheckOfTheBaseClonesDoesNotWaitForAnOriginThatHangs(t *testing.T) {
	a := newLastAgent(t)
	a.commit(a.other, "m")
	before, path := askOrigins, os.Getenv("PATH")
	askOrigins = time.Second
	t.Cleanup(func() { askOrigins = before })
	t.Setenv("PATH", covOSFakeGitDir(t, `case " $* " in *" fetch "*|*" ls-remote "*) sleep 30; exit 128;; esac
PATH="`+path+`" exec git "$@"`)+string(os.PathListSeparator)+path)
	began := time.Now()
	said := saidBy(NewProjectWorktrees(a.wt, "whole", a.base, "", nil).CleanupCheckOfLast("a1", false))
	if took := time.Since(began); took > 10*time.Second || !strings.Contains(said, "(its origin could not be asked)") {
		t.Fatalf("after %s: %q", took, said)
	}
}

// The hook is in the checkouts of all projects, also in those that come later.
func TestCommitsOnMainAreRefusedInTheCheckoutsOfAllProjects(t *testing.T) {
	a := newLastAgent(t)
	refuses := func(dir string) {
		t.Helper()
		if exit, out := commitWithHooks(dir, "x"); exit == 0 || !strings.Contains(out, "qits: commits on ") {
			t.Errorf("%s: exit %d, %q", dir, exit, out)
		}
	}
	for _, dir := range []string{a.whole, a.part, a.webui, a.other} {
		refuses(dir)
	}
	a.git(a.other, "switch", "--quiet", "-c", "ticket/x")
	writeTestFile(t, filepath.Join(a.other, "m"), "")
	a.git(a.other, "add", "m")
	if exit, out := commitWithHooks(a.other, "x"); exit != 0 {
		t.Errorf("on a branch: %q", out)
	}

	a.git(a.other, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", "--name", "nested", a.url("p-1/nested"), "sub")
	third := filepath.Join(a.base, "third")
	a.git("", "clone", "--quiet", a.url("p-1/nested"), third)
	NewOriginSync(OriginSyncConfig{Worktrees: a.wt}).FetchAll()
	refuses(filepath.Join(a.other, "sub"))
	refuses(third)
}

// The runtime knows that it is in a filled workspace, and the desk's passes go on with the guards.
func TestTheRuntimeLooksAfterAllProjectsOfAFilledWorkspace(t *testing.T) {
	x := newFilledWorkspace(t)
	rt := x.runtime("", "")
	rt.startWorkspace()
	hook := x.path("other", ".git/hooks/pre-commit")
	if !there(hook) || len(rt.worktrees.wrappers()) != 2 {
		t.Fatal("the other project has no guard")
	}
	remove(t, hook)
	o := newOthers(t)
	o.o.cfg.OwnProjectID, o.o.cfg.Passed = "p-1", NewAgentWorktrees(x.path("whole"), "", "whole-whole").GuardOthers
	o.projects(project("p-1", "whole"))
	o.o.pass()
	if there(hook) {
		t.Fatal("a workspace that was not filled has other projects")
	}
	filled := NewAgentWorktrees(x.path("whole"), "", "whole-whole")
	filled.Filled()
	o.o.cfg.Passed = filled.GuardOthers
	o.o.pass()
	if !there(hook) {
		t.Fatal("no guard after a pass")
	}
}
