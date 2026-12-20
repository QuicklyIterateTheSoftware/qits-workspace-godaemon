package workspacemode

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestGitEnvironmentScrubbingAndGlobalConfig(t *testing.T) {
	inherited := map[string]string{
		"PATH":                            "/usr/bin",
		"QITS_TOKEN":                      "secret-tok",
		"QITS_WORKSPACE_DAEMON_TOKEN":     "daemon-tok",
		"QITS_WORKSPACE_DAEMON_API_TOKEN": "api-tok",
		"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION": "cfg-secret",
		"MY_APP_SECRET": "s1",
		"DB_PASSWORD":   "p1",
	}
	env := GitEnvironment(inherited, map[string]string{"QITS_TOKEN": "agent-tok"})
	if env["GIT_CONFIG_GLOBAL"] != "/dev/null" {
		t.Errorf("GIT_CONFIG_GLOBAL = %q, want /dev/null when unset", env["GIT_CONFIG_GLOBAL"])
	}
	if env["GIT_TERMINAL_PROMPT"] != "0" {
		t.Errorf("GIT_TERMINAL_PROMPT = %q, want 0", env["GIT_TERMINAL_PROMPT"])
	}
	if env["QITS_TOKEN"] != "agent-tok" {
		t.Errorf("QITS_TOKEN = %q, want agent-tok", env["QITS_TOKEN"])
	}
	for _, scrubbed := range []string{
		"QITS_WORKSPACE_DAEMON_TOKEN",
		"QITS_WORKSPACE_DAEMON_API_TOKEN",
		"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION",
		"MY_APP_SECRET",
		"DB_PASSWORD",
	} {
		if _, exists := env[scrubbed]; exists {
			t.Errorf("expected %s scrubbed", scrubbed)
		}
	}

	inherited["GIT_CONFIG_GLOBAL"] = "/etc/qits-gitconfig"
	env2 := GitEnvironment(inherited, nil)
	if env2["GIT_CONFIG_GLOBAL"] != "/etc/qits-gitconfig" {
		t.Errorf("expected inherited GIT_CONFIG_GLOBAL preserved, got %q", env2["GIT_CONFIG_GLOBAL"])
	}
	if _, exists := env2["QITS_TOKEN"]; exists {
		t.Error("expected QITS_TOKEN scrubbed when overlay empty")
	}
}

func TestGitRunOutputCapAndTimeout(t *testing.T) {
	dir := t.TempDir()
	runTestGit(t, dir, "init", "--quiet")
	big := strings.Repeat("0123456789abcdef", 64) // 1024 bytes
	writeTestFile(t, filepath.Join(dir, "big.txt"), big)
	runTestGit(t, dir, "add", "big.txt")
	runTestGit(t, dir, "commit", "--quiet", "-m", "init")

	out := GitRunWithLimit(dir, nil, 10*time.Second, 100, "show", "HEAD:big.txt")
	if !out.OK() {
		t.Fatalf("git show failed: %+v", out)
	}
	if len(out.Stdout) != 100 {
		t.Errorf("stdout length = %d, want capped at 100", len(out.Stdout))
	}

	// Timeout test via git alias invoking sleep.
	timed := GitRun(dir, nil, 150*time.Millisecond, "-c", "alias.hang=!sleep 10", "hang")
	if !timed.TimedOut() {
		t.Fatalf("expected timeout, got %+v", timed)
	}
	if !strings.Contains(timed.Message(), "timed out") {
		t.Errorf("expected 'timed out' in message, got %q", timed.Message())
	}
}
