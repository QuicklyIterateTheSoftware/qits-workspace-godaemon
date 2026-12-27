package workspacemode

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func initBareRepoWithCommit(t *testing.T, barePath string) string {
	t.Helper()
	if err := os.MkdirAll(barePath, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, barePath, "init", "--quiet", "--bare", "-b", "main")
	seed := t.TempDir()
	runTestGit(t, seed, "clone", "--quiet", barePath, filepath.Join(seed, "w"))
	w := filepath.Join(seed, "w")
	runTestGit(t, w, "checkout", "--quiet", "-b", "main")
	writeTestFile(t, filepath.Join(w, "README.md"), "hello\n")
	runTestGit(t, w, "add", "README.md")
	runTestGit(t, w, "commit", "--quiet", "-m", "initial")
	runTestGit(t, w, "push", "--quiet", "origin", "main")
	return strings.TrimSpace(runTestGit(t, w, "rev-parse", "HEAD"))
}

func TestProvisionerLocalBareRepoAndExistingCheckout(t *testing.T) {
	tmp := t.TempDir()
	gitBase := filepath.Join(tmp, "git")
	bare := filepath.Join(gitBase, "proj-1", "repo-a")
	wantHead := initBareRepoWithCommit(t, bare)

	target := filepath.Join(tmp, "base")
	env := ProvisionEnv{
		WorkspaceID: "ws-1",
		RepoID:      "r-1",
		ProjectID:   "proj-1",
		RepoName:    "repo-a",
		GitBaseURL:  "file://" + gitBase,
	}

	var events []Message
	ok := ProvisionDir(target, env, func(m Message) { events = append(events, m) })
	if !ok {
		t.Fatalf("ProvisionDir failed; events=%#v", events)
	}
	if len(events) == 0 {
		t.Fatal("expected emitted events")
	}
	last, isProv := events[len(events)-1].(Provisioned)
	if !isProv || V(last.Head) != wantHead {
		t.Fatalf("last event = %#v, want Provisioned head=%q", events[len(events)-1], wantHead)
	}

	// Re-run against existing checkout skips re-clone and re-emits Provisioned.
	events = nil
	if !ProvisionDir(target, env, func(m Message) { events = append(events, m) }) {
		t.Fatalf("second ProvisionDir failed; events=%#v", events)
	}
	if _, ok := events[len(events)-1].(Provisioned); !ok {
		t.Fatalf("expected Provisioned on existing checkout, got %#v", events[len(events)-1])
	}

	// Unusable checkout (.git exists, no HEAD commit) emits ProvisionFailed with prefix.
	broken := filepath.Join(tmp, "broken")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, broken, "init", "--quiet")
	events = nil
	if ProvisionDir(broken, env, func(m Message) { events = append(events, m) }) {
		t.Fatal("expected broken checkout to fail provisioning")
	}
	pf, ok := events[len(events)-1].(ProvisionFailed)
	if !ok || !strings.HasPrefix(V(pf.Message), UnusableCheckoutPrefix) {
		t.Fatalf("expected unusable checkout ProvisionFailed, got %#v", events[len(events)-1])
	}

	// Missing GitBaseURL fails loudly.
	events = nil
	noBase := env
	noBase.GitBaseURL = ""
	if ProvisionDir(filepath.Join(tmp, "nobase"), noBase, func(m Message) { events = append(events, m) }) {
		t.Fatal("expected missing git base URL to fail")
	}
	if _, ok := events[len(events)-1].(ProvisionFailed); !ok {
		t.Fatalf("expected ProvisionFailed, got %#v", events[len(events)-1])
	}
}

func TestProvisionerHelpers(t *testing.T) {
	envScoped := ProvisionEnv{RepoID: "id1", ProjectID: "p1", RepoName: "repo"}
	if !NameAddressed(envScoped) {
		t.Error("expected NameAddressed true")
	}
	if got := RootURL("http://h/git", envScoped); got != "http://h/git/p1/repo" {
		t.Errorf("RootURL = %q", got)
	}
	if got := SiblingURL("http://h/git", envScoped, "https://github.com/org/lib.git"); got != "http://h/git/p1/lib" {
		t.Errorf("SiblingURL = %q", got)
	}

	envLegacy := ProvisionEnv{RepoID: "id1"}
	if NameAddressed(envLegacy) {
		t.Error("expected NameAddressed false")
	}
	if got := RootURL("http://h/git", envLegacy); got != "http://h/git/id1" {
		t.Errorf("legacy RootURL = %q", got)
	}

	resolved, ok := ResolveSubmoduleURL("../sibling.git", "http://h/git/p1/root")
	if !ok || resolved != "http://h/git/p1/sibling.git" {
		t.Errorf("ResolveSubmoduleURL = (%q, %v)", resolved, ok)
	}
	if _, ok := ResolveSubmoduleURL("../../../../escape", "http://h/git/p1/root"); ok {
		t.Error("expected escape relative URL to fail")
	}
	if got := Basename("git@host:org/foo.git/"); got != "foo" {
		t.Errorf("Basename = %q, want foo", got)
	}
	subs := ParseSubmodules("submodule.a.path components/a\nsubmodule.b.path libs/b\n")
	wantSubs := []Submodule{{Name: "a", Path: "components/a"}, {Name: "b", Path: "libs/b"}}
	if !reflect.DeepEqual(subs, wantSubs) {
		t.Errorf("ParseSubmodules = %+v, want %+v", subs, wantSubs)
	}
}

