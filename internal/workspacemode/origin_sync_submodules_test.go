package workspacemode

import (
	"os"
	"path/filepath"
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
