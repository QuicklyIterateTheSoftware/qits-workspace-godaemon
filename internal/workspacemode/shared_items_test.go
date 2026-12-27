package workspacemode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// hostLetsPush has the git host take a push of ticket/<item> only with the token named for it.
func (f *refusalFixture) hostLetsPush(tokens map[string]string) {
	f.t.Helper()
	script := "#!/bin/sh\nwhile read old new ref; do case \"$ref $QITS_TOKEN\" in\n"
	for item, token := range tokens {
		script += "'refs/heads/ticket/" + item + " " + token + "') ;;\n"
	}
	script += "*) echo \"$ref is outside the push scope\" >&2; exit 1 ;;\nesac; done\n"
	hook := filepath.Join(f.origin, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *refusalFixture) item(item string) string {
	f.t.Helper()
	base := f.sync.worktrees.Base()
	dir := filepath.Join(filepath.Dir(base), "worktrees", item, "wrapper")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		f.t.Fatal(err)
	}
	mustGit(f.t, base, "worktree", "add", "-b", "ticket/"+item, dir, "origin/main")
	return dir
}

func twoWorkers(t *testing.T) *refusalFixture {
	f := newRefusalFixture(t)
	f.sync.agentEnvironment = func(id string) (map[string]string, bool) {
		return map[string]string{AgentCredentialEnv: "token-of-" + id}, true
	}
	f.sync.SetStandingAgents(func() []string { return []string{"worker-a", "worker-b"} })
	return f
}

// Two workers in one workspace (qits-5553): each item's branch goes out with the token of the one that holds it.
func TestWorkersThatShareAWorkspacePushEachTheirOwn(t *testing.T) {
	f := twoWorkers(t)
	f.hostLetsPush(map[string]string{"qits-1": "token-of-worker-a", "qits-2": "token-of-worker-b"})
	dirs := map[string]string{"qits-1": f.item("qits-1"), "qits-2": f.item("qits-2")}
	want := []string{"worker-a ticket/qits-1", "worker-b ticket/qits-2"}
	for _, round := range []string{"one", "two"} {
		for item, dir := range dirs {
			covOSCommitFile(t, dir, round+".txt", item, round)
		}
		var said []string
		for _, p := range f.sync.PushCycle() {
			said = append(said, V(p.AgentID)+" "+V(p.Branch))
		}
		slices.Sort(said)
		if !slices.Equal(said, want) {
			t.Fatalf("round %s pushed %q\n%s", round, said, f.logs.String())
		}
	}
	if len(f.refusals()) != 0 || strings.Contains(f.logs.String(), "push failed") {
		t.Fatalf("the other one's token is no refused push: %+v\n%s", f.refusals(), f.logs.String())
	}
	if again := f.sync.PushCycle(); len(again) != 0 {
		t.Fatalf("pushed again: %+v", again)
	}

	// The item changes hands within the workspace.
	f.hostLetsPush(map[string]string{"qits-1": "token-of-worker-a", "qits-2": "token-of-worker-a"})
	covOSCommitFile(t, dirs["qits-2"], "three.txt", "three", "three")
	if pushed := f.sync.PushCycle(); len(pushed) != 1 || V(pushed[0].AgentID) != "worker-a" || len(f.refusals()) != 0 {
		t.Fatalf("pushed %+v, refused %+v", pushed, f.refusals())
	}

	// What nobody may push is told to the one that pushed the branch last.
	f.hostLetsPush(nil)
	covOSCommitFile(t, dirs["qits-2"], "four.txt", "four", "four")
	f.sync.PushCycle()
	f.now = f.now.Add(OriginFailureBackoffMax + time.Second)
	f.sync.PushCycle()
	if got := f.refusals(); len(got) != 1 || V(got[0].AgentID) != "worker-a" || V(got[0].Branch) != "ticket/qits-2" {
		t.Fatalf("refused %+v", got)
	}
}

