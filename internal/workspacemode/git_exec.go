package workspacemode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// Git credential, identity, and safety constants mirroring Java's GitExec.
var (
	// GitSecrets lists environment variable names stripped from every git process.
	// Any variable whose upper-cased name contains "SECRET" or "PASSWORD" is also stripped.
	GitSecrets = []string{
		"QITS_TOKEN",
		"QITS_WORKSPACE_DAEMON_TOKEN",
		"QITS_WORKSPACE_DAEMON_API_TOKEN",
		"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION",
	}

	// GitCredentials lists the environment names allowed into a credentialed network git call.
	GitCredentials = []string{"QITS_TOKEN"}

	// GitIdentity lists the commit author/committer variables allowed into committing calls.
	GitIdentity = []string{
		"GIT_AUTHOR_NAME",
		"GIT_AUTHOR_EMAIL",
		"GIT_COMMITTER_NAME",
		"GIT_COMMITTER_EMAIL",
	}

	gitSafetyArgs = []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}

	// GitMaxOutputBytes caps captured stdout and stderr per git call (0 disables the cap).
	// Draining continues past the cap so git never blocks on a full pipe.
	GitMaxOutputBytes atomic.Int64
)

func init() {
	GitMaxOutputBytes.Store(DefaultGitMaxOutputBytes)
}

const (
	// DefaultGitExecTimeout is the wall-clock deadline for git commands that do not specify one.
	DefaultGitExecTimeout = 300 * time.Second
	// GitTimedOutExit is the exit code returned when a git command exceeds its deadline.
	GitTimedOutExit = -1
	// DefaultGitMaxOutputBytes is the default per-stream capture cap (16 MiB).
	DefaultGitMaxOutputBytes int64 = 16 << 20
)

// GitOut is the result of a single git invocation with stdout and stderr kept separate.
type GitOut struct {
	Exit   int
	Stdout string
	Stderr string
}

// OK reports whether the git command exited with status 0.
func (o GitOut) OK() bool { return o.Exit == 0 }

// TimedOut reports whether the command was killed at its deadline.
func (o GitOut) TimedOut() bool { return o.Exit == GitTimedOutExit }

// gitReason is the log's code for a git command that failed.
func gitReason(o GitOut) daemonlog.Reason {
	if o.TimedOut() {
		return daemonlog.Timeout
	}
	return daemonlog.GitFailed
}

// Line returns Stdout trimmed of surrounding whitespace.
func (o GitOut) Line() string { return strings.TrimSpace(o.Stdout) }

// Message joins Stdout and Stderr on one line for logging or error reporting.
func (o GitOut) Message() string {
	return strings.ReplaceAll(strings.TrimSpace(o.Stdout+" "+o.Stderr), "\n", " ")
}

// IsSecretEnv reports whether name identifies a secret that must be scrubbed from git processes.
func IsSecretEnv(name string) bool {
	upper := strings.ToUpper(name)
	return slices.Contains(GitSecrets, name) ||
		strings.Contains(upper, "SECRET") ||
		strings.Contains(upper, "PASSWORD")
}

// OnlyEnv returns a copy of env restricted to non-blank values under names.
func OnlyEnv(env map[string]string, names []string) map[string]string {
	out := map[string]string{}
	for _, name := range names {
		if env == nil {
			continue
		}
		if v := env[name]; strings.TrimSpace(v) != "" {
			out[name] = v
		}
	}
	return out
}

// WorkspaceCredential reads the workspace's git credential from the current process environment.
func WorkspaceCredential() map[string]string {
	cred := map[string]string{}
	for _, name := range GitCredentials {
		if v := os.Getenv(name); strings.TrimSpace(v) != "" {
			cred[name] = v
		}
	}
	return cred
}

// GitEnvironment computes the child environment for git: inherited minus secrets, plus overlay,
// preserving GIT_CONFIG_GLOBAL when present (defaulting to /dev/null otherwise) and forcing
// GIT_TERMINAL_PROMPT=0.
func GitEnvironment(inherited, overlay map[string]string) map[string]string {
	env := make(map[string]string, len(inherited)+len(overlay)+2)
	for k, v := range inherited {
		if !IsSecretEnv(k) {
			env[k] = v
		}
	}
	for k, v := range overlay {
		env[k] = v
	}
	if _, ok := env["GIT_CONFIG_GLOBAL"]; !ok {
		env["GIT_CONFIG_GLOBAL"] = "/dev/null"
	}
	env["GIT_TERMINAL_PROMPT"] = "0"
	return env
}

