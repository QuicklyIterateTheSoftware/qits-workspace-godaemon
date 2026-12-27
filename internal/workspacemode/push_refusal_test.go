package workspacemode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// What the git host's hooks write for each rule (qits-githost-goservice internal/hooks and
// internal/refrules).
const (
	hostSaysMessage = `
qits-githost: every commit this host accepts must have a message in one of the forms below. These commits do not:
  0123456789  retry when the connection timed out [rejected]

Accepted forms of a commit message's first line (the first that matches counts):
  SUBJECT: term(<project>-<n>): message, or term(<project>-<n>, <project>-<n>): message
    for example: feat(qits-1337): refuse malformed commit subjects

refs/heads/ticket/t-1: commit message matches no accepted form; see the remote: lines for the forms`
	hostSaysScope = `refs/heads/ticket/t-1: refs/heads/ticket/t-1 is outside the push scope: this credential may push only refs/heads/ticket/t-2`
)

// refusalFixture is an agent's worktree and an origin whose pre-receive hook is a script.
type refusalFixture struct {
	t        *testing.T
	origin   string
	agentDir string
	sync     *OriginSync
	now      time.Time
	token    string
	emitted  []Message
	logs     bytes.Buffer
}

func newRefusalFixture(t *testing.T) *refusalFixture {
	t.Helper()
	_, origin, _, base, agentsRoot := covOSInitOriginAndBase(t)
	wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
	dir, err := wt.Ensure("agent-1", "ticket/t-1")
	if err != nil {
		t.Fatal(err)
	}
	f := &refusalFixture{t: t, origin: origin, agentDir: dir, now: time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC),
		token: "the-agents-own-token-0123456789"}
	f.sync = NewOriginSync(OriginSyncConfig{
		Worktrees: wt,
		AgentEnvironment: func(string) (map[string]string, bool) {
			return map[string]string{AgentCredentialEnv: f.token}, true
		},
		Emit:        func(m Message) { f.emitted = append(f.emitted, m) },
		AutoPush:    true,
		MaxAttempts: 1,
		Now:         func() time.Time { return f.now },
		Logger:      daemonlog.New(&f.logs, nil),
	})
	return f
}

// hostRefuses installs a pre-receive hook that says text and refuses; "" lets every push in.
func (f *refusalFixture) hostRefuses(text string) {
	f.t.Helper()
	hook := filepath.Join(f.origin, "hooks", "pre-receive")
	script := "#!/bin/sh\nexit 0\n"
	if text != "" {
		script = "#!/bin/sh\ncat >&2 <<'SAID'\n" + text + "\nSAID\nexit 1\n"
	}
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *refusalFixture) commit(name string) string {
	f.t.Helper()
	return covOSCommitFile(f.t, f.agentDir, name, name+"\n", "commit "+name)
}

func (f *refusalFixture) refusals() []AgentPushRefused {
	var out []AgentPushRefused
	for _, m := range f.emitted {
		if r, ok := m.(AgentPushRefused); ok {
			out = append(out, r)
		}
	}
	return out
}

func TestARefusedPushIsReportedOncePerHead(t *testing.T) {
	f := newRefusalFixture(t)
	f.hostRefuses(hostSaysMessage)
	first := f.commit("one")
	f.sync.PushCycle()
	got := f.refusals()
	if len(got) != 1 {
		t.Fatalf("reported %d times: %+v\n%s", len(got), f.emitted, f.logs.String())
	}
	r := got[0]
	if V(r.AgentID) != "agent-1" || V(r.Repository) == "" || V(r.Branch) != "ticket/t-1" || V(r.SHA) != first || V(r.Kind) != PushRefused {
		t.Fatalf("reported %+v", r)
	}
	for _, part := range []string{"These commits do not:\n  0123456789  retry when", "for example: feat(qits-1337)",
		"\n! [remote rejected] ticket/t-1 -> ticket/t-1 (pre-receive hook declined)"} {
		if !strings.Contains(V(r.Reason), part) {
			t.Errorf("the reason lacks %q:\n%s", part, V(r.Reason))
		}
	}

	// Within the pause nothing is tried; after it the head is tried again, and not reported again.
	f.sync.PushCycle()
	for range 3 {
		f.now = f.now.Add(OriginFailureBackoffMax + time.Second)
		f.sync.PushCycle()
	}
	if n := f.sync.failing[refusalKey(f)].failures; n != 4 {
		t.Fatalf("tried %d times, want 4", n)
	}
	if got := f.refusals(); len(got) != 1 {
		t.Fatalf("a retry reported again: %+v", got)
	}

	// A new head that is refused is reported.
	second := f.commit("two")
	f.sync.PushCycle()
	if got := f.refusals(); len(got) != 2 || V(got[1].SHA) != second {
		t.Fatalf("a new head: %+v", got)
	}

	// The rule changed: the retry lands, and that is reported as every push.
	f.hostRefuses("")
	f.now = f.now.Add(OriginFailureBackoffMax + time.Second)
	if pushed := f.sync.PushCycle(); len(pushed) != 1 || V(pushed[0].SHA) != second {
		t.Fatalf("pushed %+v", pushed)
	}
	if len(f.refusals()) != 2 {
		t.Fatalf("a push that landed was reported as refused: %+v", f.refusals())
	}
}

