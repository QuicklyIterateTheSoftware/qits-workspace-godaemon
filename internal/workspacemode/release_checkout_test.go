package workspacemode

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// releaseRuntime is a daemon whose /workspace is a read-only checkout (qits-4851), provisioned
// already, with a stand-in for the qits CLI that notes how it was called and stays up.
func releaseRuntime(t *testing.T) (*Runtime, string, string) {
	t.Helper()
	dir := t.TempDir()
	ws, called := filepath.Join(dir, "workspace"), filepath.Join(dir, "called")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")
	cli := filepath.Join(dir, "qits")
	script := "#!/bin/sh\necho \"$@\" > " + called + "\nexec sleep 60\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(func(key string) string {
		return map[string]string{EnvCheckout: CheckoutRelease, EnvWorkspaceID: "ws-7", EnvRepoName: "qits-qits",
			EnvClaudeMount: filepath.Join(dir, "claude"), EnvGitBaseURL: "https://githost.example/git", EnvTermGraceMS: "200"}[key]
	})
	rt, err := NewRuntime(cfg, RuntimeOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), WorkspaceDir: ws,
		Processes: covRTProcessRunner{}, SkipProvision: true, CheckoutBinary: cli})
	if err != nil {
		t.Fatal(err)
	}
	rt.startWorkspace()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Close(ctx)
	})
	return rt, ws, called
}

func TestAReleaseCheckoutIsFollowedAndNothingIsPushedFromIt(t *testing.T) {
	rt, ws, called := releaseRuntime(t)
	if rt.originSync != nil {
		t.Fatal("a read-only checkout has a push loop")
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got, _ = os.ReadFile(called); len(got) > 0 {
			break
		}
	}
	if want := "checkout-daemon --path " + ws; strings.TrimSpace(string(got)) != want {
		t.Fatalf("the checkout is followed with %q, want %q", got, want)
	}
}

func TestProjectAgentsShareTheReleaseCheckoutAndLeaveItClean(t *testing.T) {
	rt, ws, _ := releaseRuntime(t)
	for _, id := range []string{"desk-1", "room-1"} {
		// No harness is signed in here, so the launch itself is refused; the agent is known by then.
		_, _ = rt.agents.Start(AgentStartRequest{AgentID: id, Standing: true})
	}
	views := rt.agents.List()
	if len(views) != 2 {
		t.Fatalf("known are %+v", views)
	}
	for _, v := range views {
		// The desk's session is kept under the directory it ran in, so this must stay /workspace.
		if v.Path != ws {
			t.Fatalf("agent %s works in %s, want %s", v.AgentID, v.Path, ws)
		}
	}
	out, err := exec.Command("git", "-C", ws, "status", "--porcelain").CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("the checkout is not clean, so it would stop following releases: %q %v", out, err)
	}
	// One goes, the other stays.
	if refused, err := rt.agents.Remove("room-1", true, nil); err != nil || refused != nil {
		t.Fatalf("remove: %+v %v", refused, err)
	}
	if left := rt.agents.List(); len(left) != 1 || left[0].AgentID != "desk-1" {
		t.Fatalf("left are %+v", left)
	}
	if _, err := os.Stat(filepath.Join(ws, "README.md")); err != nil {
		t.Fatalf("removing an agent took the checkout along: %v", err)
	}
}

func TestAReleaseCheckoutTakesNoAgentThatWrites(t *testing.T) {
	rt, _, _ := releaseRuntime(t)
	for name, req := range map[string]AgentStartRequest{
		"a ticket's agent": {AgentID: "a-1", WorkID: "w-1", WrapperBranch: "ticket/qits-1"},
		"an ad-hoc agent":  {AgentID: "a-2", Adhoc: true, WrapperBranch: "external/fox"},
	} {
		_, err := rt.agents.Start(req)
		if e, ok := err.(*AgentWorktreeError); !ok || e.Status != http.StatusBadRequest || !strings.Contains(e.Error(), "read-only") {
			t.Errorf("%s: %v", name, err)
		}
	}
	env := harnessEnvironment(&runtimeAgent{agentID: "desk-1", standing: true, directory: "/workspace"}, "wrap", true)
	if env[WorktreeCommandsEnvVar] != "false" || env[WorktreeCheckoutEnvVar] != "" {
		t.Errorf("a project agent may make worktrees: %v", env)
	}
}

func TestWithoutTheSettingTheWorkspaceIsWritable(t *testing.T) {
	if LoadConfig(func(string) string { return "" }).ReleaseCheckout {
		t.Fatal("a workspace is read-only by default")
	}
}
