package workspacemode

import (
	"fmt"
	"net"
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
	// inner is an origin in the agent's directory.
	inner := func(t *testing.T, a agent) string {
		dir := filepath.Join(filepath.Dir(a.wrapper), "inner")
		mustGit(t, a.tmp, "init", "--bare", dir)
		mustGit(t, a.one, "checkout", "-b", "mine", "origin/main")
		commit(t, a.one)
		return dir
	}
	// left makes a commit on a detached HEAD of dir and moves away from it; then does the rest.
	left := func(dir func(agent) string, then ...[]string) func(*testing.T, agent) {
		return func(t *testing.T, a agent) {
			d := dir(a)
			mustGit(t, d, "checkout", "--detach", "origin/main")
			covOSCommitFile(t, d, "left.txt", "l\n", "left")
			mustGit(t, d, "commit", "--amend", "--no-edit", "--date=2020-01-01T00:00:00Z") // no other commit has that second
			mustGit(t, d, "tag", "left")
			for _, args := range append(then, []string{"tag", "-d", "left"}) {
				mustGit(t, d, args...)
			}
		}
	}
	one, two := func(a agent) string { return a.one }, func(a agent) string { return a.two }
	away := []string{"checkout", "--detach", "origin/main"}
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
		"a commit that only another remote has": {func(t *testing.T, a agent) {
			dir := inner(t, a)
			mustGit(t, a.one, "remote", "add", "scratch", dir)
			mustGit(t, a.one, "push", "scratch", "mine")
			remove(t, dir)
		}, "unpushed 1 in one on "},
		"a commit fetched from another remote": {func(t *testing.T, a agent) {
			dir := filepath.Join(a.tmp, "scratch")
			mustGit(t, a.tmp, "clone", "--quiet", a.one, dir)
			commit(t, dir)
			mustGit(t, dir, "branch", "mine")
			mustGit(t, a.one, "fetch", "--quiet", dir, "mine:refs/remotes/scratch/mine")
			mustGit(t, a.one, "checkout", "scratch/mine")
		}, "unpushed 1 in one on "},
		"an ignored clone whose commit only another remote has": {func(t *testing.T, a agent) {
			dir := ignored(t, a, filepath.Join(a.wrapper, "build", "clone"))
			commit(t, dir)
			mustGit(t, a.tmp, "init", "--bare", filepath.Join(a.tmp, "scratch"))
			mustGit(t, dir, "push", filepath.Join(a.tmp, "scratch"), "main")
			mustGit(t, dir, "remote", "add", "scratch", filepath.Join(a.tmp, "scratch"))
			mustGit(t, dir, "fetch", "--quiet", "scratch")
		}, "unpushed 1 in build/clone on "},
		"an origin in the agent's directory": {func(t *testing.T, a agent) {
			dir := inner(t, a)
			mustGit(t, a.one, "remote", "set-url", "origin", "file://"+dir)
			mustGit(t, a.one, "push", "origin", "mine")
		}, "in inner (its origin could not be asked) on mine"},
		"an origin that was in the agent's directory": {func(t *testing.T, a agent) {
			dir := inner(t, a)
			mustGit(t, a.one, "remote", "set-url", "origin", dir)
			mustGit(t, a.one, "push", "origin", "mine")
			remove(t, dir)
		}, "in inner (its origin could not be asked) on mine"},
		"an origin in the agent's directory, and no checkout": {func(t *testing.T, a agent) {
			dir := inner(t, a)
			mustGit(t, a.one, "remote", "set-url", "origin", dir)
			mustGit(t, a.one, "push", "origin", "mine")
			remove(t, a.one)
		}, "on mine"},
		"a clone of the agent's clone, which is ahead by now": {func(t *testing.T, a agent) {
			dir := ignored(t, a, filepath.Join(a.wrapper, "build", "clone"))
			mustGit(t, dir, "remote", "set-url", "origin", a.one)
			mustGit(t, dir, "fetch", "--quiet", "--tags", "origin")
			seed := filepath.Join(a.tmp, "seed-one")
			mustGit(t, seed, "checkout", "main")
			commit(t, seed)
			mustGit(t, seed, "push", "origin", "main")
			mustGit(t, a.one, "fetch", "--quiet", "origin")
		}, ""},
		"a commit in a clone of the agent's clone": {func(t *testing.T, a agent) {
			dir := ignored(t, a, filepath.Join(a.wrapper, "build", "clone"))
			mustGit(t, dir, "remote", "set-url", "origin", a.one)
			commit(t, dir)
			mustGit(t, dir, "push", "origin", "HEAD:refs/heads/mine")
		}, "unpushed 1 in build/clone on "},
		"its checkout is deleted": {func(t *testing.T, a agent) {
			if err := os.RemoveAll(a.one); err != nil {
				t.Fatal(err)
			}
		}, ""},
		"an ignored clone --no-checkout": {func(t *testing.T, a agent) {
			dir := filepath.Join(a.wrapper, "build", "clone")
			ignored(t, a, dir+"2")
			mustGit(t, a.tmp, "clone", "--quiet", "--no-checkout", filepath.Join(a.tmp, "one"), dir)
		}, ""},
		"a commit in an ignored clone --no-checkout": {func(t *testing.T, a agent) {
			dir := filepath.Join(a.wrapper, "build", "clone")
			ignored(t, a, dir+"2")
			mustGit(t, a.tmp, "clone", "--quiet", "--no-checkout", filepath.Join(a.tmp, "one"), dir)
			mustGit(t, dir, "commit", "--allow-empty", "-m", "work")
		}, "unpushed 1 in build/clone on main"},
		"left by submodule update": {func(t *testing.T, a agent) {
			commit(t, a.one)
			mustGit(t, a.wrapper, "submodule", "update", "components/one")
		}, "unpushed 1 in one on reflog"},
		"left in a worktree of the base clone": {left(two, away), "unpushed 1 in two on reflog"},
		"left, then rebased and left": {left(one, []string{"-c", "rebase.autoStash=false", "rebase", "--force-rebase", "HEAD~1"}, []string{"commit", "--amend", "-m", "again"}, away),
			"unpushed 1 in one on reflog"},
		"not left: amended":              {left(two, []string{"commit", "--amend", "-m", "again"}, []string{"reset", "--hard", "origin/main"}), ""},
		"not left: reset":                {left(two, []string{"reset", "--hard", "origin/main"}, away), ""},
		"not left: a branch, then reset": {left(two, []string{"checkout", "-b", "mine"}, []string{"reset", "--hard", "origin/main"}, away), ""},
		"not left: on a branch that is squashed": {left(two, []string{"checkout", "-b", "mine"}, []string{"commit", "--allow-empty", "-m", "more"},
			[]string{"reset", "--soft", "origin/main"}, []string{"commit", "-m", "squashed"}, []string{"push", "origin", "mine"}), "inRelease 1 in two on mine"},
		"not left: picked": {left(two, away, []string{"checkout", "-b", "mine"}, []string{"commit", "--allow-empty", "-m", "before"},
			[]string{"cherry-pick", "left"}, []string{"push", "origin", "mine"}), "inRelease 2 in two on mine"},
		"not left: rebased": {left(two, []string{"branch", "mine"}, away, []string{"commit", "--allow-empty", "-m", "before"}, []string{"tag", "t"},
			[]string{"rebase", "HEAD", "mine"}, []string{"push", "origin", "mine"}, []string{"tag", "-d", "t"}), "inRelease 2 in two on mine"},
		"not left: pulled": {left(two, []string{"push", "origin", "HEAD:main"}, []string{"reset", "--hard", "HEAD~1"},
			[]string{"pull", "origin", "main"}, away), ""},
		"not left: a release that only its commit names": {func(t *testing.T, a agent) {
			seed := filepath.Join(a.tmp, "seed-two")
			covOSCommitFile(t, seed, "release.txt", "r\n", "release")
			mustGit(t, seed, "commit", "--amend", "--no-edit", "--date=2019-01-01T00:00:00Z")
			mustGit(t, seed, "push", "origin", "HEAD:refs/tags/v2")
			mustGit(t, a.two, "fetch", "--quiet", "--no-tags", filepath.Join(a.tmp, "two"), "refs/tags/v2")
			mustGit(t, a.two, "checkout", "--detach", "FETCH_HEAD")
			mustGit(t, a.two, "checkout", "--detach", "origin/main")
		}, ""},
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
			mustGit(t, seed, "commit", "--amend", "--no-edit", "--date=2019-01-01T00:00:00Z")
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
			if strings.HasPrefix(name, "not left") && strings.Contains(strings.Join(said, "\n"), "reflog") {
				t.Fatalf("%q", said)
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

// The base clone has the submodule two, whose config the agent wrote. The daemon does not fetch or push two with the
// workspace's credential, and git must not do it on the way when the commit that the wrapper records for it moves.
func TestNoCredentialForASubmoduleWithAConfigOfTheAgents(t *testing.T) {
	for name, do := range map[string]func(t *testing.T, f *outsideSubmodules){
		"cleanup check": func(t *testing.T, f *outsideSubmodules) { f.wt.CleanupCheck("a1") },
		"cleanup check, by the branch": func(t *testing.T, f *outsideSubmodules) {
			mustGit(t, filepath.Join(f.tmp, "origin.git"), "update-ref", "refs/heads/main", "main~1")
			f.wt.CleanupCheck("a1")
		},
		"new agent": func(t *testing.T, f *outsideSubmodules) {
			if _, err := f.wt.Ensure("a2", "ticket/x"); err != nil {
				t.Fatal(err)
			}
		},
		"fetch": func(t *testing.T, f *outsideSubmodules) { f.sync.FetchAll() },
		"push": func(t *testing.T, f *outsideSubmodules) {
			f.sync.Push(f.base, map[string]string{AgentCredentialEnv: "tok"}, "external/a1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutsideSubmodules(t)
			t.Setenv(AgentCredentialEnv, "tok")
			two := f.initOutside(t, "two")
			wrapper, err := f.wt.Ensure("a1", "external/a1")
			if err != nil {
				t.Fatal(err)
			}
			covOSCommitFile(t, filepath.Join(wrapper, "components", "two"), "work.txt", "w\n", "work")
			mustGit(t, filepath.Join(wrapper, "components", "two"), "branch", "external/a1")
			mustGit(t, two, "checkout", "external/a1")
			mustGit(t, wrapper, "commit", "-am", "work")

			seed := filepath.Join(f.tmp, "seed-two")
			covOSCommitFile(t, seed, "new.txt", "n\n", "new")
			mustGit(t, seed, "push", "origin", "main")
			mover := filepath.Join(f.tmp, "mover")
			mustGit(t, f.tmp, "clone", "--quiet", mustGit(t, f.base, "config", "remote.origin.url"), mover)
			mustGit(t, mover, "update-index", "--cacheinfo", "160000,"+mustGit(t, seed, "rev-parse", "HEAD")+",components/two")
			mustGit(t, mover, "commit", "-m", "two moves")
			mustGit(t, mover, "push", "origin", "main", "main:ticket/x", "main:external/a1")

			ran, ssh := filepath.Join(f.tmp, "ran"), filepath.Join(f.tmp, "ssh")
			writeTestFile(t, ssh, "#!/bin/sh\necho \"${"+AgentCredentialEnv+":+with the credential}\" >> "+ran+"\nexit 1\n")
			if err := os.Chmod(ssh, 0o755); err != nil {
				t.Fatal(err)
			}
			mustGit(t, two, "config", "core.sshCommand", ssh)
			mustGit(t, two, "remote", "set-url", "origin", "ssh://host.invalid/two")
			mustGit(t, f.base, "config", "push.recurseSubmodules", "on-demand")
			do(t, f)
			if said, err := os.ReadFile(ran); err == nil {
				t.Fatalf("the agent's program ran: %q", said)
			}
		})
	}
}

// The caller of the check waits 30 s.
func TestTheCleanupCheckDoesNotWaitForAnOriginThatHangs(t *testing.T) {
	f := newOutsideSubmodules(t)
	two := f.initOutside(t, "two")
	wrapper, err := f.wt.Ensure("a1", "external/a1")
	if err != nil {
		t.Fatal(err)
	}
	covOSCommitFile(t, filepath.Join(wrapper, "components", "two"), "work.txt", "w\n", "work")
	l, err := net.Listen("tcp", "127.0.0.1:0") // nobody accepts
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	mustGit(t, two, "remote", "set-url", "origin", "http://"+l.Addr().String()+"/two")
	f.wt.Refresh()
	defer func(d time.Duration) { askOrigins = d }(askOrigins)
	askOrigins = time.Second
	done := make(chan CleanupCheck, 1)
	go func() { done <- f.wt.CleanupCheck("a1") }()
	select {
	case check := <-done:
		if len(check.Unpushed) != 1 || check.Unpushed[0].Commits != 1 {
			t.Fatalf("%+v", check)
		}
	case <-time.After(20 * time.Second):
		l.Close()
		<-done
		t.Fatal("it waits for the origin")
	}
}