func refusalKey(f *refusalFixture) string {
	for key := range f.sync.failing {
		return key
	}
	return ""
}

func TestAStandingAgentsRefusedPushIsReported(t *testing.T) {
	f := newRefusalFixture(t)
	f.sync.SetStandingAgents(func() []string { return []string{"standing-agent"} })
	base := f.sync.worktrees.Base()
	item := filepath.Join(filepath.Dir(base), "worktrees", "qits-1", "wrapper")
	if err := os.MkdirAll(filepath.Dir(item), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, base, "worktree", "add", "-b", "ticket/qits-1", item, "origin/main")
	head := covOSCommitFile(t, item, "s.txt", "s\n", "standing commit")
	f.hostRefuses(hostSaysScope)
	f.sync.PushCycle()
	got := f.refusals()
	if len(got) != 1 || V(got[0].AgentID) != "standing-agent" || V(got[0].Branch) != "ticket/qits-1" || V(got[0].SHA) != head {
		t.Fatalf("reported %+v", got)
	}
	if !strings.Contains(V(got[0].Reason), "is outside the push scope: this credential may push only") {
		t.Fatalf("reason %q", V(got[0].Reason))
	}
}

func TestADivergedBranchIsReportedOnce(t *testing.T) {
	f := newRefusalFixture(t)
	f.commit("one")
	f.sync.PushCycle()
	mustGit(t, f.agentDir, "commit", "--amend", "-m", "rewritten")
	head := mustGit(t, f.agentDir, "rev-parse", "HEAD")
	f.sync.PushCycle()
	f.now = f.now.Add(time.Hour)
	f.sync.PushCycle()
	got := f.refusals()
	if len(got) != 1 || V(got[0].Kind) != PushDiverged || V(got[0].SHA) != head || V(got[0].Repository) == "" {
		t.Fatalf("reported %+v", got)
	}
	if !strings.HasPrefix(V(got[0].Reason), "! [rejected] ") || strings.Contains(V(got[0].Reason), "hint:") {
		t.Fatalf("reason %q", V(got[0].Reason))
	}
}

// Real git against answers that say nothing about the push, and the one that does.
func TestOnlyTheHostsRefusalIsReportedOfHTTPAnswers(t *testing.T) {
	for _, c := range []struct {
		status  int
		refused bool
	}{{401, false}, {404, false}, {500, false}, {502, false}, {503, false}, {403, true}} {
		f := newRefusalFixture(t)
		f.commit("one")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, "this token may only read")
		}))
		url := strings.Replace(srv.URL, "://", "://agent:hunter2@", 1) + "/git/p/r.git"
		mustGit(t, f.agentDir, "remote", "set-url", "origin", url)
		f.sync.worktrees.Refresh()
		f.sync.PushCycle()
		srv.Close()
		got := f.refusals()
		if (len(got) == 1) != c.refused {
			t.Errorf("%d: reported %+v\n%s", c.status, got, f.logs.String())
		}
		if !strings.Contains(f.logs.String(), "push failed") {
			t.Errorf("%d: no failed push in the log: %s", c.status, f.logs.String())
		}
		for _, r := range got {
			if reason := V(r.Reason); !strings.Contains(reason, "returned error: 403") || strings.Contains(reason, "hunter2") {
				t.Errorf("%d: reason %q", c.status, reason)
			}
		}
		if strings.Contains(f.logs.String(), "hunter2") {
			t.Errorf("%d: a credential in the log", c.status)
		}
	}
}

func TestANetworkFaultIsNotReported(t *testing.T) {
	f := newRefusalFixture(t)
	f.commit("one")
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nobody listens
	for _, url := range []string{url + "/r.git", "http://no-such-host.invalid/r.git"} {
		mustGit(t, f.agentDir, "remote", "set-url", "origin", url)
		f.sync.worktrees.Refresh()
		f.now = f.now.Add(time.Hour)
		f.sync.PushCycle()
	}
	if n := f.sync.failing[refusalKey(f)].failures; n != 2 || len(f.emitted) != 0 {
		t.Fatalf("%d failures, reported %+v", n, f.emitted)
	}
}

