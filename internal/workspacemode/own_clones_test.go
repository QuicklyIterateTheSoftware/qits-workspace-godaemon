package workspacemode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The base clone has the submodule two and not one, which the wrapper records at a commit that only a tag has. The
// agent a1 made one itself.
func TestTheCleanupCheckLooksIntoTheAgentsOwnClones(t *testing.T) {
	type agent struct {
		*outsideSubmodules
		wrapper, one, two string
	}
	commit := func(t *testing.T, dir string) { covOSCommitFile(t, dir, "work.txt", "w\n", "work") }
	half := func(t *testing.T, a agent) string {
		gitDir := gitDirOf(a.one)
		for _, path := range []string{"index", "logs", filepath.Join("refs", "heads")} {
			if err := os.RemoveAll(filepath.Join(gitDir, path)); err != nil {
				t.Fatal(err)
			}
		}
		writeTestFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
		remove(t, filepath.Join(a.one, "one.txt"), filepath.Join(a.one, "release.txt"))
		return gitDir
	}
	ignored := func(t *testing.T, a agent, dir string) string {
		covOSCommitFile(t, a.wrapper, ".gitignore", "build/\n", "ignore")
		mustGit(t, a.wrapper, "push", "origin", "HEAD:main")
		mustGit(t, a.tmp, "clone", "--quiet", filepath.Join(a.tmp, "one"), dir)
		return dir
	}
	for name, c := range map[string]struct {
		do   func(t *testing.T, a agent)
		want string // in the check; "" is delivered
	}{
		"untouched, at a commit that only a tag of the origin has": {func(*testing.T, agent) {}, ""},
		"update --init --recursive": {func(t *testing.T, a agent) {
			mustGit(t, a.wrapper, "submodule", "update", "--init", "--recursive")
		}, ""},
		"merged since": {func(t *testing.T, a agent) {
			mustGit(t, a.one, "checkout", "-b", "external/a1", "origin/main")
			commit(t, a.one)
			mustGit(t, a.one, "push", "origin", "external/a1")
			mustGit(t, filepath.Join(a.tmp, "one"), "update-ref", "refs/heads/main", "external/a1")
			mustGit(t, filepath.Join(a.tmp, "one"), "branch", "-D", "external/a1")
		}, ""},
		"pushed, not merged": {func(t *testing.T, a agent) {
			mustGit(t, a.one, "checkout", "-b", "external/a1", "origin/main")
			commit(t, a.one)
			mustGit(t, a.one, "push", "origin", "external/a1")
		}, "inRelease 1 in one on external/a1"},
		"the origin does not answer": {func(t *testing.T, a agent) {
			if err := os.Rename(filepath.Join(a.tmp, "one"), filepath.Join(a.tmp, "away")); err != nil {
				t.Fatal(err)
			}
		}, "unpushed 1 in one (its origin could not be asked) on "},
		"a config that sends git elsewhere": {func(t *testing.T, a agent) {
			mustGit(t, a.one, "config", "remote.origin.uploadpack", "true")
		}, "unpushed 1 in one (its origin could not be asked) on "},
		"a tag of the agent": {func(t *testing.T, a agent) {
			commit(t, a.one)
			mustGit(t, a.one, "tag", "mine")
			mustGit(t, a.one, "checkout", "origin/main")
		}, "unpushed 1 in one on tag mine"},
		"a commit on a detached HEAD": {func(t *testing.T, a agent) { commit(t, a.one) }, "unpushed 1 in one on "},
		"a commit on a branch, HEAD elsewhere": {func(t *testing.T, a agent) {
			mustGit(t, a.one, "checkout", "-b", "mine")
			commit(t, a.one)
			mustGit(t, a.one, "checkout", "origin/main")
		}, "unpushed 1 in one on mine"},
		"a stash": {func(t *testing.T, a agent) {
			writeTestFile(t, filepath.Join(a.one, "one.txt"), "MINE\n")
			mustGit(t, a.one, "stash")
		}, "unpushed 2 in one on stash"},
		"a commit, then deinit": {func(t *testing.T, a agent) {
			mustGit(t, a.one, "checkout", "-b", "mine")
			commit(t, a.one)
			mustGit(t, a.wrapper, "submodule", "deinit", "-f", "components/one")
		}, "unpushed 1 in one (has no checkout now, its clone is "},
		"deinit": {func(t *testing.T, a agent) {
			mustGit(t, a.wrapper, "submodule", "deinit", "-f", "components/one")
		}, ""},
		"a commit in an ignored clone": {func(t *testing.T, a agent) {
			commit(t, ignored(t, a, filepath.Join(a.wrapper, "build", "ü x", "clone")))
		}, "unpushed 1 in build/ü x/clone on main"},
		"an edit in an ignored clone": {func(t *testing.T, a agent) {
			writeTestFile(t, filepath.Join(ignored(t, a, filepath.Join(a.wrapper, "build")), "one.txt"), "MINE\n")
		}, "dirty build"},
		"an ignored clone without work": {func(t *testing.T, a agent) {
			ignored(t, a, filepath.Join(a.wrapper, "build", "clone"))
		}, ""},
		"an ignored .git that names nothing": {func(t *testing.T, a agent) {
			writeTestFile(t, filepath.Join(filepath.Dir(ignored(t, a, filepath.Join(a.wrapper, "build", "clone"))), ".git"), "gitdir: ../nowhere\n")
		}, ""},
		"a commit in a clone beside the wrapper": {func(t *testing.T, a agent) {
			beside := filepath.Join(filepath.Dir(a.wrapper), "beside")
			mustGit(t, a.tmp, "clone", "--quiet", filepath.Join(a.tmp, "one"), beside)
			commit(t, beside)
		}, "unpushed 1 in ../beside on main"},
		"a half clone": {func(t *testing.T, a agent) { half(t, a) }, ""},
		"a half clone with a commit that no ref has": {func(t *testing.T, a agent) {
			commit(t, a.one)
			half(t, a)
		}, "dirty components/one (could not be read: it has no commit; it is the agent's own clone; repair it, or delete "},
		"a half clone with a file": {func(t *testing.T, a agent) {
			half(t, a)
			writeTestFile(t, filepath.Join(a.one, "mine"), "")
		}, "dirty components/one (could not be read: it has no commit"},
		"an own clone cut off in its checkout": {func(t *testing.T, a agent) {
			remove(t, filepath.Join(gitDirOf(a.one), "index"), filepath.Join(a.one, "one.txt"))
		}, "dirty one (git was killed while it made this checkout; delete "},
		"an own clone with a broken config": {func(t *testing.T, a agent) {
			writeTestFile(t, filepath.Join(gitDirOf(a.one), "config"), "[broken")
		}, "it is the agent's own clone; repair it, or delete "},
		"a submodule of the base cloned anew": {func(t *testing.T, a agent) {
			if err := os.RemoveAll(filepath.Join(a.base, ".git", "modules", "two")); err != nil {
				t.Fatal(err)
			}
		}, "dirty components/two (could not be read: its .git is no repository; the clone that it names is gone, as after the base clone was made anew; keep "},
		"a broken config in the base": {func(t *testing.T, a agent) {
			writeTestFile(t, filepath.Join(a.base, ".git", "modules", "two", "config"), "[broken")
		}, "modules/two/worktrees/two or the clone in the base clone that it belongs to; a broken config there stops every agent)"},
	} {
		t.Run(name, func(t *testing.T) {
			a := agent{outsideSubmodules: newOutsideSubmodules(t)}
			seed := filepath.Join(a.tmp, "seed-one")
			mustGit(t, seed, "checkout", "--detach")
			covOSCommitFile(t, seed, "release.txt", "r\n", "release")
			mustGit(t, seed, "tag", "v1")
			mustGit(t, seed, "push", "origin", "v1")
			mustGit(t, a.base, "update-index", "--cacheinfo", "160000,"+mustGit(t, seed, "rev-parse", "HEAD")+",components/one")
			mustGit(t, a.base, "commit", "-m", "one at v1")
			mustGit(t, a.base, "push", "origin", "main")
			a.initOutside(t, "two")
			var err error
			if a.wrapper, err = a.wt.Ensure("a1", "external/a1"); err != nil {
				t.Fatal(err)
			}
			a.one, a.two = filepath.Join(a.wrapper, "components", "one"), filepath.Join(a.wrapper, "components", "two")
			mustGit(t, a.wrapper, "submodule", "update", "--init", "components/one")

			c.do(t, a)
			check := a.wt.CleanupCheck("a1")
			said := []string{}
			for _, d := range check.Dirty {
				said = append(said, "dirty "+d)
			}
			for _, l := range check.Unpushed {
				said = append(said, fmt.Sprintf("unpushed %d in %s on %s", l.Commits, l.Repository, V(l.Branch)))
			}
			for _, l := range check.InRelease {
				said = append(said, fmt.Sprintf("inRelease %d in %s on %s", l.Commits, l.Repository, V(l.Branch)))
			}
			if all := strings.Join(said, "\n"); !strings.Contains(all, c.want) || c.want == "" && all != "" {
				t.Fatalf("the check says %q, want %q\n%s", all, c.want, a.logs)
			}
			if c.want == "" && !check.Delivered() {
				t.Fatalf("%+v", check)
			}
		})
	}
}

