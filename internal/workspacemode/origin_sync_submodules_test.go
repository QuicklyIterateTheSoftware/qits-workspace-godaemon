package workspacemode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// qits-4346: a submodule that origin adds after provisioning gets initialised by the
// next sync, and an already initialised submodule is left where it is.
func TestOriginSyncInitialisesSubmoduleAddedAfterProvisioning(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	tmp := t.TempDir()
	newBare := func(name, file string) string {
		bare := filepath.Join(tmp, "proj", name)
		seed := filepath.Join(tmp, "seed-"+name)
		mustGit(t, tmp, "init", "--bare", "-b", "main", bare)
		mustGit(t, tmp, "clone", bare, seed)
		covOSCommitFile(t, seed, file, name+"\n", "init "+name)
		mustGit(t, seed, "push", "origin", "main")
		return seed
	}
	wrapperSeed := newBare("repo", "README.md")
	oldSeed := newBare("old", "old.txt")
	newBare("new", "new.txt")

	mustGit(t, wrapperSeed, "submodule", "add", "--name", "old", "../old", "components/old")
	mustGit(t, wrapperSeed, "commit", "-m", "add old")
	mustGit(t, wrapperSeed, "push", "origin", "main")

	env := ProvisionEnv{WorkspaceID: "ws", ProjectID: "proj", RepoName: "repo", GitBaseURL: "file://" + tmp}
	base := filepath.Join(tmp, "base")
	if !ProvisionDir(base, env, func(Message) {}) {
		t.Fatal("provisioning failed")
	}
	oldDir := filepath.Join(base, "components", "old")
	oldHead := mustGit(t, oldDir, "rev-parse", "HEAD")

	// Upstream: move the old submodule's pin and add a new submodule.
	covOSCommitFile(t, oldSeed, "old2.txt", "two\n", "old two")
	mustGit(t, oldSeed, "push", "origin", "main")
	mustGit(t, filepath.Join(wrapperSeed, "components", "old"), "pull", "--quiet", "origin", "main")
	mustGit(t, wrapperSeed, "add", "components/old")
	mustGit(t, wrapperSeed, "submodule", "add", "--name", "new", "../new", "components/new")
	mustGit(t, wrapperSeed, "commit", "-m", "add new")
	mustGit(t, wrapperSeed, "push", "origin", "main")

	wt := NewAgentWorktrees(base, filepath.Join(tmp, "agents"), "repo")
	s := NewOriginSync(OriginSyncConfig{Worktrees: wt, ProvisionEnv: env})
	s.SetStandingAgents(func() []string { return []string{"agent"} })
	if failures := s.FetchAll(); failures != 0 {
		t.Fatalf("FetchAll failures = %d", failures)
	}

	newDir := filepath.Join(base, "components", "new")
	if _, err := os.Stat(filepath.Join(newDir, "new.txt")); err != nil {
		t.Fatalf("new submodule not initialised: %v", err)
	}
	if got := mustGit(t, newDir, "config", "remote.origin.url"); got != "file://"+tmp+"/proj/new" {
		t.Fatalf("new submodule origin = %q", got)
	}
	if got := mustGit(t, oldDir, "rev-parse", "HEAD"); got != oldHead {
		t.Fatalf("initialised submodule moved: %s -> %s", oldHead, got)
	}
	found := false
	for _, r := range wt.Repositories() {
		found = found || r.Path == "components/new"
	}
	if !found {
		t.Fatal("repository list does not show the new submodule")
	}
	if n := s.WarningCount("submodules:" + repoTarget(wt, wt.Repositories()[0]).where); n != 0 {
		t.Fatalf("warnings = %d, want 0", n)
	}

	// A failed init is retried on the next tick even when HEAD does not move.
	mustGit(t, wrapperSeed, "submodule", "add", "--name", "gone", "../new", "components/gone")
	mustGit(t, wrapperSeed, "config", "--file", ".gitmodules", "submodule.gone.url", "../missing")
	mustGit(t, wrapperSeed, "add", ".gitmodules")
	mustGit(t, wrapperSeed, "commit", "-m", "add broken")
	mustGit(t, wrapperSeed, "push", "origin", "main")
	s.FetchAll()
	if _, err := os.Stat(filepath.Join(base, "components", "gone", ".git")); err == nil {
		t.Fatal("broken submodule should not be initialised yet")
	}
	if err := os.Rename(filepath.Join(tmp, "proj", "new"), filepath.Join(tmp, "proj", "missing")); err != nil {
		t.Fatal(err)
	}
	s.FetchAll()
	if _, err := os.Stat(filepath.Join(base, "components", "gone", "new.txt")); err != nil {
		t.Fatalf("retry did not initialise: %v", err)
	}

	// A submodule missing while HEAD does not move (e.g. lost before a restart) is
	// initialised on the next tick too.
	if err := os.RemoveAll(newDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s.FetchAll()
	if _, err := os.Stat(filepath.Join(newDir, "new.txt")); err != nil {
		t.Fatalf("missing submodule not initialised without a HEAD move: %v", err)
	}
}

func TestProvisionEnvForTarget(t *testing.T) {
	baseEnv := ProvisionEnv{
		WorkspaceID: "ws-1",
		ProjectID:   "p-1",
		RepoName:    "whole-whole",
		GitBaseURL:  "file:///tmp/git",
	}
	own := &AgentWorktrees{project: "whole", other: false}
	other := &AgentWorktrees{project: "other", other: true}

	t.Run("primary project keeps baseEnv", func(t *testing.T) {
		for _, w := range []*AgentWorktrees{nil, own} {
			got, ok := provisionEnvForTarget("file:///tmp/git", baseEnv, syncTarget{
				originURL: "file:///elsewhere/ignored",
				worktrees: w,
			})
			if !ok || got != baseEnv {
				t.Fatalf("w=%v: got (%+v, %v), want (%+v, true)", w, got, ok, baseEnv)
			}
		}
	})

	t.Run("other project wrapper and submodule extract project and repo", func(t *testing.T) {
		for _, c := range []struct {
			gitBase, origin, wantProject, wantRepo string
		}{
			{"file:///tmp/git", "file:///tmp/git/p-2/other-other", "p-2", "other-other"},
			{"file:///tmp/git/", "file:///tmp/git/p-2/other-other/", "p-2", "other-other"},
			{"file:///tmp/git", "file:///tmp/git/p-2/part", "p-2", "part"},
		} {
			got, ok := provisionEnvForTarget(c.gitBase, baseEnv, syncTarget{
				originURL: c.origin,
				worktrees: other,
			})
			if !ok || got.ProjectID != c.wantProject || got.RepoName != c.wantRepo || got.WorkspaceID != baseEnv.WorkspaceID {
				t.Fatalf("origin=%q: got (%+v, %v), want project=%q repo=%q", c.origin, got, ok, c.wantProject, c.wantRepo)
			}
		}
	})

	t.Run("other project malformed or foreign origin never falls back to primary", func(t *testing.T) {
		for _, c := range []struct {
			gitBase, origin string
		}{
			{"file:///tmp/git", ""},
			{"file:///tmp/git", "file:///foreign/p-2/other-other"},
			{"file:///tmp/git", "file:///tmp/git/p-2"},
			{"file:///tmp/git", "file:///tmp/git/p-2/"},
			{"file:///tmp/git", "file:///tmp/git//other-other"},
			{"file:///tmp/git", "file:///tmp/git/p-2/a/b"},
			{"", "/p-2/other-other"},
		} {
			if got, ok := provisionEnvForTarget(c.gitBase, baseEnv, syncTarget{
				originURL: c.origin,
				worktrees: other,
			}); ok || got.ProjectID != "" {
				t.Fatalf("gitBase=%q origin=%q: got (%+v, %v), want (zero, false)", c.gitBase, c.origin, got, ok)
			}
		}
	})
}

// qits-5822: in a standing workspace, OriginSync fast-forwards sibling project base checkouts
// even before any worktree exists in them, materializes newly added submodules using that
// project's own ProjectID, updates its repository list and commit guard, and retries failures.
func TestOriginSyncFastForwardsAndInitialisesSubmodulesInOtherProject(t *testing.T) {
	pauses := submoduleRetryPauses
	submoduleRetryPauses = nil
	t.Cleanup(func() { submoduleRetryPauses = pauses })

	x := newManyProjects(t)
	x.sync.provisionEnv = x.env()
	x.sync.SetStandingAgents(func() []string { return []string{"stand-1"} })

	// No worktree exists in "other" yet: inUse() must keep only "whole", while all() includes "other".
	if inUse, lost := x.rt.projects.inUse(); len(inUse) != 1 || len(lost) != 0 {
		t.Fatalf("inUse before worktrees = %v, lost = %v", inUse, lost)
	}
	all, lost := x.rt.projects.all()
	if len(all) != 2 || len(lost) != 0 {
		t.Fatalf("all = %v, lost = %v", all, lost)
	}

	// Create distinct repos at p-1/added and p-2/added so a wrong ProjectID would clone the wrong repo.
	initBareRepoWithCommit(t, filepath.Join(x.git, "p-1", "added"))
	x.push("p-1/added", func(w string) { writeTestFile(t, filepath.Join(w, "primary.txt"), "primary\n") })
	initBareRepoWithCommit(t, filepath.Join(x.git, "p-2", "added"))
	x.push("p-2/added", func(w string) { writeTestFile(t, filepath.Join(w, "other.txt"), "other\n") })

	oldPartDir := x.path("other", "components/part")
	oldPartHead := x.head(oldPartDir)

	// Upstream: advance p-2/part (pinned in p-2/other-other) and add components/added to p-2/other-other.
	newPartHead := x.push("p-2/part", func(w string) { writeTestFile(t, filepath.Join(w, "part2.txt"), "two\n") })
	newOtherHead := x.push("p-2/other-other", func(w string) {
		runTestGit(t, w, "update-index", "--cacheinfo", "160000,"+newPartHead+",components/part")
		if err := os.MkdirAll(filepath.Join(w, "components/part"), 0o755); err != nil {
			t.Fatal(err)
		}
		x.addSubmodule(w, "added", "components/added")
	})

	if failures := x.sync.FetchAll(); failures != 0 {
		t.Fatalf("FetchAll failures = %d", failures)
	}

	// Base checkout of "other" fast-forwarded, existing submodule stayed untouched, new submodule initialized from p-2.
	if got := x.head(x.path("other")); got != newOtherHead {
		t.Fatalf("other HEAD = %s, want %s", got, newOtherHead)
	}
	if got := x.head(oldPartDir); got != oldPartHead {
		t.Fatalf("existing submodule moved: %s -> %s", oldPartHead, got)
	}
	addedDir := x.path("other", "components/added")
	if !there(filepath.Join(addedDir, "other.txt")) || there(filepath.Join(addedDir, "primary.txt")) {
		t.Fatalf("added submodule was not cloned from p-2/added")
	}
	if got := repoOriginURL(addedDir); got != x.url("p-2/added") {
		t.Fatalf("added submodule origin = %q, want %q", got, x.url("p-2/added"))
	}

	// "other"'s own repository list immediately sees the new submodule and keeps recorded origins.
	otherW, err := x.rt.projects.other("other")
	if err != nil {
		t.Fatalf("other worktrees: %v", err)
	}
	var paths []string
	for _, r := range otherW.Repositories() {
		paths = append(paths, r.Path)
		if r.OriginURL == "" {
			t.Errorf("repo %q lost its recorded OriginURL", r.Path)
		}
	}
	if !slices.Contains(paths, "components/added") {
		t.Fatalf("other Repositories() = %v, missing components/added", paths)
	}

	// Commit guard installed on the newly materialized submodule carries other's wrapper name.
	commonDir := strings.TrimSpace(runTestGit(t, addedDir, "rev-parse", "--git-common-dir"))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(addedDir, commonDir)
	}
	hook, err := os.ReadFile(filepath.Join(commonDir, "hooks", "pre-commit"))
	if err != nil {
		t.Fatalf("pre-commit hook missing on new submodule: %v", err)
	}
	if !strings.Contains(string(hook), "wrapper='other-other'") {
		t.Fatalf("pre-commit hook = %q, want wrapper='other-other'", string(hook))
	}

	// PushCycle pushes commits from an item worktree of the newly materialized submodule with ProjectSlug="other".
	itemDir := x.itemOf("other-5", "added", "other", "components/added")
	commitHead := x.commit(itemDir)
	pushed := x.sync.PushCycle()
	if len(pushed) != 1 || V(pushed[0].ProjectSlug) != "other" || V(pushed[0].Repository) != "added" || V(pushed[0].SHA) != commitHead {
		t.Fatalf("pushed = %+v", pushed)
	}
	if got := strings.TrimSpace(runTestGit(t, filepath.Join(x.git, "p-2/added"), "rev-parse", "refs/heads/ticket/other-5")); got != commitHead {
		t.Fatalf("p-2/added branch at %q, want %s", got, commitHead)
	}

	// Failed submodule init in "other" warns under "submodules:other: the wrapper" and retries without HEAD moving.
	x2 := newManyProjects(t)
	x2.sync.provisionEnv = x2.env()
	x2.sync.SetStandingAgents(func() []string { return []string{"stand-1"} })
	initBareRepoWithCommit(t, filepath.Join(x2.git, "p-2", "seed"))
	x2.push("p-2/seed", func(w string) { writeTestFile(t, filepath.Join(w, "later.txt"), "later\n") })
	retryHead := x2.push("p-2/other-other", func(w string) {
		runTestGit(t, w, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", "--name", "later", "../seed", "components/later")
		runTestGit(t, w, "config", "--file", ".gitmodules", "submodule.later.url", "../missing-later")
	})

	if failures := x2.sync.FetchAll(); failures != 0 {
		t.Fatalf("FetchAll failures = %d", failures)
	}
	if got := x2.head(x2.path("other")); got != retryHead {
		t.Fatalf("other HEAD = %s, want %s", got, retryHead)
	}
	if there(x2.path("other", "components/later/.git")) {
		t.Fatal("broken submodule should not be initialised yet")
	}
	if n := x2.sync.WarningCount("submodules:other: the wrapper"); n != 1 {
		t.Fatalf("warning count = %d, want 1", n)
	}

	// Make p-2/missing-later available without moving other's HEAD: next tick retries and clears the warning.
	if err := os.Rename(filepath.Join(x2.git, "p-2", "seed"), filepath.Join(x2.git, "p-2", "missing-later")); err != nil {
		t.Fatal(err)
	}
	if failures := x2.sync.FetchAll(); failures != 0 {
		t.Fatalf("retry FetchAll failures = %d", failures)
	}
	if !there(x2.path("other", "components/later/later.txt")) {
		t.Fatal("retry did not initialise components/later")
	}
	if n := x2.sync.WarningCount("submodules:other: the wrapper"); n != 0 {
		t.Fatalf("warning count after retry = %d, want 0", n)
	}
}
