package workspacemode

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func covOSInitOriginAndBase(t *testing.T) (tmp, origin, seed, base, agentsRoot string) {
	t.Helper()
	tmp = t.TempDir()
	origin = filepath.Join(tmp, "origin.git")
	seed = filepath.Join(tmp, "seed")
	base = filepath.Join(tmp, "base")
	agentsRoot = filepath.Join(tmp, "agents")

	mustGit(t, tmp, "init", "--bare", "-b", "main", origin)
	mustGit(t, tmp, "clone", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, "add", "README.md")
	mustGit(t, seed, "commit", "-m", "initial")
	mustGit(t, seed, "push", "origin", "main")

	mustGit(t, tmp, "clone", origin, base)
	mustGit(t, base, "remote", "set-head", "origin", "main")
	return tmp, origin, seed, base, agentsRoot
}

func covOSCommitFile(t *testing.T, dir, name, content, msg string) string {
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

func covOSFakeGitDir(t *testing.T, script string) string {
	t.Helper()
	bin := t.TempDir()
	p := filepath.Join(bin, "git")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestCovOSPushOutcomeAndHelpers(t *testing.T) {
	cases := []struct {
		o    PushOutcome
		want string
	}{
		{PushOutcomePushed, "PUSHED"},
		{PushOutcomeDiverged, "DIVERGED"},
		{PushOutcomeFailed, "FAILED"},
		{PushOutcomeRetryLater, "RETRY_LATER"},
		{PushOutcome(99), "UNKNOWN"},
	}
	for _, tc := range cases {
		if got := tc.o.String(); got != tc.want {
			t.Fatalf("PushOutcome(%d).String() = %q, want %q", tc.o, got, tc.want)
		}
	}

	if got := acceptedOrigins("https://host/a/b.git"); len(got) != 2 || got[1] != "https://host/a/b" {
		t.Fatalf("acceptedOrigins(.git) = %v", got)
	}
	if got := acceptedOrigins("https://host/a/b"); len(got) != 1 || got[0] != "https://host/a/b" {
		t.Fatalf("acceptedOrigins(no .git) = %v", got)
	}
	if got := acceptedOrigins(".git"); len(got) != 1 {
		t.Fatalf("acceptedOrigins('.git') = %v", got)
	}

	if got := classifyPushRejection("error: [rejected] main -> main (fetch first)"); got != rejectionNonFastForward {
		t.Fatalf("expected non-fast-forward, got %v", got)
	}
	if got := classifyPushRejection("non-fast-forward update"); got != rejectionNonFastForward {
		t.Fatalf("expected non-fast-forward, got %v", got)
	}
	for _, msg := range []string{
		"cannot lock ref",
		"failed to lock",
		"unable to create lock",
		"index.lock exists",
		"could not read from remote",
		"remote hung up unexpectedly",
		"connection reset",
		"operation timed out",
	} {
		if got := classifyPushRejection(msg); got != rejectionTransient {
			t.Fatalf("classifyPushRejection(%q) = %v, want transient", msg, got)
		}
	}
	if got := classifyPushRejection("repository not found"); got != rejectionFatal {
		t.Fatalf("expected fatal, got %v", got)
	}

	if got := failureBackoff(1); got != OriginFailureBackoffInitial {
		t.Fatalf("failureBackoff(1) = %v", got)
	}
	if got := failureBackoff(2); got != 2*OriginFailureBackoffInitial {
		t.Fatalf("failureBackoff(2) = %v", got)
	}
	if got := failureBackoff(100); got != OriginFailureBackoffMax {
		t.Fatalf("failureBackoff(100) = %v, want max %v", got, OriginFailureBackoffMax)
	}

	if got := ListWorktrees(t.TempDir()); got != nil {
		t.Fatalf("ListWorktrees(non-repo) = %v, want nil", got)
	}
	if _, ok := realGitDir(t.TempDir()); ok {
		t.Fatal("realGitDir(non-repo) should be false")
	}
}

func TestCovOSOriginSyncDefaultsLoopsAndWarnings(t *testing.T) {
	_, _, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")

	nowTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Exercise default field initialization in NewOriginSync.
	defSync := NewOriginSync(OriginSyncConfig{Worktrees: wt})
	if len(defSync.getStandingAgents()) != 0 {
		t.Fatal("expected empty standing agent")
	}
	defSync.SetStandingAgents(func() []string { return []string{"stand-1"} })
	if !slices.Equal(defSync.getStandingAgents(), []string{"stand-1"}) {
		t.Fatal("expected standing agent stand-1")
	}
	defSync.emit(Ack{})
	if _, ok := defSync.agentEnvironment("x"); ok {
		t.Fatal("expected default agentEnvironment to return false")
	}
	defSync.Nudge() // autoPush=false is a no-op
	defSync.Start()
	defSync.RequestFetch()
	defSync.Close()
	// After Close, RequestFetch/Nudge/guarded are no-ops.
	defSync.RequestFetch()
	defSync.Nudge()
	defSync.guarded("after-close", func() { panic("must not run") })

	// Warning dedupe / fingerprint change / interval / clear.
	s := NewOriginSync(OriginSyncConfig{
		Worktrees:      wt,
		AutoPush:       true,
		FetchInterval:  15 * time.Millisecond,
		PushPoll:       15 * time.Millisecond,
		Coalesce:       10 * time.Millisecond,
		MaxAttempts:    1,
		BackoffInitial: 0,
		BackoffMax:     0,
		Now:            func() time.Time { return nowTime },
		Logger:         logger,
	})
	s.warnDue("subj", "fp1")
	s.warnDue("subj", "fp1")
	if got := s.WarningCount("subj"); got != 1 {
		t.Fatalf("expected count 1, got %d", got)
	}
	s.warnDue("subj", "fp2")
	if got := s.WarningCount("subj"); got != 2 {
		t.Fatalf("expected count 2, got %d", got)
	}
	nowTime = nowTime.Add(OriginWarnInterval + time.Second)
	s.warnDue("subj", "fp2")
	if got := s.WarningCount("subj"); got != 3 {
		t.Fatalf("expected count 3, got %d", got)
	}
	s.cleared("subj")
	if got := s.WarningCount("subj"); got != 0 {
		t.Fatalf("expected count 0 after clear, got %d", got)
	}

	// Panic recovery in guarded.
	s.guarded("panic-test", func() { panic("boom") })
	if s.WarningCount("cycle:panic-test") != 1 {
		t.Fatal("expected guarded panic warning")
	}

	// Start loops with fetch + push tickers and wake channels.
	s.Start()
	s.RequestFetch()
	s.RequestFetch() // coalesced
	s.Nudge()
	s.Nudge() // coalesced
	time.Sleep(45 * time.Millisecond)
	s.Close()
	s.Close() // idempotent

	// Stop during coalesce wait.
	s2 := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AutoPush:  true,
		Coalesce:  5 * time.Second,
		Logger:    logger,
	})
	s2.Start()
	s2.Nudge()
	time.Sleep(15 * time.Millisecond)
	s2.Close()
}

