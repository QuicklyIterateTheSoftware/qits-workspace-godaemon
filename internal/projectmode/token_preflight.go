package projectmode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

const (
	// TokenRefreshMargin counts a claude.ai token within this duration of expiry as stale.
	TokenRefreshMargin = 5 * time.Minute
	// TokenRefreshTimeout bounds the claude refresh preflight call.
	TokenRefreshTimeout = 90 * time.Second
)

// TokenOutcome reports what ClaudeTokenPreflight.EnsureFresh did.
type TokenOutcome string

const (
	// TokenFresh indicates the token was fresh and no command ran.
	TokenFresh TokenOutcome = "FRESH"
	// TokenRefreshed indicates the preflight ran and the token is fresh afterwards.
	TokenRefreshed TokenOutcome = "REFRESHED"
	// TokenFailed indicates the token remained stale (or unreadable) after the preflight.
	TokenFailed TokenOutcome = "FAILED"
)

// TokenExecResult is the outcome of running the refresh preflight command.
type TokenExecResult struct {
	ExitCode int
	TimedOut bool
	Err      error
}

// TokenRunner executes the preflight command with the given cwd, env overlay, and timeout.
type TokenRunner func(ctx context.Context, argv []string, cwd string, env map[string]string, timeout time.Duration) TokenExecResult

// tokenPreflightCommand intentionally avoids --bare because --bare never reads OAuth credentials.
var tokenPreflightCommand = []string{
	"claude",
	"-p",
	"--model",
	"haiku",
	"--max-turns",
	"1",
	"--tools",
	"",
	"--strict-mcp-config",
	"--no-session-persistence",
	"ok",
}

// TokenPreflightCommand returns a copy of the command used to refresh the claude.ai OAuth token.
func TokenPreflightCommand() []string {
	out := make([]string, len(tokenPreflightCommand))
	copy(out, tokenPreflightCommand)
	return out
}

// ClaudeTokenPreflight refreshes the claude.ai OAuth access token on the shared credential volume
// before launching Remote Control, because Remote Control connects at startup without retrying.
// Token values are never logged.
type ClaudeTokenPreflight struct {
	readCredentials func() (string, bool)
	run             TokenRunner
	cwd             string
	env             map[string]string
	now             func() time.Time
	logger          *slog.Logger
}

