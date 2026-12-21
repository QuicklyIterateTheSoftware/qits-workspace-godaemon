package workspacemode

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type outsideSubmodules struct {
	tmp, base string
	wt        *AgentWorktrees
	sync      *OriginSync
	logs      *bytes.Buffer
	now       time.Time
}

// newOutsideSubmodules builds a base clone declaring the submodules one and two, neither
// of them initialised, and a sync whose standing agent is "stand".
func newOutsideSubmodules(t *testing.T) *outsideSubmodules {
	t.Helper()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	tmp, _, seed, base, agentsRoot := covOSInitOriginAndBase(t)
	for _, name := range []string{"one", "two"} {
		bare := filepath.Join(tmp, name)
		subSeed := filepath.Join(tmp, "seed-"+name)
		mustGit(t, tmp, "init", "--bare", "-b", "main", bare)
		mustGit(t, tmp, "clone", bare, subSeed)
		covOSCommitFile(t, subSeed, name+".txt", name+"\n", "init "+name)
		mustGit(t, subSeed, "push", "origin", "main")
		mustGit(t, seed, "submodule", "add", "--name", name, "../"+name, "components/"+name)
	}
	mustGit(t, seed, "commit", "-m", "add submodules")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, base, "pull", "--quiet", "--ff-only")

	f := &outsideSubmodules{tmp: tmp, base: base, logs: &bytes.Buffer{}, now: time.Now()}
	logger := slog.New(slog.NewTextHandler(f.logs, nil))
	f.wt = NewAgentWorktrees(base, agentsRoot, "wrapper")
	f.wt.SetLogger(logger)
	f.sync = NewOriginSync(OriginSyncConfig{
		Worktrees: f.wt,
		AgentEnvironment: func(string) (map[string]string, bool) {
			return map[string]string{AgentCredentialEnv: "tok"}, true
		},
		AutoPush: true,
		Logger:   logger,
	})
	f.sync.SetStandingAgent(func() string { return "stand" })
	return f
}

func (f *outsideSubmodules) initOutside(t *testing.T, name string) string {
	t.Helper()
	mustGit(t, f.base, "submodule", "update", "--init", "components/"+name)
	return filepath.Join(f.base, "components", name)
}

func (f *outsideSubmodules) paths() string {
	var out []string
	for _, r := range f.wt.Repositories() {
		out = append(out, r.Path)
	}
	return strings.Join(out, ",")
}

// qits-4347: a submodule somebody else initialises is pushed and fetched without a restart.
func TestOriginSyncCoversSubmoduleInitialisedOutsideTheDaemon(t *testing.T) {
	f := newOutsideSubmodules(t)
	f.wt.InstallGuards()
	if got := f.sync.PushCycle(); len(got) != 0 {
		t.Fatalf("nothing to push yet, got %+v", got)
	}

	sub := f.initOutside(t, "one")
	item := filepath.Join(f.tmp, "worktrees", "qits-1", "one")
	mustGit(t, sub, "worktree", "add", "-b", "ticket/qits-1", item, "origin/main")
	head := covOSCommitFile(t, item, "work.txt", "w\n", "work")

	if got := f.sync.PushCycle(); len(got) != 1 || V(got[0].SHA) != head || V(got[0].Repository) != "one" {
		t.Fatalf("pushed = %+v, want one at %s", got, head)
	}
	if got := mustGit(t, filepath.Join(f.tmp, "one"), "rev-parse", "refs/heads/ticket/qits-1"); got != head {
		t.Fatalf("origin has %s, want %s", got, head)
	}
	hook, err := os.ReadFile(filepath.Join(f.base, ".git", "modules", "one", "hooks", "pre-commit"))
	if err != nil || !strings.Contains(string(hook), CommitGuardMarker) {
		t.Fatalf("no commit guard in the new submodule: %v", err)
	}

	// The fetch cycle notices one on its own too.
	sub = f.initOutside(t, "two")
	upstream := covOSCommitFile(t, filepath.Join(f.tmp, "seed-two"), "more.txt", "m\n", "more")
	mustGit(t, filepath.Join(f.tmp, "seed-two"), "push", "origin", "main")
	if failures := f.sync.FetchAll(); failures != 0 {
		t.Fatalf("FetchAll failures = %d", failures)
	}
	if got := mustGit(t, sub, "rev-parse", "origin/main"); got != upstream {
		t.Fatalf("origin/main = %s, want %s", got, upstream)
	}
}

