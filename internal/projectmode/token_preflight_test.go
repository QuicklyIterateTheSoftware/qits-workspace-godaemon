package projectmode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func credsJSON(expiresAtMs int64, accessToken string) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, accessToken, expiresAtMs)
}

func TestClaudeTokenPreflightHelpers(t *testing.T) {
	cmd := TokenPreflightCommand()
	if slices.Contains(cmd, "--bare") {
		t.Fatalf("preflight command must not pass --bare: %v", cmd)
	}
	if cmd[0] != "claude" || !slices.Contains(cmd, "--no-session-persistence") {
		t.Fatalf("unexpected preflight command: %v", cmd)
	}

	if got := ClaudeCredentialsFile("/claude-home", "/custom/cfg"); got != filepath.Join("/custom/cfg", ".credentials.json") {
		t.Fatalf("ClaudeCredentialsFile with config dir = %q", got)
	}
	if got := ClaudeCredentialsFile("/claude-home", ""); got != filepath.Join("/claude-home", ".claude", ".credentials.json") {
		t.Fatalf("ClaudeCredentialsFile with mount = %q", got)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	if !ClaudeTokenNeedsRefresh("", false, now) {
		t.Fatal("missing file must need refresh")
	}
	if !ClaudeTokenNeedsRefresh("{bad json", true, now) {
		t.Fatal("invalid json must need refresh")
	}
	if !ClaudeTokenNeedsRefresh(`{"claudeAiOauth":{}}`, true, now) {
		t.Fatal("missing expiresAt must need refresh")
	}
	if !ClaudeTokenNeedsRefresh(credsJSON(now+int64(TokenRefreshMargin/time.Millisecond), "secret"), true, now) {
		t.Fatal("token at exact 5-minute margin must need refresh")
	}
	if ClaudeTokenNeedsRefresh(credsJSON(now+int64(TokenRefreshMargin/time.Millisecond)+1, "secret"), true, now) {
		t.Fatal("token past 5-minute margin must be fresh")
	}
}

func TestClaudeTokenPreflightEnsureFreshOutcomes(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	const secretToken = "sk-ant-oat01-super-secret-value"

	// Fresh: runner is never called.
	ran := false
	pf := NewClaudeTokenPreflight(
		func() (string, bool) { return credsJSON(nowMs+10*60*1000, secretToken), true },
		func(context.Context, []string, string, map[string]string, time.Duration) TokenExecResult {
			ran = true
			return TokenExecResult{}
		},
		"/workspace",
		map[string]string{"HOME": "/claude-home"},
		func() time.Time { return now },
		nil,
	)
	if got := pf.EnsureFresh(context.Background()); got != TokenFresh || ran {
		t.Fatalf("expected FRESH without running, got %s ran=%v", got, ran)
	}

	// Stale -> refreshed after running claude.
	reads := 0
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	pf = NewClaudeTokenPreflight(
		func() (string, bool) {
			reads++
			if reads == 1 {
				return credsJSON(nowMs+60*1000, secretToken), true
			}
			return credsJSON(nowMs+60*60*1000, secretToken), true
		},
		func(_ context.Context, argv []string, cwd string, env map[string]string, timeout time.Duration) TokenExecResult {
			if slices.Contains(argv, "--bare") || cwd != "/workspace" || env["HOME"] != "/claude-home" || timeout != TokenRefreshTimeout {
				t.Errorf("unexpected runner args: argv=%v cwd=%q env=%v timeout=%v", argv, cwd, env, timeout)
			}
			return TokenExecResult{ExitCode: 0}
		},
		"/workspace",
		map[string]string{"HOME": "/claude-home"},
		func() time.Time { return now },
		logger,
	)
	if got := pf.EnsureFresh(context.Background()); got != TokenRefreshed {
		t.Fatalf("expected REFRESHED, got %s", got)
	}
	if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "level=INFO") || strings.Contains(logs.String(), secretToken) {
		t.Fatalf("unexpected logs (must not leak token): %s", &logs)
	}

	// Stale -> runner error / timeout / non-zero all yield FAILED without leaking token.
	for name, res := range map[string]TokenExecResult{
		"exit1":   {ExitCode: 1},
		"timeout": {TimedOut: true},
		"err":     {Err: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			logs.Reset()
			pf := NewClaudeTokenPreflight(
				func() (string, bool) { return credsJSON(nowMs-1000, secretToken), true },
				func(context.Context, []string, string, map[string]string, time.Duration) TokenExecResult {
					return res
				},
				"/workspace",
				nil,
				func() time.Time { return now },
				logger,
			)
			if got := pf.EnsureFresh(context.Background()); got != TokenFailed {
				t.Fatalf("expected FAILED, got %s", got)
			}
			if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "level=WARN") || strings.Contains(logs.String(), secretToken) {
				t.Fatalf("unexpected logs: %s", &logs)
			}
		})
	}
}

func TestClaudeTokenPreflightDefaultAndRunner(t *testing.T) {
	dir := t.TempDir()
	// DefaultClaudeTokenPreflight reads from configDir; missing file returns stale.
	def := DefaultClaudeTokenPreflight(dir, dir, dir, nil)
	if def == nil {
		t.Fatal("expected non-nil default preflight")
	}
	if got := ClaudeCredentialsFile("", ""); !strings.HasSuffix(got, filepath.Join(".claude", ".credentials.json")) {
		t.Fatalf("unexpected default creds file: %q", got)
	}
	// Float / invalid expiresAt handling.
	if _, ok := ClaudeTokenExpiresAt(""); ok {
		t.Fatal("empty content must fail")
	}
	if _, ok := ClaudeTokenExpiresAt(`{}`); ok {
		t.Fatal("missing oauth must fail")
	}
	if got, ok := ClaudeTokenExpiresAt(`{"claudeAiOauth":{"expiresAt":1700000000000.5}}`); !ok || got != 1700000000000 {
		t.Fatalf("unexpected float expiresAt: %d (%v)", got, ok)
	}
	// Panic inside readCredentials is recovered and returns TokenFailed.
	var logged bytes.Buffer
	panicPF := NewClaudeTokenPreflight(
		func() (string, bool) { panic("boom") },
		nil,
		dir,
		nil,
		nil,
		slog.New(slog.NewTextHandler(&logged, nil)),
	)
	if got := panicPF.EnsureFresh(context.Background()); got != TokenFailed || !strings.Contains(logged.String(), "level=WARN") {
		t.Fatalf("expected recovered TokenFailed, got %s (%s)", got, &logged)
	}
	// defaultTokenRunner covers success, exit code, timeout, and exec error.
	if res := defaultTokenRunner(context.Background(), []string{"true"}, dir, map[string]string{"A": "1"}, time.Second); res.ExitCode != 0 || res.Err != nil || res.TimedOut {
		t.Fatalf("expected exit 0, got %+v", res)
	}
	if res := defaultTokenRunner(context.Background(), []string{"sh", "-c", "exit 3"}, dir, nil, time.Second); res.ExitCode != 3 {
		t.Fatalf("expected exit 3, got %+v", res)
	}
	if res := defaultTokenRunner(context.Background(), []string{"sleep", "5"}, dir, nil, 30*time.Millisecond); !res.TimedOut {
		t.Fatalf("expected timeout, got %+v", res)
	}
	if res := defaultTokenRunner(nil, []string{"/no/such/binary-xyz"}, dir, nil, time.Second); res.Err == nil {
		t.Fatalf("expected exec error, got %+v", res)
	}
}
