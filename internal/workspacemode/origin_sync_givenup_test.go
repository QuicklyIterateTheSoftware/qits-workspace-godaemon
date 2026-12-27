package workspacemode

import (
	"bytes"
	"log/slog"
	"os"
	"testing"
)

func givenUpSyncer(wt *AgentWorktrees, logs *bytes.Buffer) *OriginSync {
	return NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(string) (map[string]string, bool) {
			return map[string]string{AgentCredentialEnv: "tok"}, true
		},
		AutoPush: true,
		Logger:   slog.New(slog.NewTextHandler(logs, nil)),
	})
}

// qits-5452: a branch the git host gave up stays given up after a daemon restart, and a new commit
// takes it back.
func TestGivenUpBranchNotPushedBackAfterRestart(t *testing.T) {
	_, origin, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/x-1")
	if err != nil {
		t.Fatal(err)
	}
	c := covOSCommitFile(t, agentDir, "w.txt", "w\n", "work")

	var logs bytes.Buffer
	if pushed := givenUpSyncer(wt, &logs).PushCycle(); len(pushed) != 1 {
		t.Fatalf("expected the first push, got %+v", pushed)
	}

	mustGit(t, origin, "update-ref", "refs/qits/given-up/ticket/x-1/"+c, c)
	mustGit(t, origin, "update-ref", "-d", "refs/heads/ticket/x-1")

	restarted := givenUpSyncer(wt, &logs)
	if failures := restarted.FetchAll(); failures != 0 {
		t.Fatalf("expected 0 fetch failures, got %d", failures)
	}
	if HasRef(base, "refs/remotes/origin/ticket/x-1") {
		t.Fatal("expected the pruning fetch to drop origin/ticket/x-1")
	}
	if pushed := restarted.PushCycle(); len(pushed) != 0 {
		t.Fatalf("expected the given-up branch not to be pushed back, got %+v", pushed)
	}
	if HasRef(origin, "refs/heads/ticket/x-1") {
		t.Fatal("the given-up branch was pushed back to the origin")
	}
	if !bytes.Contains(logs.Bytes(), []byte("not pushing a given-up branch back")) {
		t.Fatalf("expected the given-up log line, got %s", logs.String())
	}
	if pushed := restarted.PushCycle(); len(pushed) != 0 {
		t.Fatalf("expected the handled head to stay unpushed, got %+v", pushed)
	}

	next := covOSCommitFile(t, agentDir, "w2.txt", "w2\n", "more work")
	pushed := restarted.PushCycle()
	if len(pushed) != 1 || V(pushed[0].SHA) != next {
		t.Fatalf("expected the new head to be pushed, got %+v", pushed)
	}
	if got := mustGit(t, origin, "rev-parse", "refs/heads/ticket/x-1"); got != next {
		t.Fatalf("expected origin ticket/x-1 at %s, got %s", next, got)
	}
}

func TestGivenUpNewBranchWithoutKeptRefIsPushed(t *testing.T) {
	_, origin, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/x-2")
	if err != nil {
		t.Fatal(err)
	}
	head := covOSCommitFile(t, agentDir, "n.txt", "n\n", "new")
	// A kept ref for another head of the branch does not hold this one back.
	mustGit(t, origin, "update-ref", "refs/qits/given-up/ticket/x-2/"+mustGit(t, origin, "rev-parse", "main"), "main")

	var logs bytes.Buffer
	pushed := givenUpSyncer(wt, &logs).PushCycle()
	if len(pushed) != 1 || V(pushed[0].SHA) != head {
		t.Fatalf("expected the new branch to be pushed, got %+v", pushed)
	}
	if got := mustGit(t, origin, "rev-parse", "refs/heads/ticket/x-2"); got != head {
		t.Fatalf("expected origin ticket/x-2 at %s, got %s", head, got)
	}
}

func TestGivenUpUnansweredQuestionStillPushes(t *testing.T) {
	_, origin, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	agentDir, err := wt.Ensure("agent-1", "ticket/x-3")
	if err != nil {
		t.Fatal(err)
	}
	head := covOSCommitFile(t, agentDir, "u.txt", "u\n", "unanswered")
	// The host keeps the head without the branch, as if it were given up before.
	mustGit(t, agentDir, "push", "origin", head+":refs/qits/given-up/ticket/x-3/"+head)

	origPath := os.Getenv("PATH")
	bin := covOSFakeGitDir(t, `
for a in "$@"; do
  if [ "$a" = "ls-remote" ]; then
    echo "fatal: unable to access origin" >&2
    exit 128
  fi
done
exec env PATH="`+origPath+`" git "$@"
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+origPath)

	var logs bytes.Buffer
	pushed := givenUpSyncer(wt, &logs).PushCycle()
	if len(pushed) != 1 || V(pushed[0].SHA) != head {
		t.Fatalf("expected an unanswered question to push as today, got %+v", pushed)
	}
	if got := mustGit(t, origin, "rev-parse", "refs/heads/ticket/x-3"); got != head {
		t.Fatalf("expected origin ticket/x-3 at %s, got %s", head, got)
	}
}