func TestRepositoryListStartsNoGitWhileNothingChanges(t *testing.T) {
	f := newOutsideSubmodules(t)
	sub := f.initOutside(t, "one")
	if got := f.paths(); got != ",components/one" {
		t.Fatalf("paths = %q", got)
	}

	calls := filepath.Join(f.tmp, "git-calls")
	path := os.Getenv("PATH")
	t.Setenv("PATH", covOSFakeGitDir(t, `echo "$@" >> "`+calls+`"
PATH="`+path+`" exec git "$@"`)+string(os.PathListSeparator)+path)
	count := func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "\n")
	}
	for range 5 {
		f.paths()
	}
	if n := count(); n != 0 {
		t.Fatalf("%d git processes without a change, want 0", n)
	}

	// Ordinary work in a listed checkout is no change either.
	mustGit(t, sub, "branch", "--track", "ticket/x", "origin/main")
	before := count()
	f.paths()
	if n := count(); n != before {
		t.Fatalf("%d git processes after a branch, want 0", n-before)
	}

	f.initOutside(t, "two")
	before = count()
	if got := f.paths(); got != ",components/one,components/two" {
		t.Fatalf("paths = %q", got)
	}
	if n := count(); n == before {
		t.Fatal("the fake git recorded nothing, so the counts above prove nothing")
	}
}

func TestRepositoryListDropsASubmoduleThatDisappears(t *testing.T) {
	f := newOutsideSubmodules(t)
	f.initOutside(t, "one")
	f.initOutside(t, "two")
	if got := f.paths(); got != ",components/one,components/two" {
		t.Fatalf("paths = %q", got)
	}
	mustGit(t, f.base, "submodule", "deinit", "-f", "components/one")
	if got := f.paths(); got != ",components/two" {
		t.Fatalf("paths = %q", got)
	}
	f.initOutside(t, "one")
	if got := f.paths(); got != ",components/one,components/two" {
		t.Fatalf("paths = %q", got)
	}
}

func TestRepositoryListKeepsTheLastGoodListAndWarns(t *testing.T) {
	f := newOutsideSubmodules(t)
	f.wt.list.now = func() time.Time { return f.now }
	f.initOutside(t, "one")
	good := f.paths()

	// A gitlink without a .gitmodules entry makes git submodule status fail.
	gitmodules := filepath.Join(f.base, ".gitmodules")
	content, err := os.ReadFile(gitmodules)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.base, "config", "--file", ".gitmodules", "--remove-section", "submodule.one")
	for range 3 {
		if got := f.paths(); got != good {
			t.Fatalf("paths = %q, want the last good %q", got, good)
		}
	}
	warnings := func() int { return strings.Count(f.logs.String(), "could not read the repository list") }
	if n := warnings(); n != 1 {
		t.Fatalf("warnings = %d, want 1: %s", n, f.logs)
	}
	f.now = f.now.Add(OriginFailureBackoffInitial)
	f.paths()
	if n := warnings(); n != 1 {
		t.Fatalf("warnings after a retry = %d, want 1", n)
	}
	f.now = f.now.Add(OriginWarnInterval)
	f.paths()
	if n := warnings(); n != 2 {
		t.Fatalf("warnings after the interval = %d, want 2", n)
	}

	if err := os.WriteFile(gitmodules, content, 0o644); err != nil {
		t.Fatal(err)
	}
	f.initOutside(t, "two")
	if got := f.paths(); got != ",components/one,components/two" {
		t.Fatalf("paths after the repair = %q", got)
	}
}

// Noticing a new submodule must not accept a remote that was rewritten in a known one.
func TestRepositoryListKeepsTheRecordedOrigin(t *testing.T) {
	f := newOutsideSubmodules(t)
	sub := f.initOutside(t, "one")
	origin := f.wt.Repositories()[1].OriginURL
	mustGit(t, sub, "remote", "set-url", "origin", filepath.Join(f.tmp, "elsewhere"))
	f.initOutside(t, "two")
	repos := f.wt.Repositories()
	if len(repos) != 3 || repos[1].OriginURL != origin {
		t.Fatalf("repositories = %+v, want origin %s kept", repos, origin)
	}
	if failures := f.sync.FetchAll(); failures != 1 {
		t.Fatalf("FetchAll failures = %d, want 1 for the rewritten remote", failures)
	}
}

// A list read while a clone is still running is completed once the clone is.
func TestRepositoryListRereadsAnIncompleteCheckout(t *testing.T) {
	f := newOutsideSubmodules(t)
	sub := f.initOutside(t, "one")
	mustGit(t, filepath.Join(f.tmp, "seed-one"), "push", "origin", "main:trunk")
	mustGit(t, sub, "fetch", "origin")
	mustGit(t, sub, "remote", "set-head", "origin", "--delete")
	if got := f.wt.Repositories()[1].DefaultBranch; got != "main" {
		t.Fatalf("default branch = %q", got)
	}
	mustGit(t, sub, "remote", "set-head", "origin", "trunk")
	if got := f.wt.Repositories()[1].DefaultBranch; got != "trunk" {
		t.Fatalf("default branch = %q, want trunk", got)
	}
}
