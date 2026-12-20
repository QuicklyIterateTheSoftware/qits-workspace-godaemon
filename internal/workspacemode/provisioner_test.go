package workspacemode

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
