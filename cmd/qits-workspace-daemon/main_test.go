package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

type fakeRuntime struct {
	runErr   error
	closeErr error
	closed   bool
}

func (f *fakeRuntime) Run(ctx context.Context) error { return f.runErr }
func (f *fakeRuntime) Close(ctx context.Context) error {
	f.closed = true
	return f.closeErr
}

func TestSelectMode(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"empty idle", map[string]string{}, ""},
		{"explicit project", map[string]string{"QITS_AGENT_DAEMON_MODE": "project", "QITS_WORKSPACE_DAEMON_URL": "wss://w"}, "project"},
		{"explicit projects plural", map[string]string{"QITS_AGENT_DAEMON_MODE": "projects"}, "project"},
		{"explicit workspace", map[string]string{"QITS_AGENT_DAEMON_MODE": "WORKSPACE", "QITS_PROJECTS_DAEMON_URL": "wss://p"}, "workspace"},
		{"explicit workspaces plural", map[string]string{"QITS_AGENT_DAEMON_MODE": "workspaces"}, "workspace"},
		{"auto project", map[string]string{"QITS_PROJECTS_DAEMON_URL": "wss://projects.qits.wohlben.eu/projects/daemon/p1"}, "project"},
		{"auto workspace", map[string]string{"QITS_WORKSPACE_DAEMON_URL": "wss://workspaces.qits.wohlben.eu/workspaces/daemon/1"}, "workspace"},
		{"project wins when both urls", map[string]string{"QITS_PROJECTS_DAEMON_URL": "wss://p", "QITS_WORKSPACE_DAEMON_URL": "wss://w"}, "project"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectMode(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("selectMode() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunRuntime(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	okRT := &fakeRuntime{}
	if code := runRuntime(context.Background(), okRT, modeProject, logger); code != 0 {
		t.Fatalf("expected code 0, got %d", code)
	}
	if !okRT.closed {
		t.Fatal("expected Close to be called")
	}

	errRT := &fakeRuntime{runErr: errors.New("boom")}
	if code := runRuntime(context.Background(), errRT, modeWorkspace, logger); code != 1 {
		t.Fatalf("expected code 1, got %d", code)
	}
}

func TestRun(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("idle with nil logger", func(t *testing.T) {
		prev := slog.Default()
		defer slog.SetDefault(prev)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		code := run(ctx, func(string) string { return "" }, nil)
		if code != 0 {
			t.Fatalf("expected code 0, got %d", code)
		}
	})

	t.Run("project mode idle url and warning", func(t *testing.T) {
		t.Setenv("QITS_PROJECTS_DAEMON_URL", "")
		t.Setenv("QITS_PROJECTS_DAEMON_HOOKS_PORT", "not-a-number")
		t.Setenv("QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION", "")
		t.Setenv("QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION_PATH", "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		env := map[string]string{envMode: modeProject}
		if code := run(ctx, func(k string) string { return env[k] }, logger); code != 0 {
			t.Fatalf("expected code 0, got %d", code)
		}
	})

	t.Run("project mode init error", func(t *testing.T) {
		t.Setenv("QITS_PROJECTS_DAEMON_URL", "")
		t.Setenv("QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION", "{invalid-json")
		t.Setenv("QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION_PATH", filepath.Join(t.TempDir(), "agent.json"))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		env := map[string]string{envMode: modeProject}
		if code := run(ctx, func(k string) string { return env[k] }, logger); code != 1 {
			t.Fatalf("expected code 1, got %d", code)
		}
	})

	t.Run("workspace mode idle url", func(t *testing.T) {
		t.Setenv("QITS_WORKSPACE_DAEMON_URL", "")
		t.Setenv("QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION", "")
		t.Setenv("QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH", "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		env := map[string]string{envMode: modeWorkspace}
		if code := run(ctx, func(k string) string { return env[k] }, logger); code != 0 {
			t.Fatalf("expected code 0, got %d", code)
		}
	})

	t.Run("workspace mode init error", func(t *testing.T) {
		t.Setenv("QITS_WORKSPACE_DAEMON_URL", "")
		t.Setenv("QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION", "{invalid-json")
		t.Setenv("QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH", filepath.Join(t.TempDir(), "agent.json"))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		env := map[string]string{envMode: modeWorkspace}
		if code := run(ctx, func(k string) string { return env[k] }, logger); code != 1 {
			t.Fatalf("expected code 1, got %d", code)
		}
	})
}