// Nobody has pushed the branch yet, so it is not known whose it is.
func TestABranchThatNoWorkerMayPushIsToldToAll(t *testing.T) {
	f := twoWorkers(t)
	f.hostLetsPush(nil)
	covOSCommitFile(t, f.item("qits-3"), "one.txt", "one", "one")
	f.sync.PushCycle()
	var told []string
	for _, r := range f.refusals() {
		told = append(told, V(r.AgentID))
	}
	if !slices.Equal(told, []string{"worker-a", "worker-b"}) {
		t.Fatalf("told %q", told)
	}
}

// The one that holds the item got no answer yet, or another one: the other worker hears nothing.
func TestARefusalForScopeIsNotToldToAnotherThanTheHolder(t *testing.T) {
	t.Run("the holder waits", func(t *testing.T) {
		f := twoWorkers(t)
		f.hostLetsPush(map[string]string{"qits-1": "token-of-worker-b"})
		covOSCommitFile(t, f.item("qits-1"), "one.txt", "one", "one")
		clock := f.now
		f.sync.now = func() time.Time { return clock }
		head := filepath.Join(f.origin, "HEAD")
		away := true
		f.sync.agentEnvironment = func(id string) (map[string]string, bool) {
			if id == "worker-b" && away { // its push takes 12 s and finds the host away
				clock = clock.Add(12 * time.Second)
				_ = os.Rename(head, head+".away")
			}
			return map[string]string{AgentCredentialEnv: "token-of-" + id}, true
		}
		f.sync.PushCycle()
		away = false
		if err := os.Rename(head+".away", head); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(20 * time.Second) // the other one is due again, the holder is not
		f.sync.PushCycle()
		if got := f.refusals(); len(got) != 0 {
			t.Fatalf("told %s: %s", V(got[0].AgentID), V(got[0].Reason))
		}
		clock = clock.Add(OriginFailureBackoffMax)
		if pushed := f.sync.PushCycle(); len(pushed) != 1 || V(pushed[0].AgentID) != "worker-b" || len(f.refusals()) != 0 {
			t.Fatalf("pushed %+v, refused %+v", pushed, f.refusals())
		}
	})
	t.Run("the holder's commit is refused", func(t *testing.T) {
		f := twoWorkers(t)
		hook := filepath.Join(f.origin, "hooks", "pre-receive")
		if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nread old new ref\n[ \"$QITS_TOKEN\" = token-of-worker-b ] && "+
			"echo \"$ref: commit message matches no accepted form; x is outside the push scope\" >&2 || echo \"$ref is outside the push scope: no\" >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		covOSCommitFile(t, f.item("qits-1"), "one.txt", "one", "one")
		f.sync.PushCycle()
		if got := f.refusals(); len(got) != 1 || V(got[0].AgentID) != "worker-b" || !strings.Contains(V(got[0].Reason), "commit message") {
			t.Fatalf("told %+v", got)
		}
	})
}

// A branch with an odd name does not tell whose commits it has, but its worktree does.
func TestTheCheckNamesTheWorktreeOfABranch(t *testing.T) {
	f := twoWorkers(t)
	dir := f.item("qits-1")
	mustGit(t, dir, "switch", "-c", "fix-foo")
	covOSCommitFile(t, dir, "one.txt", "one", "one")
	mustGit(t, f.sync.worktrees.Base(), "branch", "no-worktree", "fix-foo")
	covOSCommitFile(t, dir, "two.txt", "two", "two")
	work := f.sync.worktrees.lookIntoBase(time.Now().Add(5*time.Second), func() map[string]bool { return nil })
	got := map[string]string{}
	for _, l := range work.unpushed {
		got[V(l.Branch)] = l.Worktree
	}
	if at, ok := got["no-worktree"]; got["fix-foo"] != dir || at != "" || !ok {
		t.Fatalf("%q", got)
	}
}