// NewClaudeTokenPreflight constructs a ClaudeTokenPreflight with injectable seams for testing.
func NewClaudeTokenPreflight(
	readCredentials func() (string, bool),
	run TokenRunner,
	cwd string,
	env map[string]string,
	now func() time.Time,
	logger *slog.Logger,
) *ClaudeTokenPreflight {
	if readCredentials == nil {
		readCredentials = func() (string, bool) { return "", false }
	}
	if run == nil {
		run = defaultTokenRunner
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	envCopy := make(map[string]string, len(env))
	for k, v := range env {
		envCopy[k] = v
	}
	return &ClaudeTokenPreflight{
		readCredentials: readCredentials,
		run:             run,
		cwd:             cwd,
		env:             envCopy,
		now:             now,
		logger:          logger,
	}
}

// DefaultClaudeTokenPreflight builds the production preflight reading
// $CLAUDE_CONFIG_DIR/.credentials.json (else <claudeMount>/.claude/.credentials.json).
func DefaultClaudeTokenPreflight(claudeMount, claudeConfigDir, cwd string, logger *slog.Logger) *ClaudeTokenPreflight {
	file := ClaudeCredentialsFile(claudeMount, claudeConfigDir)
	env := map[string]string{}
	if strings.TrimSpace(claudeMount) != "" {
		env["HOME"] = claudeMount
	}
	return NewClaudeTokenPreflight(
		func() (string, bool) {
			data, err := os.ReadFile(file)
			if err != nil {
				return "", false
			}
			return string(data), true
		},
		defaultTokenRunner,
		cwd,
		env,
		time.Now,
		logger,
	)
}

// ClaudeCredentialsFile returns $CLAUDE_CONFIG_DIR/.credentials.json, else
// <claudeMount>/.claude/.credentials.json, else $HOME/.claude/.credentials.json.
func ClaudeCredentialsFile(claudeMount, claudeConfigDir string) string {
	if strings.TrimSpace(claudeConfigDir) != "" {
		return filepath.Join(claudeConfigDir, ".credentials.json")
	}
	home := strings.TrimSpace(claudeMount)
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	return filepath.Join(home, ".claude", ".credentials.json")
}

// ClaudeTokenExpiresAt parses claudeAiOauth.expiresAt (epoch ms) from .credentials.json content.
func ClaudeTokenExpiresAt(content string) (int64, bool) {
	if strings.TrimSpace(content) == "" {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewBufferString(content))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || root == nil {
		return 0, false
	}
	oauth, ok := root["claudeAiOauth"].(map[string]any)
	if !ok || oauth == nil {
		return 0, false
	}
	num, ok := oauth["expiresAt"].(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := num.Int64(); err == nil {
		return i, true
	}
	f, err := num.Float64()
	if err != nil {
		return 0, false
	}
	return int64(f), true
}

// ClaudeTokenNeedsRefresh reports whether content has a missing, unreadable, expired, or
// within-5-minutes-of-expiry OAuth token relative to nowMs.
func ClaudeTokenNeedsRefresh(content string, hasContent bool, nowMs int64) bool {
	if !hasContent {
		return true
	}
	expiry, ok := ClaudeTokenExpiresAt(content)
	if !ok {
		return true
	}
	return expiry-nowMs <= TokenRefreshMargin.Milliseconds()
}

// EnsureFresh runs the claude preflight command when the token is stale. Never panics.
func (p *ClaudeTokenPreflight) EnsureFresh(ctx context.Context) (outcome TokenOutcome) {
	defer func() {
		if r := recover(); r != nil {
			p.logger.Warn("the claude.ai token preflight panicked; launching anyway",
				"reason", daemonlog.Panicked, "panic", daemonlog.Panic(r))
			outcome = TokenFailed
		}
	}()

	content, ok := p.readCredentials()
	if !ClaudeTokenNeedsRefresh(content, ok, p.now().UnixMilli()) {
		return TokenFresh
	}

	result := p.run(ctx, TokenPreflightCommand(), p.cwd, p.env, TokenRefreshTimeout)
	var detail string
	switch {
	case result.Err != nil:
		detail = fmt.Sprintf("did not run: %T", result.Err)
	case result.TimedOut:
		detail = fmt.Sprintf("timed out after %d s", int(TokenRefreshTimeout.Seconds()))
	default:
		detail = fmt.Sprintf("exit %d", result.ExitCode)
	}

	after, afterOK := p.readCredentials()
	if !ClaudeTokenNeedsRefresh(after, afterOK, p.now().UnixMilli()) {
		expiry, _ := ClaudeTokenExpiresAt(after)
		p.logger.Info("refreshed the claude.ai token before launch",
			"validUntil", time.UnixMilli(expiry).UTC().Format(time.RFC3339))
		return TokenRefreshed
	}

	p.logger.Warn("the claude.ai token is still stale after the refresh preflight;"+
		" launching anyway — Remote Control may need /remote-control once the model has refreshed it",
		"reason", daemonlog.CredentialStale, "detail", detail)
	return TokenFailed
}

func defaultTokenRunner(ctx context.Context, argv []string, cwd string, env map[string]string, timeout time.Duration) TokenExecResult {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	// Scrub all daemon secrets (including QITS_TOKEN) to mirror Java DaemonSecrets.processes.
	cmd.Env = secrets.ChildEnv(os.Environ(), env, true)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	err := cmd.Run()
	if err == nil {
		return TokenExecResult{ExitCode: 0}
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return TokenExecResult{TimedOut: true}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return TokenExecResult{ExitCode: exitErr.ExitCode()}
	}
	return TokenExecResult{Err: err}
}
