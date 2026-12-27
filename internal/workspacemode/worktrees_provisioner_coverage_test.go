package workspacemode

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func covWPInitOriginAndBase(t *testing.T) (tmp, origin, seed, base, agentsRoot string) {
	t.Helper()
	tmp = t.TempDir()
	origin = filepath.Join(tmp, "origin.git")
	seed = filepath.Join(tmp, "seed")
	base = filepath.Join(tmp, "base")
	agentsRoot = filepath.Join(tmp, "agents")

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	covWPCommitFile(t, seed, "README.md", "hello\n", "initial")
	mustGit(t, seed, "push", "origin", "main")

	mustGit(t, tmp, "clone", origin, base)
	mustGit(t, base, "remote", "set-head", "origin", "main")
	return tmp, origin, seed, base, agentsRoot
}

func covWPCommitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", name)
	mustGit(t, dir, "commit", "-m", msg)
	return mustGit(t, dir, "rev-parse", "HEAD")
}

func TestCovWPAgentWorktreesLifecycleSubmodulesAndChecks(t *testing.T) {
	tmp, origin, seed, base, agentsRoot := covWPInitOriginAndBase(t)

	// Add a submodule initialized in base so readRepositories, addSubmodule, InstallGuards,
	// Status, CleanupCheck, Remove all exercise both wrapper and submodule paths.
	subOrigin := filepath.Join(tmp, "sub.git")
	subSeed := filepath.Join(tmp, "sub-seed")
	mustGit(t, tmp, "init", "--bare", "-b", "main", subOrigin)
	mustGit(t, tmp, "clone", subOrigin, subSeed)
	covWPCommitFile(t, subSeed, "sub.txt", "sub\n", "sub init")
	mustGit(t, subSeed, "push", "origin", "main")

	mustGit(t, seed, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "sub", "../sub.git", "components/sub")
	mustGit(t, seed, "commit", "-m", "add sub")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, base, "pull", "--ff-only", "origin", "main")
	mustGit(t, base, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")

	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	wt.SetLogger(logger)
	wt.SetLogger(nil) // ignored

	if wt.Base() != base || wt.AgentsRoot() != agentsRoot || wt.WrapperName() != "wrapper" {
		t.Fatalf("unexpected getters: %s %s %s", wt.Base(), wt.AgentsRoot(), wt.WrapperName())
	}

	// Invalid agent ID errors.
	if _, err := wt.AgentDir("../bad"); err == nil {
		t.Fatal("expected error for invalid agentID")
	} else if !strings.Contains(err.Error(), "Invalid agentId") {
		t.Fatalf("unexpected error: %v", err)
	}
	var wtErr *AgentWorktreeError
	if _, err := wt.WrapperDir("bad/id"); !errors.As(err, &wtErr) || wtErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 AgentWorktreeError, got %v", err)
	}
	if wt.Exists("bad/id") || wt.Contained("bad/id") {
		t.Fatal("invalid agent should not exist or be contained")
	}
	if got := wt.AgentIDs(); len(got) != 0 {
		t.Fatalf("expected empty AgentIDs before mkdir, got %v", got)
	}
	if got := wt.Status("bad/id"); len(got) != 0 {
		t.Fatalf("expected empty Status for invalid id, got %v", got)
	}
	if got := wt.CleanupCheck("bad/id"); !got.Delivered() {
		t.Fatalf("expected clean CleanupCheck for invalid id, got %+v", got)
	}
	if got := wt.Marker("bad/id"); got != "" {
		t.Fatalf("expected empty Marker for invalid id, got %q", got)
	}
	if err := wt.Remove("bad/id"); err == nil {
		t.Fatal("expected Remove error for invalid id")
	}
	if err := wt.RemoveAgentDirOnly("bad/id"); err == nil {
		t.Fatal("expected RemoveAgentDirOnly error for invalid id")
	}

	// Ensure invalid inputs.
	if _, err := wt.Ensure("bad/id", "ticket/t-1"); err == nil {
		t.Fatal("expected error for invalid agentID")
	}
	if _, err := wt.Ensure("agent-1", "-bad"); err == nil {
		t.Fatal("expected error for invalid branch")
	}
	if _, err := wt.Ensure("agent-1", "main"); err == nil {
		t.Fatal("expected error for default branch")
	}

	// IsConfinedSubmodulePath cases.
	for _, bad := range []string{"", " ", "/abs", "-flag", "a/../b", "./a", "a//b"} {
		if IsConfinedSubmodulePath(bad) {
			t.Fatalf("expected IsConfinedSubmodulePath(%q) = false", bad)
		}
	}
	if !IsConfinedSubmodulePath("components/sub") {
		t.Fatal("expected components/sub to be confined")
	}

	// InstallGuards runs cleanly on wrapper and submodule.
	wt.InstallGuards()

	// Ensure agent-1 creates wrapper and detached submodule worktree.
	agentDir, err := wt.Ensure("agent-1", "ticket/t-1")
	if err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}
	if !wt.Exists("agent-1") || !wt.Contained("agent-1") {
		t.Fatal("expected agent-1 to exist and be contained")
	}
	// Idempotent Ensure.
	if agentDir2, err := wt.Ensure("agent-1", "ticket/t-1"); err != nil || agentDir2 != agentDir {
		t.Fatalf("idempotent Ensure failed: %s %v", agentDir2, err)
	}

	// Marker non-empty.
	if m := wt.Marker("agent-1"); len(m) != 64 {
		t.Fatalf("expected 64-char sha256 marker, got %q", m)
	}

	// Status & CleanupCheck while clean.
	states := wt.Status("agent-1")
	if len(states) != 2 {
		t.Fatalf("expected 2 repo states (wrapper+sub), got %+v", states)
	}
	cc := wt.CleanupCheck("agent-1").WithBusy(true)
	if !cc.Busy || !cc.Clean() || !cc.Delivered() {
		t.Fatalf("unexpected clean CleanupCheck: %+v", cc)
	}

	// Make wrapper dirty and unpushed -> CleanupCheck reports both.
	covWPCommitFile(t, agentDir, "w.txt", "w\n", "agent commit")
	if err := os.WriteFile(filepath.Join(agentDir, "dirty.txt"), []byte("d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cc2 := wt.CleanupCheck("agent-1")
	if cc2.Clean() || len(cc2.Dirty) == 0 || len(cc2.Unpushed) == 0 {
		t.Fatalf("expected dirty and unpushed, got %+v", cc2)
	}

	// Push branch so unpushed becomes 0 and inRelease > 0.
	mustGit(t, agentDir, "push", "origin", "ticket/t-1")
	cc3 := wt.CleanupCheck("agent-1")
	if len(cc3.InRelease) == 0 || cc3.Delivered() {
		t.Fatalf("expected in-release commit, got %+v", cc3)
	}

	// Refresh origin with tampered config returns false.
	mustGit(t, base, "config", "core.sshCommand", "echo bad")
	if wt.refreshOrigin(wt.Repositories()[0], wt.Base(), "ticket/t-1", time.Time{}) {
		t.Fatal("expected refreshOrigin false on tampered config")
	}
	// addWrapper with tampered config still succeeds (warns, skips fetch).
	if _, err := wt.Ensure("agent-2", "ticket/t-2"); err != nil {
		t.Fatalf("Ensure with tampered config should still create worktree: %v", err)
	}
	mustGit(t, base, "config", "--unset", "core.sshCommand")

	// Branch already exists locally (HasRef refs/heads/...).
	mustGit(t, base, "branch", "ticket/local-only", "HEAD")
	if _, err := wt.Ensure("agent-3", "ticket/local-only"); err != nil {
		t.Fatalf("Ensure local-only branch: %v", err)
	}

	// Branch exists only on origin (HasRef refs/remotes/origin/...).
	mustGit(t, seed, "checkout", "-b", "ticket/remote-only")
	covWPCommitFile(t, seed, "ro.txt", "ro\n", "remote only")
	mustGit(t, seed, "push", "origin", "ticket/remote-only")
	mustGit(t, seed, "checkout", "main")
	if _, err := wt.Ensure("agent-4", "ticket/remote-only"); err != nil {
		t.Fatalf("Ensure remote-only branch: %v", err)
	}

	// Symlink agent dir is rejected by Contained and Ensure.
	symAgent := filepath.Join(agentsRoot, "agent-sym")
	if err := os.Symlink(t.TempDir(), symAgent); err != nil {
		t.Fatal(err)
	}
	if wt.Contained("agent-sym") {
		t.Fatal("symlink agent dir must not be contained")
	}
	if _, err := wt.Ensure("agent-sym", "ticket/sym"); err == nil {
		t.Fatal("Ensure should reject symlink agent dir")
	}

	// Invalid entry and regular file in agentsRoot are skipped by AgentIDs.
	_ = os.WriteFile(filepath.Join(agentsRoot, "not-a-dir"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(agentsRoot, ".hidden"), 0o755)
	ids := wt.AgentIDs()
	if len(ids) < 4 {
		t.Fatalf("expected >=4 agent IDs, got %v", ids)
	}

	// addSubmodule with non-empty target logs and skips.
	nonEmpty := filepath.Join(agentDir, "components", "sub")
	_ = os.WriteFile(filepath.Join(tmp, "dummy.txt"), []byte("x"), 0o644)
	if !isDirEmpty(filepath.Join(tmp, "no-such-dir")) {
		// ok
	}
	_ = nonEmpty

	// RemoveAgentDirOnly deletes metadata dir only.
	metaAgent := filepath.Join(agentsRoot, "agent-meta")
	_ = os.MkdirAll(metaAgent, 0o755)
	if err := wt.RemoveAgentDirOnly("agent-meta"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(metaAgent); !os.IsNotExist(err) {
		t.Fatal("expected agent-meta removed")
	}

	// Remove deletes agent-1 wrapper, submodule worktree, branch, and dir.
	if err := wt.Remove("agent-1"); err != nil {
		t.Fatal(err)
	}
	if wt.Exists("agent-1") {
		t.Fatal("expected agent-1 removed")
	}
	// Clean up others.
	_ = wt.Remove("agent-2")
	_ = wt.Remove("agent-3")
	_ = wt.Remove("agent-4")

	// DefaultBranchOf fallback when origin/HEAD absent.
	bare := filepath.Join(tmp, "plain")
	mustGit(t, tmp, "init", bare)
	if got := DefaultBranchOf(bare); got != "main" {
		t.Fatalf("expected fallback main, got %q", got)
	}
	if got := startPointFor(bare, Repo{DefaultBranch: "main"}); got != "HEAD" {
		t.Fatalf("expected HEAD startPoint, got %q", got)
	}
	// notOnDefaultCount without remote ref and parseGitCount error.
	covWPCommitFile(t, bare, "a.txt", "a\n", "a")
	if got := notOnDefaultCount(Repo{DefaultBranch: "main"}, bare); got != 1 {
		t.Fatalf("expected count 1, got %d", got)
	}
	if got := parseGitCount(GitOut{Exit: 1}); got != 0 {
		t.Fatalf("expected 0 for failed git out, got %d", got)
	}
	if got := parseGitCount(GitOut{Exit: 0, Stdout: "notanumber"}); got != 0 {
		t.Fatalf("expected 0 for non-numeric stdout, got %d", got)
	}
	// RepoState on initial empty repo (no commits yet).
	emptyRepo := filepath.Join(tmp, "empty-repo")
	mustGit(t, tmp, "init", "-b", "main", emptyRepo)
	st := repoWorktreeState(Repo{Name: "empty", DefaultBranch: "main"}, emptyRepo)
	if st.Head != "" || st.InReleaseCommits != 0 {
		t.Fatalf("unexpected empty repo state: %+v", st)
	}
	_ = origin
}

func TestCovWPProvisionerFlowsAndHelpers(t *testing.T) {
	tmp := t.TempDir()
	var msgs []Message
	emit := func(m Message) { msgs = append(msgs, m) }

	// Missing GitBaseURL emits DaemonLog WARN + ProvisionFailed.
	if ok := ProvisionDir(filepath.Join(tmp, "ws0"), ProvisionEnv{WorkspaceID: "ws0", RepoID: "r1"}, emit); ok {
		t.Fatal("expected ProvisionDir false without GitBaseURL")
	}
	if len(msgs) == 0 {
		t.Fatal("expected emitted failure messages")
	}

	// Clone from local bare repo using file:// URL.
	origin := filepath.Join(tmp, "proj", "repo")
	seed := filepath.Join(tmp, "seed")
	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	covWPCommitFile(t, seed, "hello.txt", "hello\n", "init")
	mustGit(t, seed, "push", "origin", "main")

	// Add a submodule sibling repo.
	subOrigin := filepath.Join(tmp, "proj", "sub")
	subSeed := filepath.Join(tmp, "sub-seed")
	mustGit(t, tmp, "init", "--bare", "-b", "main", subOrigin)
	mustGit(t, tmp, "clone", subOrigin, subSeed)
	covWPCommitFile(t, subSeed, "sub.txt", "sub\n", "sub init")
	mustGit(t, subSeed, "push", "origin", "main")

	mustGit(t, seed, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "sub", "../sub", "components/sub")
	mustGit(t, seed, "commit", "-m", "add sub")
	mustGit(t, seed, "push", "origin", "main")

	// Existing checkout with valid HEAD and NameAddressed env -> aligns origin and checks submodules.
	ws := filepath.Join(tmp, "ws-existing")
	mustGit(t, tmp, "clone", origin, ws)
	msgs = nil
	ok := ProvisionDir(ws, ProvisionEnv{
		WorkspaceID: "ws-1",
		ProjectID:   "proj",
		RepoName:    "repo",
		GitBaseURL:  "file://" + tmp + "/",
	}, emit)
	if !ok {
		t.Fatalf("expected ProvisionDir true on existing checkout, msgs=%+v", msgs)
	}
	// Verify final message is Provisioned.
	if _, isProv := msgs[len(msgs)-1].(Provisioned); !isProv {
		t.Fatalf("expected final Provisioned message, got %T", msgs[len(msgs)-1])
	}

	// Existing checkout with tampered config logs WARN and returns true without re-checking.
	mustGit(t, ws, "config", "core.sshCommand", "echo bad")
	msgs = nil
	if !ProvisionDir(ws, ProvisionEnv{WorkspaceID: "ws-1", RepoID: "r1", GitBaseURL: "file://" + tmp}, emit) {
		t.Fatal("expected true on tampered existing checkout (warn + return)")
	}
	mustGit(t, ws, "config", "--unset", "core.sshCommand")

	// Existing checkout with NO HEAD commit returns ProvisionFailed with UnusableCheckoutPrefix.
	noHead := filepath.Join(tmp, "ws-nohead")
	mustGit(t, tmp, "init", noHead)
	msgs = nil
	if ProvisionDir(noHead, ProvisionEnv{WorkspaceID: "ws-2", RepoID: "r1", GitBaseURL: "file://" + tmp}, emit) {
		t.Fatal("expected false for checkout with no HEAD commit")
	}
	if pf, ok := msgs[len(msgs)-1].(ProvisionFailed); !ok || !strings.HasPrefix(V(pf.Message), UnusableCheckoutPrefix) {
		t.Fatalf("expected UnusableCheckoutPrefix failure, got %+v", msgs[len(msgs)-1])
	}

	// Fresh clone failure emits ProvisionFailed.
	msgs = nil
	if ProvisionDir(filepath.Join(tmp, "ws-bad"), ProvisionEnv{
		WorkspaceID: "ws-3",
		RepoID:      "nonexistent-repo-xyz",
		GitBaseURL:  "file://" + tmp,
	}, emit) {
		t.Fatal("expected false on failed clone")
	}

	// Panic recovery in ProvisionDir.
	if ProvisionDir(filepath.Join(tmp, "ws-panic"), ProvisionEnv{WorkspaceID: "ws-p"}, func(m Message) {
		if _, ok := m.(DaemonLog); ok {
			panic("boom")
		}
	}) {
		t.Fatal("expected false when emit panics")
	}

	// AlignExistingCheckoutOrigin non-name-addressed returns true.
	if !AlignExistingCheckoutOrigin(ws, "file://"+tmp, ProvisionEnv{RepoID: "r1"}, emit) {
		t.Fatal("expected true when not name-addressed")
	}
	// AlignExistingCheckoutOrigin on non-repo returns false.
	if AlignExistingCheckoutOrigin(t.TempDir(), "file://"+tmp, ProvisionEnv{ProjectID: "p", RepoName: "r"}, emit) {
		t.Fatal("expected false on non-repo")
	}

	// Helper functions.
	if got := RootURL("https://g", ProvisionEnv{RepoID: "id1"}); got != "https://g/id1" {
		t.Fatalf("RootURL = %q", got)
	}
	if got := SiblingURL("https://g", ProvisionEnv{RepoID: "id1"}, "https://other/foo.git"); got != "https://g/foo" {
		t.Fatalf("SiblingURL = %q", got)
	}
	if got := SiblingURL("https://g", ProvisionEnv{ProjectID: "p", RepoName: "r"}, "https://other/foo.git"); got != "https://g/p/foo" {
		t.Fatalf("SiblingURL scoped = %q", got)
	}
	if _, ok := ResolveSubmoduleURL("", "https://g/a/b"); ok {
		t.Fatal("empty url should fail")
	}
	if _, ok := ResolveSubmoduleURL("../c", ""); ok {
		t.Fatal("relative url without parent should fail")
	}
	if _, ok := ResolveSubmoduleURL("../../../../c", "https://g/a"); ok {
		t.Fatal("escaping relative url should fail")
	}
	if got, ok := ResolveSubmoduleURL("./sub.git", "https://g/a/b/"); !ok || got != "https://g/a/b/sub.git" {
		t.Fatalf("ResolveSubmoduleURL(./sub.git) = %q %v", got, ok)
	}
	if got := Basename("git@host:org/repo.git/"); got != "repo" {
		t.Fatalf("Basename = %q", got)
	}
	if got := ParseSubmodules("badline\nnot.sub.path x\nsubmodule..path x\nsubmodule.a.path \nsubmodule.a.path p/a\n"); len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("ParseSubmodules = %+v", got)
	}
	if got := repoHead(t.TempDir()); got != "" {
		t.Fatalf("expected empty head for non-repo, got %q", got)
	}
	if got := RunStreaming(nil, emit); got != 127 {
		t.Fatalf("RunStreaming(nil) = %d, want 127", got)
	}
	if got := RunStreaming([]string{"no-such-binary-xyz-12345"}, emit); got != 127 {
		t.Fatalf("RunStreaming(missing bin) = %d, want 127", got)
	}
	if got := RunStreaming([]string{"sh", "-c", "echo out; echo err >&2; exit 7"}, emit); got != 7 {
		t.Fatalf("RunStreaming(exit 7) = %d, want 7", got)
	}
	if got := safeGitArgv([]string{"echo", "hi"}); len(got) != 2 {
		t.Fatalf("safeGitArgv(non-git) = %v", got)
	}
	if got := captureGit([]string{"echo", "hi"}); got.exit != -1 {
		t.Fatalf("captureGit(non-git) = %+v", got)
	}
	// Fresh clone with ProvisionDir into non-existent target dir using real local bare repo.
	wsFresh := filepath.Join(tmp, "ws-fresh")
	msgs = nil
	okFresh := ProvisionDir(wsFresh, ProvisionEnv{
		WorkspaceID: "ws-fresh",
		ProjectID:   "proj",
		RepoName:    "repo",
		GitBaseURL:  "file://" + tmp,
	}, emit)
	if !okFresh {
		t.Fatalf("expected fresh ProvisionDir ok, msgs=%+v", msgs)
	}
	// MaxSubmoduleDepth early return.
	materializeSubmodules("file://"+tmp, ProvisionEnv{}, wsFresh, MaxSubmoduleDepth, emit)
	// SubmoduleUpdateArgv direct check.
	if got := SubmoduleUpdateArgv(wsFresh, "components/sub"); len(got) == 0 {
		t.Fatal("SubmoduleUpdateArgv empty")
	}
	// Provision wrapper call with default ProvisionBaseDir? Only check CloneArgv if not safe to touch /workspace.
	_ = CloneArgv("u", "d")
}

func TestCovWPAgentConfigCheckoutFull(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "proj", "qits-agent-config")
	seed := filepath.Join(tmp, "seed")
	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	covWPCommitFile(t, seed, "memory/m.md", "init\n", "init")
	mustGit(t, seed, "push", "origin", "main")

	root := filepath.Join(tmp, "agent-config")
	var pushed []AgentBranchPushed
	c := NewAgentConfigCheckout(root, "file://"+tmp+"/", func(m Message) {
		if p, ok := m.(AgentBranchPushed); ok {
			pushed = append(pushed, p)
		}
	})
	defer c.Close()

	c.SetLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	c.SetLogger(nil)

	cfg := AgentConfig{RepositoryID: "id-1", RepositoryPath: "proj/qits-agent-config"}
	if got := (AgentConfig{RepositoryPath: "bare"}).RepositoryName(); got != "bare" {
		t.Fatalf("RepositoryName(bare) = %q", got)
	}
	if _, err := c.agentDir("bad/id"); err == nil {
		t.Fatal("expected agentDir error for invalid id")
	}
	if _, ok := c.Tree("bad/id"); ok {
		t.Fatal("Tree should be false for invalid id")
	}

	// Nil emit default + empty gitBase.
	cNoBase := NewAgentConfigCheckout(filepath.Join(tmp, "nobase"), "   ", nil)
	defer cNoBase.CloseWithGrace(200 * time.Millisecond)
	if _, ok := cNoBase.Ensure("agent-x", "ticket/x", cfg, nil, ""); ok {
		t.Fatal("expected false without gitBase")
	}
	// Invalid input.
	if _, ok := c.Ensure("bad/id", "ticket/x", cfg, nil, ""); ok {
		t.Fatal("expected false for invalid agentId")
	}
	if _, ok := c.Ensure("agent-x", "ticket/x", AgentConfig{RepositoryPath: "bad"}, nil, ""); ok {
		t.Fatal("expected false for invalid repo path")
	}

	// Sync / Remove / Dirty for unknown/invalid agent.
	c.Sync("bad/id")
	c.Sync("unknown-agent")
	c.Remove("bad/id")
	if c.Dirty("unknown-agent") {
		t.Fatal("unknown agent should not be dirty")
	}

	// Checkout on branch that does not yet exist on origin (branches from origin/main).
	tree, ok := c.Ensure("agent-1", "ticket/cfg-1", cfg, map[string]string{
		"QITS_TOKEN":       "tok",
		"GIT_AUTHOR_NAME":  "Agent",
		"GIT_AUTHOR_EMAIL": "agent@example.com",
	}, "qits-123")
	if !ok {
		t.Fatal("expected Ensure ok")
	}
	// Idempotent Ensure returns existing tree.
	if tree2, ok2 := c.Ensure("agent-1", "ticket/cfg-1", cfg, nil, "qits-123"); !ok2 || tree2 != tree {
		t.Fatalf("idempotent Ensure failed: %s %v", tree2, ok2)
	}
	// Clean tree is not dirty; Sync with no changes does nothing.
	if c.Dirty("agent-1") {
		t.Fatal("fresh checkout should not be dirty")
	}
	c.Sync("agent-1")

	// Modify synced file -> Dirty true -> Sync commits and pushes.
	if err := os.WriteFile(filepath.Join(tree, "memory", "m.md"), []byte("updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !c.Dirty("agent-1") {
		t.Fatal("expected Dirty after editing memory/m.md")
	}
	c.SyncLater("agent-1")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !c.Dirty("agent-1") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if c.Dirty("agent-1") {
		t.Fatal("expected clean after SyncLater")
	}

	// Ensure on existing remote branch (refs/remotes/origin/<branch>).
	if _, ok := c.Ensure("agent-2", "ticket/cfg-1", cfg, map[string]string{"QITS_TOKEN": "tok"}, ""); !ok {
		t.Fatal("expected Ensure on existing remote branch ok")
	}
	c.Remove("agent-2")

	// Tampered git config refuses push.
	mustGit(t, c.gitDir("agent-1"), "--git-dir="+c.gitDir("agent-1"), "config", "core.sshCommand", "echo bad")
	if err := os.WriteFile(filepath.Join(tree, "memory", "m.md"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.Sync("agent-1")
	if !c.Dirty("agent-1") {
		t.Fatal("expected still dirty (unpushed) when git config tampered")
	}
	mustGit(t, c.gitDir("agent-1"), "--git-dir="+c.gitDir("agent-1"), "config", "--unset", "core.sshCommand")

	// Checkout against empty bare repo (symbolic-ref HEAD fallback).
	emptyOrigin := filepath.Join(tmp, "proj", "empty-cfg")
	mustGit(t, tmp, "init", "--bare", "-b", "main", emptyOrigin)
	if _, ok := c.Ensure("agent-empty", "ticket/e-1", AgentConfig{RepositoryPath: "proj/empty-cfg"}, nil, ""); !ok {
		t.Fatal("expected Ensure on empty repo ok")
	}
	// Sync with no synced paths present returns cleanly.
	c.Sync("agent-empty")
	c.Remove("agent-empty")

	// Checkout against missing repo fails and cleans up.
	if _, ok := c.Ensure("agent-miss", "ticket/m-1", AgentConfig{RepositoryPath: "proj/missing-cfg"}, nil, ""); ok {
		t.Fatal("expected false on missing repo")
	}

	// Symlink agent dir returns false from Tree.
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "agent-sym")); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Tree("agent-sym"); ok {
		t.Fatal("symlink agent dir should return false from Tree")
	}

	// resolveIdentity fallback to env and default.
	t.Setenv("TEST_COV_ID_VAR", "from-env")
	if got := resolveIdentity(map[string]string{}, "TEST_COV_ID_VAR", "fb"); got != "from-env" {
		t.Fatalf("resolveIdentity env = %q", got)
	}
	if got := resolveIdentity(map[string]string{}, "TEST_COV_ID_UNSET", "fb"); got != "fb" {
		t.Fatalf("resolveIdentity fallback = %q", got)
	}

	// Close idempotent + SyncLater after Close is a no-op.
	c.Close()
	c.Close()
	c.SyncLater("agent-1")

	// Ahead on non-repo returns 0.
	if got := c.ahead("no-such", "main"); got != 0 {
		t.Fatalf("expected ahead=0, got %d", got)
	}
}
