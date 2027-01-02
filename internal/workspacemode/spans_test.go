package workspacemode

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

// plantedToken has the form of a token, plantedSecret has none: only the lists keep that one in.
const plantedToken = "gh" + "p_plantedfake0123456789"

// spansOf runs work and answers the spans it made. None of the planted texts may be in the export.
func spansOf(t *testing.T, work func(spans *telemetry.Spans)) []receiver.Span {
	t.Helper()
	observability := receiver.New(t, nil)
	_, spans, stop := telemetry.Start(telemetry.Config{Domain: receiver.Domain, Stdout: daemonlog.New(&bytes.Buffer{}, nil),
		Token: func() string { return receiver.Token }})
	work(spans)
	stop()
	for _, text := range []string{plantedSecret, plantedToken, plantedPath, receiver.Token, "127.0.0.1", "file://"} {
		if strings.Contains(observability.Raw(), text) {
			t.Errorf("%q was exported: %q", text, observability.Raw())
		}
	}
	return observability.Spans()
}

// wantSpan is one span: below names its parent, attributes only those that say how it went.
type wantSpan struct {
	name, below, reason string
	attributes          map[string]string
}

func holdSpans(t *testing.T, got []receiver.Span, want ...wantSpan) {
	t.Helper()
	names := map[string]string{"": ""}
	for _, s := range got {
		names[s.SpanID] = s.Name
	}
	if len(got) != len(want) {
		t.Fatalf("%d spans, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		s := got[i]
		if s.Name != w.name || names[s.ParentID] != w.below || s.Reason != w.reason || s.Failed != (w.reason != "") || s.Extras != 0 {
			t.Errorf("%d: %+v, want %+v", i, s, w)
		}
		if !maps.Equal(s.Attributes, w.attributes) {
			t.Errorf("%s: attributes %v, want %v", s.Name, s.Attributes, w.attributes)
		}
	}
}

func number(text string) string { return "int_value:" + text }

func TestTheSpansOfProvisioning(t *testing.T) {
	pauses := submoduleRetryPauses
	submoduleRetryPauses = nil
	t.Cleanup(func() { submoduleRetryPauses = pauses })
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	tmp := t.TempDir()
	base := filepath.Join(tmp, plantedPath)
	root, sub := filepath.Join(base, "p", "repo-a"), filepath.Join(base, "p", "sub")
	initBareRepoWithCommit(t, root)
	initBareRepoWithCommit(t, sub)
	w := filepath.Join(tmp, "w")
	runTestGit(t, tmp, "clone", "--quiet", root, w)
	runTestGit(t, w, "submodule", "--quiet", "add", "../sub", "parts/"+plantedSecret)
	runTestGit(t, w, "commit", "--quiet", "-m", plantedSecret)
	runTestGit(t, w, "push", "--quiet", "origin", "main")
	env := ProvisionEnv{ProjectID: "p", RepoName: "repo-a", GitBaseURL: "file://" + base}
	quiet := func(Message) {}
	run := func(env ProvisionEnv, dir string, emit func(Message), want bool) []receiver.Span {
		return spansOf(t, func(spans *telemetry.Spans) {
			if got := provisionDir(context.Background(), spans, dir, env, emit); got != want {
				t.Errorf("provisioned: %v", got)
			}
		})
	}
	whole := map[string]string{"repository": "repo-a"}

	target := filepath.Join(tmp, "target")
	holdSpans(t, run(env, target, quiet, true),
		wantSpan{"provision.clone", "provision", "", map[string]string{"exitCode": number("0")}},
		wantSpan{"provision.submodules", "provision", "", map[string]string{"count": number("1"), "failed": number("0")}},
		wantSpan{"provision", "", "", whole})
	// Again, with the checkout there.
	holdSpans(t, run(env, target, quiet, true),
		wantSpan{"provision.submodules", "provision", "", map[string]string{"count": number("1"), "failed": number("0")}},
		wantSpan{"provision", "", "", whole})
	if err := os.Rename(sub, sub+"-away"); err != nil {
		t.Fatal(err)
	}
	holdSpans(t, run(env, filepath.Join(tmp, "second"), quiet, true),
		wantSpan{"provision.clone", "provision", "", map[string]string{"exitCode": number("0")}},
		wantSpan{"provision.submodules", "provision", "git_failed", map[string]string{"count": number("1"), "failed": number("1")}},
		wantSpan{"provision", "", "", whole})

	bad := env
	bad.GitBaseURL = "http://user:" + plantedSecret + "@127.0.0.1:1/git"
	bad.RepoName = "https://user:" + plantedSecret + "@host/" + plantedToken
	holdSpans(t, run(bad, filepath.Join(tmp, "third"), quiet, false),
		wantSpan{"provision.clone", "provision", "git_failed", map[string]string{"exitCode": number("128")}},
		wantSpan{"provision", "", "git_failed", map[string]string{"repository": "https://***@host/***"}})
	holdSpans(t, run(ProvisionEnv{RepoName: "repo-a"}, filepath.Join(tmp, "fourth"), quiet, false),
		wantSpan{"provision", "", "not_configured", whole})

	panicked := false
	holdSpans(t, run(env, filepath.Join(tmp, "fifth"), func(m Message) {
		if _, chunk := m.(CommandChunk); !chunk && !panicked {
			panicked = true
			panic(errors.New(plantedSecret))
		}
	}, false), wantSpan{"provision", "", "panic", whole})
	// The checkouts of the other projects come and go by a clock, so they make none.
	if got := spansOf(t, func(*telemetry.Spans) { ProvisionDir(target, env, quiet) }); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

func TestTheSpansOfAPush(t *testing.T) {
	branch := "ticket/" + plantedToken
	attributes := func(result string, more ...string) map[string]string {
		out := map[string]string{"agentId": "agent-1", "repository": "wrapper", "branch": "ticket/***", "result": result}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	for name, c := range map[string]struct {
		prepare func(t *testing.T, f *refusalFixture)
		want    wantSpan
		traced  bool // the log says something of it
	}{
		"pushed": {func(*testing.T, *refusalFixture) {}, wantSpan{"push", "", "", attributes("PUSHED")}, false},
		"refused": {func(_ *testing.T, f *refusalFixture) { f.hostRefuses(hostSaysMessage + plantedSecret) },
			wantSpan{"push", "", "push_refused", attributes("REFUSED", "failures", number("1"))}, true},
		"diverged": {func(t *testing.T, f *refusalFixture) {
			mustGit(t, f.agentDir, "push", "origin", "HEAD:refs/heads/"+branch)
			mustGit(t, f.agentDir, "commit", "--amend", "-m", plantedSecret)
		}, wantSpan{"push", "", "push_refused", attributes("DIVERGED")}, false},
		"no answer": {func(t *testing.T, f *refusalFixture) {
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", covOSFakeGitDir(t, `case " $* " in *" push "*) echo "fatal: `+plantedSecret+`" >&2; exit 128;; esac; exec `+git+` "$@"`))
		}, wantSpan{"push", "", "push_no_answer", attributes("FAILED", "failures", number("1"))}, true},
		"cancelled": {func(t *testing.T, f *refusalFixture) {
			f.sync.closed.Store(true)
		}, wantSpan{"push", "", "", attributes("cancelled")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusalFixture(t)
			f.token = plantedSecret + "-token"
			f.commit("one")
			mustGit(t, f.agentDir, "branch", "-m", branch)
			target := repoTarget(f.sync.worktrees, f.sync.worktrees.Repositories()[0])
			target.name = "wrapper"
			head := mustGit(t, f.agentDir, "rev-parse", "HEAD")
			c.prepare(t, f)
			if name == "diverged" {
				head = mustGit(t, f.agentDir, "rev-parse", "HEAD")
			}

			observability := receiver.New(t, nil)
			export, spans, stop := telemetry.Start(telemetry.Config{Domain: receiver.Domain, Stdout: daemonlog.New(&bytes.Buffer{}, nil),
				Token: func() string { return receiver.Token }})
			f.sync.spans, f.sync.logger = spans, daemonlog.New(&f.logs, nil, export)
			f.sync.pushIfNew(target, "agent-1", branch, head)
			stop()

			got := observability.Spans()
			holdSpans(t, got, c.want)
			for _, text := range []string{plantedSecret, plantedToken} {
				if strings.Contains(observability.Raw(), text) {
					t.Errorf("%q was exported", text)
				}
			}
			inside := slices.ContainsFunc(observability.Records(), func(r receiver.Record) bool {
				return r.Message == "push failed" && r.TraceID == got[0].TraceID && r.SpanID == got[0].SpanID
			})
			if inside != c.traced {
				t.Errorf("a log record with the ids of the span: %v", inside)
			}
		})
	}
}

func TestTheSpansOfAnAgent(t *testing.T) {
	fx := covARSetupRepo(t)
	fake := &covARFakeAgentCommands{chatSendOK: true, keystrokesOK: true}
	rt, store, _, _ := covARNewHarness(t, fx, fake)
	const session = "0b9d3c1e-7a52-4c1b-9f0e-2d8f6a1b3c4d"
	request := AgentStartRequest{AgentID: "a1", WorkID: "PROJ-1", WrapperBranch: "ticket/t-1", Instruction: plantedSecret,
		Env: map[string]string{AgentCredentialEnv: plantedToken}, Entity: &codingagents.EntityFacts{Title: plantedSecret}}
	run := func(req AgentStartRequest) (started AgentStarted, err error, got []receiver.Span) {
		got = spansOf(t, func(spans *telemetry.Spans) {
			rt.spans = spans
			started, err = rt.Start(req)
		})
		rt.spans = nil
		return started, err, got
	}
	agent := map[string]string{"agentId": "a1"}
	launch := func(result string, started AgentStarted) map[string]string {
		out := map[string]string{"agentId": "a1", "mode": "CHAT", "result": result}
		if started.Launched {
			out["harness"], out["commandId"], out["sessionId"] = apigen.AgentTypeClaude.String(), started.CommandID, V(started.SessionID)
			if out["sessionId"] == "" {
				delete(out, "sessionId")
			}
		}
		return out
	}
	stop := func(id string) {
		store.Update(id, func(c commands.Command) commands.Command {
			c.Status = apigen.CommandStatusExited
			return c
		})
	}

	fake.launchErr = errors.New("claude -p " + plantedSecret)
	started, err, got := run(request)
	if err == nil {
		t.Fatal("started")
	}
	holdSpans(t, got, wantSpan{"agent.launch", "agent.start", "launch_failed", launch("new", started)},
		wantSpan{"agent.start", "", "launch_failed", agent})
	fake.launchErr = nil

	bad := request
	bad.WrapperBranch = "main"
	_, _, got = run(bad)
	holdSpans(t, got, wantSpan{"agent.start", "", "invalid_input", agent})
	bad.AgentID = "../" + plantedSecret
	_, _, got = run(bad)
	holdSpans(t, got)

	started, err, got = run(request)
	if err != nil {
		t.Fatal(err)
	}
	holdSpans(t, got, wantSpan{"agent.launch", "agent.start", "", launch("new", started)}, wantSpan{"agent.start", "", "", agent})
	_, _, got = run(request) // it runs already
	holdSpans(t, got)
	stop(started.CommandID)

	// Its session is on the host only.
	request.SessionID, request.Restorable = session, true
	wanted := map[string]string{"agentId": "a1", "result": "restore_wanted"}
	restore := func(files, size string) map[string]string {
		return map[string]string{"agentId": "a1", "sessionId": session, "count": number(files), "bytes": number(size)}
	}
	_, _, got = run(request)
	holdSpans(t, got, wantSpan{"agent.start", "", "", wanted})
	time.Sleep(20 * time.Millisecond)
	_, _, got = run(request) // asked twice, it is one restore
	holdSpans(t, got, wantSpan{"agent.start", "", "", wanted})
	got = spansOf(t, func(spans *telemetry.Spans) {
		rt.spans = spans
		for i, chunk := range []string{plantedSecret, "\n"} {
			if _, err := rt.RestoreSessionFile("a1", session, "main", int64(i*len(plantedSecret)), chunk, i == 1); err != nil {
				t.Error(err)
			}
		}
	})
	holdSpans(t, got) // no span for a chunk
	started, err, got = run(request)
	if err != nil || !started.Resumed {
		t.Fatal(started, err)
	}
	holdSpans(t, got, wantSpan{"session.restore", "", "", restore("1", "13")},
		wantSpan{"agent.launch", "agent.start", "", launch("resumed", started)}, wantSpan{"agent.start", "", "", agent})
	if got[0].Took < 20*time.Millisecond {
		t.Errorf("the restore took %s", got[0].Took)
	}
	stop(started.CommandID)

	// The host has no copy.
	request.SessionID = strings.Replace(session, "0b", "0c", 1)
	run(request)
	request.Restorable = false
	started, err, got = run(request)
	if err != nil {
		t.Fatal(err)
	}
	lost := restore("0", "0")
	lost["sessionId"] = request.SessionID
	holdSpans(t, got, wantSpan{"session.restore", "", "restore_incomplete", lost},
		wantSpan{"agent.launch", "agent.start", "", launch("new", started)}, wantSpan{"agent.start", "", "", agent})
	stop(started.CommandID)

	// A turn starts the stopped harness again.
	got = spansOf(t, func(spans *telemetry.Spans) {
		rt.spans = spans
		if _, err := rt.Turn("a1", plantedSecret); err != nil {
			t.Error(err)
		}
	})
	if len(got) != 1 || got[0].Name != "agent.launch" || got[0].ParentID != "" {
		t.Errorf("%+v", got)
	}

	rt.factory = func(AgentSeat) *codingagents.AgentLaunchService { panic(errors.New(plantedSecret)) }
	request.AgentID, request.SessionID = "a2", ""
	request.WrapperBranch = "ticket/t-2"
	got = spansOf(t, func(spans *telemetry.Spans) {
		rt.spans = spans
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		_, _ = rt.Start(request)
	})
	holdSpans(t, got, wantSpan{"agent.start", "", "panic", map[string]string{"agentId": "a2"}})
}

// The clocks of the daemon run about a hundred times too fast here, and make no span.
func TestAnIdleDaemonMakesNoSpans(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	tmp := t.TempDir()
	initBareRepoWithCommit(t, filepath.Join(tmp, "p", "app-app"))
	var beats atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			beats.Add(1)
		}
	}))
	defer server.Close()
	clocks := map[string]string{EnvAutoPushPollMS: "100", EnvBaseSyncIntervalMS: "200", EnvHeartbeatIntervalMS: "50"}
	cfg := LoadConfig(func(name string) string { return clocks[name] })
	cfg.URL = "ws" + strings.TrimPrefix(server.URL, "http")
	cfg.WorkspaceID, cfg.ProjectID, cfg.RepoName, cfg.GitBaseURL = "ws-1", "p", "app-app", "file://"+tmp
	cfg.ClaudeMount, cfg.HooksPort, cfg.AutoPushEnabled, cfg.TranscriptShipPollMS = t.TempDir(), 0, true, 50

	got := spansOf(t, func(spans *telemetry.Spans) {
		dir := t.TempDir()
		runTestGit(t, "", "clone", "--quiet", "file://"+filepath.Join(tmp, "p", "app-app"), filepath.Join(dir, "base", "app"))
		rt, err := NewRuntime(cfg, RuntimeOptions{Logger: daemonlog.New(&bytes.Buffer{}, nil), Spans: spans, WorkspaceDir: dir,
			Processes: covARProcessRunner{
				exec: func([]string, string, map[string]string, time.Duration) (codingagents.ProcessResult, error) {
					return codingagents.ProcessResult{}, nil
				}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		rt.mu.RLock()
		synced := rt.originSync != nil
		rt.mu.RUnlock()
		if !synced || beats.Load() < 40 {
			t.Errorf("synced %v, %d heartbeats: the daemon did not run", synced, beats.Load())
		}
		if err := rt.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var names []string
	for _, s := range got {
		names = append(names, s.Name)
	}
	slices.Sort(names)
	if want := []string{"control.connect", "provision"}; !slices.Equal(names, want) {
		t.Errorf("spans %v, want only those of the start %v", names, want)
	}
}