func TestCovOSFetchAllTamperedFailureAndStandingFF(t *testing.T) {
	_, origin, seed, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")

	// Tampered config blocks fetch.
	mustGit(t, base, "config", "core.sshCommand", "echo bad")
	s := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AutoPush:  true,
		Logger:    slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	if failures := s.FetchAll(); failures != 1 {
		t.Fatalf("expected 1 failure for tampered config, got %d", failures)
	}
	if s.WarningCount("fetch:the wrapper") != 1 {
		t.Fatal("expected tamper warning")
	}
	mustGit(t, base, "config", "--unset", "core.sshCommand")

	// Standing agent fast-forwards clean default branch.
	s.SetStandingAgents(func() []string { return []string{"stand-1"} })
	newHead := covOSCommitFile(t, seed, "ff.txt", "ff\n", "ff commit")
	mustGit(t, seed, "push", "origin", "main")
	if failures := s.FetchAll(); failures != 0 {
		t.Fatalf("expected 0 failures, got %d", failures)
	}
	if got := mustGit(t, base, "rev-parse", "HEAD"); got != newHead {
		t.Fatalf("expected base HEAD fast-forwarded to %s, got %s", newHead, got)
	}

	// Dirty default branch is NOT fast-forwarded (returns early cleanly).
	newHead2 := covOSCommitFile(t, seed, "ff2.txt", "ff2\n", "ff2 commit")
	mustGit(t, seed, "push", "origin", "main")
	if err := os.WriteFile(filepath.Join(base, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if failures := s.FetchAll(); failures != 0 {
		t.Fatalf("expected 0 failures on dirty base, got %d", failures)
	}
	if got := mustGit(t, base, "rev-parse", "HEAD"); got == newHead2 {
		t.Fatal("dirty base should not have been fast-forwarded")
	}
	mustGit(t, base, "checkout", "--", "README.md")

	// Diverged local commit on default branch hits ff-only debug branch.
	covOSCommitFile(t, base, "local.txt", "local\n", "local diverge")
	s.fastForwardIfCleanDefaultBranch(repoTarget(wt, wt.Repositories()[0]))

	// Detached HEAD skips fast-forward.
	mustGit(t, base, "checkout", "--detach", "HEAD")
	s.fastForwardIfCleanDefaultBranch(repoTarget(wt, wt.Repositories()[0]))

	// Unreachable origin causes fetch failure (and redaction).
	mustGit(t, base, "remote", "set-url", "origin", origin+"-missing")
	wt.Refresh()
	if failures := s.FetchAll(); failures != 1 {
		t.Fatalf("expected 1 fetch failure, got %d", failures)
	}
	if s.WarningCount("fetch-failed:the wrapper") != 1 {
		t.Fatal("expected fetch-failed warning")
	}
	// When closed, fetch failure does not emit new warning.
	s.closed.Store(true)
	s.cleared("fetch-failed:the wrapper")
	if failures := s.FetchAll(); failures != 1 {
		t.Fatalf("expected 1 fetch failure when closed, got %d", failures)
	}
	if s.WarningCount("fetch-failed:the wrapper") != 0 {
		t.Fatal("closed sync should not warn on fetch failure")
	}

	// Non-git target exercises blank default branch branch.
	s.fastForwardIfCleanDefaultBranch(syncTarget{dir: t.TempDir(), where: "nogit"})
}

func TestCovOSPushCycleStandingWorktreeAndEdgeCases(t *testing.T) {
	tmp, origin, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/t-1")
	if err != nil {
		t.Fatal(err)
	}

	// Also add an item worktree under <baseParent>/worktrees/<item>/<repo> for standing agent.
	itemWT := filepath.Join(tmp, "worktrees", "item-1", "wrapper")
	if err := os.MkdirAll(filepath.Dir(itemWT), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, base, "worktree", "add", "-b", "ticket/standing-1", itemWT, "origin/main")
	standingHead := covOSCommitFile(t, itemWT, "s.txt", "s\n", "standing commit")

	// Also create a stray worktree outside agentsRoot and itemWorktreesRoot.
	strayWT := filepath.Join(tmp, "stray-wt")
	mustGit(t, base, "worktree", "add", "-b", "ticket/stray", strayWT, "origin/main")
	covOSCommitFile(t, strayWT, "x.txt", "x\n", "stray commit")

	// Also create a detached worktree inside agentsRoot (ignored).
	detachedWT := filepath.Join(agentsRoot, "agent-2", "wrapper")
	if err := os.MkdirAll(filepath.Dir(detachedWT), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, base, "worktree", "add", "--detach", detachedWT, "origin/main")

	// Agent-1 commit with missing credential first -> skipped.
	agentHead := covOSCommitFile(t, agentDir, "a.txt", "a\n", "agent commit")
	haveCred := false
	nowTime := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	var emitted []AgentBranchPushed
	s := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(agentID string) (map[string]string, bool) {
			if !haveCred {
				return nil, false
			}
			return map[string]string{AgentCredentialEnv: "tok-" + agentID}, true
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
		Now:            func() time.Time { return nowTime },
		Logger:         slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	s.SetStandingAgents(func() []string { return []string{"standing-agent"} })

	if got := s.PushCycle(); len(got) != 0 {
		t.Fatalf("expected 0 pushes without cred, got %+v", got)
	}

	// Tampered config blocks push.
	haveCred = true
	mustGit(t, base, "config", "core.fsmonitor", "true")
	if got := s.PushCycle(); len(got) != 0 {
		t.Fatalf("expected 0 pushes with tampered config, got %+v", got)
	}
	if s.WarningCount("push:the wrapper") != 1 {
		t.Fatal("expected push tamper warning")
	}
	mustGit(t, base, "config", "--unset", "core.fsmonitor")

	// Now both agent-1 and standing-agent worktrees should push.
	pushed := s.PushCycle()
	if len(pushed) != 2 || len(emitted) != 2 {
		t.Fatalf("expected 2 pushes, got %+v (emitted=%+v)", pushed, emitted)
	}
	if got := mustGit(t, origin, "rev-parse", "refs/heads/ticket/t-1"); got != agentHead {
		t.Fatalf("agent-1 branch not pushed: %s != %s", got, agentHead)
	}
	if got := mustGit(t, origin, "rev-parse", "refs/heads/ticket/standing-1"); got != standingHead {
		t.Fatalf("standing branch not pushed: %s != %s", got, standingHead)
	}

	// Second cycle hits handled cache -> 0 pushes.
	if got := s.PushCycle(); len(got) != 0 {
		t.Fatalf("expected 0 pushes on handled cache, got %+v", got)
	}

	// Branch already on origin (ahead == 0) marks handled and skips.
	target := repoTarget(wt, wt.Repositories()[0])
	if got := s.pushIfNew(target, "agent-1", "main", mustGit(t, origin, "rev-parse", "refs/heads/main")); got != nil {
		t.Fatalf("expected nil for already-on-origin commit, got %+v", got)
	}

	// PushCycle with autoPush=false returns nil.
	sNoPush := NewOriginSync(OriginSyncConfig{Worktrees: wt, AutoPush: false})
	if got := sNoPush.PushCycle(); len(got) != 0 {
		t.Fatalf("expected nil when autoPush=false, got %+v", got)
	}
}

func TestCovOSPushFailureBackoffAndRetries(t *testing.T) {
	_, _, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/t-fail")
	if err != nil {
		t.Fatal(err)
	}
	head := covOSCommitFile(t, agentDir, "f.txt", "f\n", "fail commit")

	nowTime := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	s := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(string) (map[string]string, bool) {
			return map[string]string{AgentCredentialEnv: "tok"}, true
		},
		AutoPush:       true,
		MaxAttempts:    3,
		BackoffInitial: 5 * time.Millisecond,
		BackoffMax:     10 * time.Millisecond,
		Now:            func() time.Time { return nowTime },
		Logger:         slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	target := repoTarget(wt, wt.Repositories()[0])

	// Fake git returning fatal error on push, real git otherwise.
	origPath := os.Getenv("PATH")
	fatalBin := covOSFakeGitDir(t, `
for a in "$@"; do
  if [ "$a" = "push" ]; then
    echo "fatal: repository not found" >&2
    exit 128
  fi
done
exec env PATH="`+origPath+`" git "$@"
`)
	t.Setenv("PATH", fatalBin+string(os.PathListSeparator)+origPath)
	if got := s.pushIfNew(target, "agent-1", "ticket/t-fail", head); got != nil {
		t.Fatalf("expected nil on fatal push, got %+v", got)
	}
	// Immediate retry is suppressed by backoff.
	if got := s.pushIfNew(target, "agent-1", "ticket/t-fail", head); got != nil {
		t.Fatalf("expected nil during backoff, got %+v", got)
	}
	// Advance clock past initial backoff -> increments failures to 2.
	nowTime = nowTime.Add(OriginFailureBackoffInitial + time.Second)
	if got := s.pushIfNew(target, "agent-1", "ticket/t-fail", head); got != nil {
		t.Fatalf("expected nil on second fatal push, got %+v", got)
	}

	// Fake git returning transient error then exhausting retries -> PushOutcomeRetryLater.
	transBin := covOSFakeGitDir(t, `
for a in "$@"; do
  if [ "$a" = "push" ]; then
    echo "error: cannot lock ref 'refs/heads/ticket/t-fail'" >&2
    exit 1
  fi
done
exec env PATH="`+origPath+`" git "$@"
`)
	t.Setenv("PATH", transBin+string(os.PathListSeparator)+origPath)
	res := s.Push(base, map[string]string{AgentCredentialEnv: "tok"}, "ticket/t-fail")
	if res.Outcome != PushOutcomeRetryLater {
		t.Fatalf("expected RETRY_LATER, got %+v", res)
	}

	// Transient error with closed during backoff wait returns RETRY_LATER immediately.
	sClose := NewOriginSync(OriginSyncConfig{
		Worktrees:      wt,
		AutoPush:       true,
		MaxAttempts:    3,
		BackoffInitial: 5 * time.Second,
		BackoffMax:     10 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	go func() {
		time.Sleep(25 * time.Millisecond)
		sClose.Close()
	}()
	res2 := sClose.Push(base, map[string]string{AgentCredentialEnv: "tok"}, "ticket/t-fail")
	if res2.Outcome != PushOutcomeRetryLater {
		t.Fatalf("expected RETRY_LATER on close during backoff, got %+v", res2)
	}

	// pushIfNew when closed after Push returns nil.
	t.Setenv("PATH", origPath)
	sClosedAfter := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(string) (map[string]string, bool) {
			return map[string]string{AgentCredentialEnv: "tok"}, true
		},
		AutoPush: true,
		Logger:   slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	// Test timeout path via tiny GitTimeout with a sleeping fake git.
	sleepBin := covOSFakeGitDir(t, `
for a in "$@"; do
  if [ "$a" = "push" ]; then
    sleep 2
    exit 1
  fi
done
exec env PATH="`+origPath+`" git "$@"
`)
	t.Setenv("PATH", sleepBin+string(os.PathListSeparator)+origPath)
	sTimeout := NewOriginSync(OriginSyncConfig{
		Worktrees:      wt,
		AutoPush:       true,
		MaxAttempts:    1,
		GitTimeout:     50 * time.Millisecond,
		BackoffInitial: 5 * time.Millisecond,
		Logger:         slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	resTO := sTimeout.Push(base, map[string]string{AgentCredentialEnv: "tok"}, "ticket/t-fail")
	if resTO.Outcome != PushOutcomeRetryLater {
		t.Fatalf("expected RETRY_LATER on timeout, got %+v", resTO)
	}

	// Also exercise pushIfNew transient branch (failure count + "transient" kind).
	t.Setenv("PATH", transBin+string(os.PathListSeparator)+origPath)
	if got := sClosedAfter.pushIfNew(target, "agent-1", "ticket/t-fail", head); got != nil {
		t.Fatalf("expected nil on transient pushIfNew, got %+v", got)
	}
	if sClosedAfter.WarningCount("push-failed:agent-1:the wrapper:ticket/t-fail") != 1 {
		t.Fatal("expected transient push-failed warning")
	}

	// pushIfNew returns nil if closed immediately.
	sClosedAfter.closed.Store(true)
	if got := sClosedAfter.Push(base, map[string]string{AgentCredentialEnv: "tok"}, "ticket/t-fail"); got.Outcome != PushOutcomeRetryLater {
		t.Fatalf("expected RETRY_LATER when already closed, got %+v", got)
	}
}

func TestCovOSAgentLocalSubmodulesAndInBaseModules(t *testing.T) {
	tmp, _, seed, base, agentsRoot := covOSInitOriginAndBase(t)

	// Create a sibling bare repo to be added as an agent-local submodule (NOT materialized in base).
	subOrigin := filepath.Join(tmp, "sub.git")
	subSeed := filepath.Join(tmp, "sub-seed")
	mustGit(t, tmp, "init", "--bare", "-b", "main", subOrigin)
	mustGit(t, tmp, "clone", subOrigin, subSeed)
	covOSCommitFile(t, subSeed, "sub.txt", "sub\n", "sub init")
	mustGit(t, subSeed, "push", "origin", "main")

	// Add submodule to seed and push, then fetch into base without initializing it.
	mustGit(t, seed, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "sub", "../sub.git", "components/sub")
	mustGit(t, seed, "commit", "-m", "add sub")
	mustGit(t, seed, "push", "origin", "main")
	mustGit(t, base, "fetch", "origin")

	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/local-sub")
	if err != nil {
		t.Fatal(err)
	}

	// Initialize the submodule inside agent-1's worktree (agent-local checkout).
	mustGit(t, agentDir, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "components/sub")
	subDir := filepath.Join(agentDir, "components", "sub")
	// Put it on a feature branch with a new commit so PushCycle pushes it!
	mustGit(t, subDir, "checkout", "-b", "ticket/sub-branch")
	subHead := covOSCommitFile(t, subDir, "work.txt", "w\n", "sub work")

	var emitted []AgentBranchPushed
	s := NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(agentID string) (map[string]string, bool) {
			return map[string]string{AgentCredentialEnv: "tok-" + agentID}, true
		},
		Emit: func(m Message) {
			if p, ok := m.(AgentBranchPushed); ok {
				emitted = append(emitted, p)
			}
		},
		AutoPush: true,
		Logger:   slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})

	if failures := s.FetchAll(); failures != 0 {
		t.Fatalf("expected 0 fetch failures with agent-local sub, got %d", failures)
	}
	pushed := s.PushCycle()
	foundSub := false
	for _, p := range pushed {
		if V(p.Branch) == "ticket/sub-branch" && V(p.SHA) == subHead {
			foundSub = true
		}
	}
	if !foundSub {
		t.Fatalf("expected agent-local submodule branch pushed, got %+v", pushed)
	}
	if got := mustGit(t, subOrigin, "rev-parse", "refs/heads/ticket/sub-branch"); got != subHead {
		t.Fatalf("expected subOrigin branch at %s, got %s", subHead, got)
	}

	// Switching submodule to main skips push on next cycle.
	mustGit(t, subDir, "checkout", "main")
	if got := s.PushCycle(); len(got) != 0 {
		t.Fatalf("expected 0 pushes when sub on default branch, got %+v", got)
	}

	// Unresolvable URL warning in walkAgentLocal. It leaves the root, however deep TMPDIR is (qits-5898).
	mustGit(t, agentDir, "config", "--file", filepath.Join(agentDir, ".gitmodules"), "submodule.sub.url", strings.Repeat("../", 64)+"escape.git")
	if targets := s.agentLocalTargets(wt, "agent-1"); len(targets) != 0 {
		t.Fatalf("expected 0 targets for unresolvable url, got %+v", targets)
	}
	if s.WarningCount("local:components/sub (agent agent-1)") != 1 {
		t.Fatal("expected unresolvable warning")
	}

	// Invalid / missing agent returns nil.
	if got := s.agentLocalTargets(wt, "bad/id"); got != nil {
		t.Fatalf("expected nil for invalid agent, got %+v", got)
	}
	if got := s.agentLocalTargets(wt, "no-such-agent"); got != nil {
		t.Fatalf("expected nil for missing agent, got %+v", got)
	}

	// walkAgentLocal stops at MaxSubmoduleDepth.
	var empty []syncTarget
	s.walkAgentLocal(wt, "agent-1", agentDir, tmp, nil, "", "https://h/r.git", MaxSubmoduleDepth, &empty)

	// ownCheckout returns false on symlink.
	linkPath := filepath.Join(tmp, "link-sub")
	if err := os.Symlink(subDir, linkPath); err != nil {
		t.Fatal(err)
	}
	if ownCheckout(linkPath, linkPath, tmp) {
		t.Fatal("ownCheckout should reject symlink")
	}

	// inBaseModules branches: dir (.git is dir), empty file, non-gitdir file, relative/absolute gitdir inside/outside base modules.
	d1 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(d1, ".git"), 0o755)
	if inBaseModules(wt, d1) {
		t.Fatal("directory .git should return false")
	}
	d2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(d2, ".git"), []byte(""), 0o644)
	if inBaseModules(wt, d2) {
		t.Fatal("empty .git should return false")
	}
	d3 := t.TempDir()
	_ = os.WriteFile(filepath.Join(d3, ".git"), []byte("not-gitdir\n"), 0o644)
	if inBaseModules(wt, d3) {
		t.Fatal("non-gitdir .git should return false")
	}
	d4 := t.TempDir()
	_ = os.WriteFile(filepath.Join(d4, ".git"), []byte("gitdir: "+filepath.Join(base, ".git", "modules", "foo")+"\n"), 0o644)
	if !inBaseModules(wt, d4) {
		t.Fatal("expected true for gitdir inside base modules")
	}
	d5 := t.TempDir()
	_ = os.WriteFile(filepath.Join(d5, ".git"), []byte("gitdir: ../../other\n"), 0o644)
	if inBaseModules(wt, d5) {
		t.Fatal("expected false for relative gitdir outside base modules")
	}

	// Agent worktree with missing base origin URL returns nil targets.
	mustGit(t, base, "remote", "remove", "origin")
	wt.Refresh()
	if got := s.agentLocalTargets(wt, "agent-1"); got != nil {
		t.Fatalf("expected nil when wrapper origin URL empty, got %+v", got)
	}
	_ = strings.TrimSpace
}
