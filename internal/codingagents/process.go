package codingagents

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// ProcessResult is the outcome of a finished (or timed-out) subprocess invocation.
type ProcessResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
}

// Output returns Stdout and Stderr concatenated, matching Java's Result.output().
func (r ProcessResult) Output() string {
	return r.Stdout + r.Stderr
}

// ProcessRunner runs a one-off subprocess to completion with a hard timeout,
// capturing stdout and stderr separately.
type ProcessRunner interface {
	Exec(command []string, cwd string, env map[string]string, timeout time.Duration) (ProcessResult, error)
}

// LocalProcessExecutor is the production ProcessRunner backed by os/exec.
type LocalProcessExecutor struct{}

// NewLocalProcessExecutor creates a LocalProcessExecutor.
func NewLocalProcessExecutor() *LocalProcessExecutor {
	return &LocalProcessExecutor{}
}

// Exec runs command in cwd with env overlaid on os.Environ(), killing it if timeout elapses.
func (e *LocalProcessExecutor) Exec(
	command []string,
	cwd string,
	env map[string]string,
	timeout time.Duration,
) (ProcessResult, error) {
	if len(command) == 0 {
		return ProcessResult{}, errors.New("empty command")
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(env) > 0 {
		merged := make([]string, 0, len(os.Environ())+len(env))
		merged = append(merged, os.Environ()...)
		for k, v := range env {
			merged = append(merged, k+"="+v)
		}
		cmd.Env = merged
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		exitCode := -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		return ProcessResult{
			ExitCode: exitCode,
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			TimedOut: true,
		}, nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return ProcessResult{
				ExitCode: exitErr.ExitCode(),
				Stdout:   stdout.String(),
				Stderr:   stderr.String(),
				TimedOut: false,
			}, nil
		}
		// Only the program: its arguments can hold a prompt.
		return ProcessResult{}, fmt.Errorf("failed to start process %s: %w", command[0], err)
	}
	return ProcessResult{
		ExitCode: 0,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		TimedOut: false,
	}, nil
}
