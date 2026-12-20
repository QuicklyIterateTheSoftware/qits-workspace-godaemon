package workspacemode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out := GitRun(dir, map[string]string{
		"GIT_AUTHOR_NAME":     "test",
		"GIT_AUTHOR_EMAIL":    "test@example.com",
		"GIT_COMMITTER_NAME":  "test",
		"GIT_COMMITTER_EMAIL": "test@example.com",
	}, 15*time.Second, args...)
	if !out.OK() {
		t.Fatalf("git %v in %s failed (exit %d): %s", args, dir, out.Exit, out.Message())
	}
	return out.Line()
}

func TestOriginSyncFetchAutoPushAndNoForcePush(t *testing.T) {
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	seed := filepath.Join(tmp, "seed")
	base := filepath.Join(tmp, "base")
	agentsRoot := filepath.Join(tmp, "agents")

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "add", "README.md")
	mustGit(t, seed, "commit", "-m", "initial")
	mustGit(t, seed, "push", "origin", "main")

	mustGit(t, tmp, "clone", origin, base)
	// Point origin/HEAD -> main.
	mustGit(t, base, "remote", "set-head", "origin", "main")

	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/t-1")
	if err != nil {
		t.Fatalf("ensure worktree: %v", err)
	}

	// Commit on seed main + tag to verify FetchAll moves origin/main + refs/origin-tags/*
	// without touching base's working tree.
	baseHeadBefore := mustGit(t, base, "rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(seed, "remote.txt"), []byte("r\n"), 0o644)
	mustGit(t, seed, "add", "remote.txt")
	mustGit(t, seed, "commit", "-m", "remote commit")
	mustGit(t, seed, "tag", "v1.0.0")
	mustGit(t, seed, "push", "origin", "main", "v1.0.0")

	var emitted []AgentBranchPushed
	syncer := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(agentID string) (map[string]string, bool) {
			if agentID == "agent-1" {
				return map[string]string{AgentCredentialEnv: "tok-agent-1"}, true
			}
			return nil, false
		},
		Emit: func(m Message) {
			if p, ok := m.(AgentBranchPushed); ok {
				emitted = append(emitted, p)
			}
		},
		AutoPush:       true,
		MaxAttempts:    2,
		BackoffInitial: 5 * time.Millisecond,
		BackoffMax:     20 * time.Millisecond,
	})

	if failures := syncer.FetchAll(); failures != 0 {
		t.Fatalf("expected 0 fetch failures, got %d", failures)
	}
	if got := mustGit(t, base, "rev-parse", "HEAD"); got != baseHeadBefore {
		t.Fatalf("FetchAll must not move base working tree HEAD: before=%s after=%s", baseHeadBefore, got)
	}
	if !HasRef(base, "refs/origin-tags/v1.0.0") {
		t.Fatal("expected refs/origin-tags/v1.0.0 after FetchAll")
	}

	// Agent makes a commit and PushCycle auto-pushes it and emits AgentBranchPushed.
	_ = os.WriteFile(filepath.Join(agentDir, "work.txt"), []byte("work\n"), 0o644)
	mustGit(t, agentDir, "add", "work.txt")
	mustGit(t, agentDir, "commit", "-m", "agent work")
	agentHead := mustGit(t, agentDir, "rev-parse", "HEAD")

	pushed := syncer.PushCycle()
	if len(pushed) != 1 || len(emitted) != 1 {
		t.Fatalf("expected 1 pushed branch, got %+v (emitted=%+v)", pushed, emitted)
	}
	if V(pushed[0].AgentID) != "agent-1" || V(pushed[0].Branch) != "ticket/t-1" || V(pushed[0].SHA) != agentHead {
		t.Fatalf("unexpected AgentBranchPushed: %+v", pushed[0])
	}
	if remoteHead := mustGit(t, origin, "rev-parse", "refs/heads/ticket/t-1"); remoteHead != agentHead {
		t.Fatalf("expected origin branch at %s, got %s", agentHead, remoteHead)
	}

	// Diverge origin and local branch (amend local commit) -> must NOT force-push!
	_ = os.WriteFile(filepath.Join(agentDir, "work.txt"), []byte("rewritten\n"), 0o644)
	mustGit(t, agentDir, "add", "work.txt")
	mustGit(t, agentDir, "commit", "--amend", "-m", "rewritten work")

	pushed2 := syncer.PushCycle()
	if len(pushed2) != 0 {
		t.Fatalf("expected diverged branch NOT to be force-pushed, got %+v", pushed2)
	}
	if remoteHead := mustGit(t, origin, "rev-parse", "refs/heads/ticket/t-1"); remoteHead != agentHead {
		t.Fatalf("origin branch must remain %s (never force-pushed), got %s", agentHead, remoteHead)
	}

	// RedactURLUserInfo sanity check.
	if got := RedactURLUserInfo("fatal: https://agent:secret@host/repo.git"); strings.Contains(got, "secret") {
		t.Fatalf("expected secret redacted, got %s", got)
	}
}