func TestTheClassOfAPushsOutput(t *testing.T) {
	const declined = " ! [remote rejected] %B -> %B (pre-receive hook declined)\nerror: failed to push some refs to 'http://githost/git/p/r'\n"
	remote := func(said string) string {
		return "remote: " + strings.ReplaceAll(said, "\n", "        \nremote: ") + "        \nTo http://githost/git/p/r\n"
	}
	status := func(branch string) string { return strings.ReplaceAll(declined, "%B", branch) }
	for name, c := range map[string]struct {
		output string
		want   pushRejection
	}{
		// The commit's subject says "connection", "timed out" and "[rejected]".
		"commit message":  {remote(hostSaysMessage) + status("ticket/t-1"), rejectionRefused},
		"scope":           {remote(hostSaysScope) + status("ticket/t-1"), rejectionRefused},
		"a telling name":  {remote(hostSaysScope) + status("ticket/lock-failed-connection"), rejectionRefused},
		"protected ref":   {remote("refs/heads/main: protected ref refs/heads/main: updating it directly is refused") + " ! [remote rejected] main -> main (hook declined)\n", rejectionRefused},
		"no verdict":      {remote("refs/heads/x: refused: this push's checks left no verdict") + " ! [remote rejected] x -> x (hook declined)\n", rejectionTransient},
		"a broken hook":   {remote("qits-githost: pre-receive hook failed: write: no space left on device") + status("x"), rejectionTransient},
		"a quoted fault":  {remote("  0123456789  qits-githost: update hook failed: x") + status("x"), rejectionRefused},
		"a lock":          {" ! [remote rejected] x -> x (cannot lock ref 'refs/heads/x': is at a but expected b)\n", rejectionTransient},
		"no disk":         {" ! [remote rejected] x -> x (unpacker error)\n", rejectionTransient},
		"diverged":        {" ! [rejected]        x -> x (non-fast-forward)\nerror: failed to push some refs\n", rejectionNonFastForward},
		"diverged there":  {" ! [remote rejected] x -> x (non-fast-forward)\n", rejectionNonFastForward},
		"host closed":     {"fatal: the remote end hung up unexpectedly\n", rejectionTransient},
		"host is away":    {"fatal: unable to access 'http://githost/git/p/r/': The requested URL returned error: 503\n", rejectionFatal},
		"token too small": {"remote: this token may only read\nfatal: unable to access 'http://githost/git/p/r/': The requested URL returned error: 403\n", rejectionRefused},
	} {
		if got := classifyPushRejection(c.output); got != c.want {
			t.Errorf("%s: class %d, want %d", name, got, c.want)
		}
	}
}

func TestARefusalsReasonIsShortAndHoldsNoCredential(t *testing.T) {
	token := "abcdefghijklmnopqrstuvwxyz"
	platform := "qits_tok_" + strings.Repeat("A", 43)
	verdict := " ! [remote rejected] x -> x (pre-receive hook declined)"
	// The credentials stand where the cut falls.
	said := strings.Repeat("é", 880) + " http://user:hunter2@host/x " + token + " " + platform + " " + strings.Repeat("z", 2000)
	got := pushRefusalReason("remote: \x1b[31m"+said+"\x1b[0m\nTo http://user:hunter2@host/x\n"+verdict+"\n", token)
	if n := utf8.RuneCountInString(got); n != maxPushReason {
		t.Errorf("%d characters, want %d", n, maxPushReason)
	}
	if !strings.HasSuffix(got, "…\n"+strings.TrimSpace(verdict)) || strings.Contains(got, "\x1b") {
		t.Errorf("reason %q", got)
	}
	for _, secret := range []string{"hunter", "abcdefgh", "qits_tok_A"} {
		if strings.Contains(got, secret) {
			t.Errorf("the reason holds %q: %s", secret, got)
		}
	}
}

func TestAReportedRefusalAndTheLogHoldNoCredential(t *testing.T) {
	f := newRefusalFixture(t)
	f.commit("one")
	f.hostRefuses("no: http://agent:hunter2@githost/x and " + f.token)
	f.sync.PushCycle()
	got := f.refusals()
	if len(got) != 1 || !strings.Contains(V(got[0].Reason), "no: http://***@githost/x and ") {
		t.Fatalf("reported %+v", got)
	}
	for _, text := range []string{V(got[0].Reason), f.logs.String()} {
		if strings.Contains(text, "hunter2") || strings.Contains(text, f.token) {
			t.Fatalf("a credential in %q", text)
		}
	}
}

// The same bytes as qits-workspaces-goservice's internal/daemonproto TestAgentPushRefused.
func TestTheRefusalsFrame(t *testing.T) {
	const frame = `{"type":"agentPushRefused","agentId":"a-1","repository":"qits-ci-service","branch":"ticket/qits-1","sha":"cafebabe","kind":"REFUSED","reason":"line one\nline \"two\""}`
	m := AgentPushRefused{AgentID: S("a-1"), Repository: S("qits-ci-service"), Branch: S("ticket/qits-1"), SHA: S("cafebabe"),
		Kind: S(PushRefused), Reason: S("line one\nline \"two\"")}
	raw, err := Encode(m)
	if err != nil || string(raw) != frame {
		t.Fatalf("%s %v", raw, err)
	}
	back, err := Decode(raw)
	if err != nil || V(back.(AgentPushRefused).Reason) != *m.Reason || V(back.(AgentPushRefused).Kind) != PushRefused {
		t.Fatalf("%+v %v", back, err)
	}
}