// Git runs a local git command in dir with no credentials.
func Git(dir string, args ...string) GitOut {
	return GitRun(dir, nil, DefaultGitExecTimeout, args...)
}

// GitCommitting runs a local git command carrying only GitIdentity keys from identity.
func GitCommitting(dir string, identity map[string]string, args ...string) GitOut {
	return GitRun(dir, OnlyEnv(identity, GitIdentity), DefaultGitExecTimeout, args...)
}

// GitNetwork runs a git command talking to the git host with only GitCredentials keys from credential.
func GitNetwork(dir string, credential map[string]string, args ...string) GitOut {
	return GitNetworkTimeout(dir, credential, DefaultGitExecTimeout, args...)
}

// GitNetworkTimeout is GitNetwork with an explicit wall-clock deadline.
func GitNetworkTimeout(dir string, credential map[string]string, timeout time.Duration, args ...string) GitOut {
	env := OnlyEnv(credential, GitCredentials)
	env["GIT_HTTP_LOW_SPEED_LIMIT"] = strconv.Itoa(int(LowSpeedLimitBytesPerSecond.Load()))
	env["GIT_HTTP_LOW_SPEED_TIME"] = strconv.Itoa(int(LowSpeedTimeSeconds.Load()))
	return GitRun(dir, env, timeout, args...)
}

// GitRun executes git with hooks and fsmonitor disabled, scrubbed environment, overlay env,
// process-group kill on timeout, and per-stream output capping.
func GitRun(dir string, overlay map[string]string, timeout time.Duration, args ...string) GitOut {
	return GitRunWithLimit(dir, overlay, timeout, GitMaxOutputBytes.Load(), args...)
}

// GitRunWithLimit is GitRun with an explicit per-stream capture cap in bytes (0 disables the cap).
func GitRunWithLimit(dir string, overlay map[string]string, timeout time.Duration, maxBytes int64, args ...string) GitOut {
	argv := make([]string, 0, len(gitSafetyArgs)+len(args))
	argv = append(argv, gitSafetyArgs...)
	argv = append(argv, args...)

	cmd := exec.Command("git", argv...)
	if dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			cmd.Dir = dir
		}
	}
	inherited := envSliceToMap(os.Environ())
	cmd.Env = envMapToSlice(GitEnvironment(inherited, overlay))
	if devNull, err := os.Open(os.DevNull); err == nil {
		defer devNull.Close()
		cmd.Stdin = devNull
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	const drainGrace = 5 * time.Second
	stdoutBuf := &cappedBuffer{limit: maxBytes}
	stderrBuf := &cappedBuffer{limit: maxBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	cmd.WaitDelay = drainGrace
	if err := cmd.Start(); err != nil {
		return GitOut{Exit: 127, Stderr: err.Error()}
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	if timeout <= 0 {
		timeout = DefaultGitExecTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-waitCh:
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return GitOut{Exit: exitErr.ExitCode(), Stdout: stdoutBuf.String(), Stderr: stderrBuf.String()}
			}
			return GitOut{Exit: 127, Stdout: stdoutBuf.String(), Stderr: err.Error()}
		}
		return GitOut{Exit: 0, Stdout: stdoutBuf.String(), Stderr: stderrBuf.String()}
	case <-timer.C:
		killProcessGroup(cmd.Process)
		<-waitCh
		stderr := strings.TrimSpace(fmt.Sprintf("timed out after %ds %s", int64(timeout.Seconds()), stderrBuf.String()))
		return GitOut{Exit: GitTimedOutExit, Stdout: stdoutBuf.String(), Stderr: stderr}
	}
}

// GitRunContext runs a git command bound to ctx.
func GitRunContext(ctx context.Context, dir string, overlay map[string]string, args ...string) GitOut {
	timeout := DefaultGitExecTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
		if timeout <= 0 {
			return GitOut{Exit: GitTimedOutExit, Stderr: "timed out after 0s"}
		}
	}
	return GitRun(dir, overlay, timeout, args...)
}

func killProcessGroup(proc *os.Process) {
	if proc == nil {
		return
	}
	_ = syscall.Kill(-proc.Pid, syscall.SIGKILL)
	_ = proc.Kill()
}

type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int64
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limit <= 0 {
		_, _ = c.buf.Write(p)
		return n, nil
	}
	rem := c.limit - int64(c.buf.Len())
	if rem <= 0 {
		return n, nil
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	_, _ = c.buf.Write(p)
	return n, nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func envSliceToMap(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, entry := range environ {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func envMapToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}
