package workspacemode

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func commitWithHooks(dir, msg string) (int, string) {
	cmd := exec.Command("git", "-C", dir, "commit", "-m", msg)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Agent",
		"GIT_AUTHOR_EMAIL=agent@example.invalid",
		"GIT_COMMITTER_NAME=Agent",
		"GIT_COMMITTER_EMAIL=agent@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out)
		}
		return -1, err.Error()
	}
	return 0, string(out)
}

func TestCommitGuardEnforcesBranchesAndHints(t *testing.T) {
	tmp := t.TempDir()
	agentsRoot := filepath.Join(tmp, "agents")
	wrapperDir := filepath.Join(agentsRoot, "a1", "wrapper")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wrapperDir, "init", "--quiet", "-b", "main")
	writeTestFile(t, filepath.Join(wrapperDir, "README.md"), "init\n")
	runTestGit(t, wrapperDir, "add", "README.md")
	runTestGit(t, wrapperDir, "commit", "--quiet", "-m", "initial")

	InstallCommitGuard(wrapperDir, "main", agentsRoot, "wrapper")
	hookPath := filepath.Join(wrapperDir, ".git", "hooks", "pre-commit")
	content, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("hook missing: %v", err)
	}
	if !strings.Contains(string(content), CommitGuardMarker) {
		t.Errorf("hook missing marker: %s", content)
	}

	// Refused on default branch (main).
	writeTestFile(t, filepath.Join(wrapperDir, "a.txt"), "1\n")
	runTestGit(t, wrapperDir, "add", "a.txt")
	code, out := commitWithHooks(wrapperDir, "on main")
	if code == 0 {
		t.Fatal("expected commit on main to be refused")
	}
	if !strings.Contains(out, "commits on main are refused") || !strings.Contains(out, "git switch") {
		t.Errorf("unexpected main refusal message: %q", out)
	}

	// Refused on detached HEAD.
	runTestGit(t, wrapperDir, "checkout", "--quiet", "--detach", "HEAD")
	code, out = commitWithHooks(wrapperDir, "detached")
	if code == 0 {
		t.Fatal("expected commit on detached HEAD to be refused")
	}
	if !strings.Contains(out, "on a detached HEAD") {
		t.Errorf("unexpected detached refusal message: %q", out)
	}

	// Allowed on feature branch.
	runTestGit(t, wrapperDir, "checkout", "--quiet", "-b", "ticket/qits-99")
	code, out = commitWithHooks(wrapperDir, "on ticket branch")
	if code != 0 {
		t.Fatalf("expected commit on feature branch to succeed, got %d: %s", code, out)
	}

	// Submodule hint uses wrapper's current branch name.
	subDir := filepath.Join(agentsRoot, "a1", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, subDir, "init", "--quiet", "-b", "main")
	writeTestFile(t, filepath.Join(subDir, "s.txt"), "s\n")
	runTestGit(t, subDir, "add", "s.txt")
	InstallCommitGuard(subDir, "main", agentsRoot, "wrapper")
	code, out = commitWithHooks(subDir, "sub on main")
	if code == 0 {
		t.Fatal("expected submodule commit on main to be refused")
	}
	if !strings.Contains(out, "git switch -c ticket/qits-99-<name>") {
		t.Errorf("expected submodule branch hint using wrapper branch, got: %q", out)
	}
}