// A clone that breaks off once must not leave the checkout without a submodule: one that follows
// the releases does not move while a submodule is not whole (the first move of a desk, qits-4851).
func TestASubmoduleThatBreaksOffIsTriedAgain(t *testing.T) {
	pauses := submoduleRetryPauses
	submoduleRetryPauses = []time.Duration{0, 0}
	t.Cleanup(func() { submoduleRetryPauses = pauses })
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")

	tmp := t.TempDir()
	base := filepath.Join(tmp, "git")
	root, sub := filepath.Join(base, "proj-1", "repo-a"), filepath.Join(base, "proj-1", "sub")
	initBareRepoWithCommit(t, root)
	initBareRepoWithCommit(t, sub)
	w := filepath.Join(tmp, "w")
	runTestGit(t, tmp, "clone", "--quiet", root, w)
	runTestGit(t, w, "submodule", "--quiet", "add", "../sub", "parts/sub")
	// As the wrapper has it: git merges into a submodule that is there, and does not check it out.
	runTestGit(t, w, "config", "--file", ".gitmodules", "submodule.parts/sub.update", "merge")
	runTestGit(t, w, "add", ".gitmodules")
	runTestGit(t, w, "commit", "--quiet", "-m", "a part")
	runTestGit(t, w, "push", "--quiet", "origin", "main")
	// The submodule is ahead of the commit the wrapper names, as after any release.
	pinned := strings.TrimSpace(runTestGit(t, filepath.Join(w, "parts", "sub"), "rev-parse", "HEAD"))
	ahead := filepath.Join(tmp, "ahead")
	runTestGit(t, tmp, "clone", "--quiet", sub, ahead)
	writeTestFile(t, filepath.Join(ahead, "README.md"), "later\n")
	runTestGit(t, ahead, "commit", "--quiet", "-am", "later")
	runTestGit(t, ahead, "push", "--quiet", "origin", "main")

	env := ProvisionEnv{WorkspaceID: "ws-1", ProjectID: "proj-1", RepoName: "repo-a", GitBaseURL: "file://" + base}
	away := sub + "-away"
	target := filepath.Join(tmp, "base")
	file := filepath.Join(target, "parts", "sub", "README.md")
	provision := func(back bool) (logs []string) {
		ProvisionDir(target, env, func(m Message) {
			if l, ok := m.(DaemonLog); ok {
				logs = append(logs, V(l.Level)+" "+V(l.Message))
				if back && strings.Contains(V(l.Message), "trying again") {
					_ = os.Rename(away, sub)
				}
			}
		})
		return logs
	}

	// Gone for good: tried again, then skipped with git's own word.
	if err := os.Rename(sub, away); err != nil {
		t.Fatal(err)
	}
	logs := strings.Join(provision(false), "\n")
	if strings.Count(logs, "trying again: ") != 2 || strings.Count(logs, "WARN skipping submodule") != 1 || strings.Contains(logs, "said nothing") {
		t.Fatalf("logs:\n%s", logs)
	}
	// Gone once: whole in the end, and nothing is skipped.
	logs = strings.Join(provision(true), "\n")
	if _, err := os.Stat(file); err != nil || strings.Contains(logs, "WARN") {
		t.Fatalf("%v, logs:\n%s", err, logs)
	}
	// Fetched but never checked out: the next start checks the named commit out, also when the broken
	// checkout left files of it. HEAD is where the clone put it, at the later commit.
	part := filepath.Join(target, "parts", "sub")
	gitDir := filepath.Join(target, ".git", "modules", "parts/sub")
	for _, c := range []struct {
		head  string
		clear bool
	}{{pinned, true}, {"origin/main", true}, {"origin/main", false}} {
		runTestGit(t, part, "checkout", "--quiet", "-B", "main", c.head)
		if err := os.Remove(filepath.Join(gitDir, "index")); err != nil {
			t.Fatal(err)
		}
		reflog, err := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		first, _, _ := strings.Cut(string(reflog), "\n")
		if !strings.Contains(first, "\tclone: from ") {
			t.Fatalf("git clone wrote %q", first)
		}
		writeTestFile(t, filepath.Join(gitDir, "logs", "HEAD"), first+"\n")
		writeTestFile(t, file, "hello\n")
		if c.clear {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}
		provision(false)
		got, _ := os.ReadFile(file)
		at := strings.TrimSpace(runTestGit(t, part, "rev-parse", "HEAD"))
		if status := runTestGit(t, part, "status", "--porcelain"); string(got) != "hello\n" || at != pinned || strings.TrimSpace(status) != "" {
			t.Fatalf("%+v: %q at %s, want %s, status %q", c, got, at, pinned, status)
		}
	}
	// Somebody's change is not a broken clone: it stays.
	if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	provision(false)
	if got, _ := os.ReadFile(file); string(got) != "mine" {
		t.Fatalf("a change was overwritten with %q", got)
	}
}