// An agent's own clone can be on a branch that the base clone has too, with other work.
func TestRemoveLeavesABranchOfTheBaseCloneThatOnlyHasTheNameOfTheAgents(t *testing.T) {
	f := newOutsideSubmodules(t)
	wrapper, err := f.wt.Ensure("a1", "external/a1")
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, wrapper, "submodule", "update", "--init", "components/one")
	mustGit(t, filepath.Join(wrapper, "components", "one"), "checkout", "-b", "ticket/x")
	mustGit(t, f.initOutside(t, "one"), "branch", "ticket/x")
	if err := f.wt.Remove("a1"); err != nil {
		t.Fatal(err)
	}
	if !HasRef(filepath.Join(f.base, "components", "one"), "refs/heads/ticket/x") {
		t.Fatal("the branch of the base clone is gone")
	}
}

func TestTheSearchForClonesHasALimit(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a/.git", "a/b/c/.git", "z"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	later := time.Now().Add(time.Hour)
	if found, all := checkoutsBelow([]string{root}, 9, later); len(found) != 2 || !all {
		t.Fatalf("%v %v", found, all)
	}
	// The upper ones are found first.
	if found, all := checkoutsBelow([]string{root}, 3, later); len(found) != 1 || all {
		t.Fatalf("%v %v", found, all)
	}
	if _, all := checkoutsBelow([]string{root}, 9, time.Now().Add(-time.Second)); all {
		t.Fatal("it says that it looked everywhere after its time")
	}
}
