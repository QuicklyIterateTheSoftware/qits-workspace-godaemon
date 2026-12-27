package workspacemode

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

// Each case plants plantedSecret where a line of the daemon's log could take it up (qits-5124). The
// export gets the lines here without the log's redaction, so that its list alone must hold.
const (
	plantedSecret = "hunter2-fake"
	plantedPath   = "planted-path"
)

func TestTheLogHoldsNoPlantedSecret(t *testing.T) {
	const badKey = "url.https://user:" + plantedSecret + "@host/x." + plantedSecret + "/.insteadOf"
	badURL := "http://user:" + plantedSecret + "@127.0.0.1:1/git"
	origins := func(t *testing.T, logger *slog.Logger) (*AgentWorktrees, *OriginSync, string) {
		_, _, _, base, agentsRoot := covOSInitOriginAndBase(t)
		wt := NewAgentWorktrees(base, agentsRoot, "wrapper")
		wt.SetLogger(logger)
		return wt, NewOriginSync(OriginSyncConfig{Worktrees: wt, AutoPush: true, MaxAttempts: 1, Logger: logger,
			AgentEnvironment: func(string) (map[string]string, bool) {
				return map[string]string{AgentCredentialEnv: "x"}, true
			}}), base
	}
	configs := func(t *testing.T, logger *slog.Logger, gitBase string) *AgentConfigCheckout {
		c := NewAgentConfigCheckout(t.TempDir(), gitBase, nil)
		c.SetLogger(logger)
		return c
	}

	for name, c := range map[string]struct {
		run  func(t *testing.T, logger *slog.Logger)
		want []string
	}{
		"config keys, fetch and worktree": {func(t *testing.T, logger *slog.Logger) {
			wt, sync, base := origins(t, logger)
			covOSCommitFile(t, base, "new.txt", "new", "not on origin")
			mustGit(t, base, "config", badKey, "https://other/")
			sync.FetchAll()
			_ = wt.addWrapper(filepath.Join(t.TempDir(), "w"), "ticket/t-1", wt.Repositories()[0])
			wt.refreshOrigin(wt.Repositories()[0], wt.Base(), "", time.Time{})
			sync.pushIfNew(sync.repoTarget(wt.Repositories()[0]), "agent-1", "ticket/t-1", "HEAD")
		}, []string{"url.*.insteadof", "git_config_tampered", "not pushing", "not fetching branch", "not fetching repo"}},
		"config keys, agent config": {func(t *testing.T, logger *slog.Logger) {
			root := t.TempDir()
			mustGit(t, root, "init", "--bare", "-b", "main", "p/r")
			c := configs(t, logger, root)
			config := AgentConfig{RepositoryPath: "p/r"}
			c.Ensure("agent-1", "work", config, nil, "")
			tree := c.treeDir("agent-1")
			if err := os.WriteFile(filepath.Join(tree, "settings.json"), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
			mustGit(t, c.gitDir("agent-1"), "config", badKey, "https://other/")
			c.Sync("agent-1")
		}, []string{"url.*.insteadof", "refusing to push"}},
		"git output, clone": {func(t *testing.T, logger *slog.Logger) {
			configs(t, logger, badURL).Ensure("agent-1", "work", AgentConfig{RepositoryPath: "p/r"}, nil, "")
		}, []string{"127.0.0.1", "git_failed"}},
		"git output, fetch": {func(t *testing.T, logger *slog.Logger) {
			wt, sync, base := origins(t, logger)
			mustGit(t, base, "remote", "set-url", "origin", badURL)
			wt.Refresh()
			sync.FetchAll()
		}, []string{"fetch failed", "127.0.0.1"}},
		"git output, push": {func(t *testing.T, logger *slog.Logger) {
			wt, sync, base := origins(t, logger)
			covOSCommitFile(t, base, "new.txt", "new", "not on origin")
			mustGit(t, base, "remote", "set-url", "origin", badURL)
			sync.pushIfNew(sync.repoTarget(wt.Repositories()[0]), "agent-1", "ticket/t-1", "HEAD")
		}, []string{"push", "127.0.0.1"}},
		"transcript path": {func(t *testing.T, logger *slog.Logger) {
			root := t.TempDir()
			ts := NewTranscriptShipper(nil, nil, []string{root})
			ts.SetLogger(logger)
			for _, name := range []string{"a", plantedPath} {
				ts.Observe(AgentActivity{SessionID: S("0b9d3c1e-7a52-4c1b-9f0e-2d8f6a1b3c4d"), TranscriptPath: S(filepath.Join(root, name+".jsonl"))})
			}
		}, []string{"transcript moved", plantedPath}},
		"git output, commit guard": {func(t *testing.T, logger *slog.Logger) {
			before := slog.Default()
			defer slog.SetDefault(before)
			slog.SetDefault(logger)
			t.Setenv("PATH", covOSFakeGitDir(t, "echo fatal: "+badURL+" >&2; exit 128"))
			InstallCommitGuard(t.TempDir(), "main", "/a", "w")
		}, []string{"no commit guard", "127.0.0.1"}},
		"repository list": {func(t *testing.T, logger *slog.Logger) {
			wt, _, _ := origins(t, logger)
			t.Setenv("PATH", covOSFakeGitDir(t, "echo fatal: "+badURL+" >&2; exit 128"))
			wt.Refresh()
			wt.Repositories()
		}, []string{"not every repository could be read", "127.0.0.1"}},
		"plugin output": {func(t *testing.T, logger *slog.Logger) {
			tree := t.TempDir()
			settings := `{"enabledPlugins":{"p` + AgentMarketplaceSuffix + `":true}}`
			if err := os.WriteFile(filepath.Join(tree, "settings.json"), []byte(settings), 0o644); err != nil {
				t.Fatal(err)
			}
			r := &AgentRuntime{logger: logger, plugins: failingPlugins{errors.New("cloning " + badURL + strings.Repeat(" noise", 1<<12))}}
			r.installEnabledPlugins("agent-1", apigen.AgentTypeClaude, tree)
		}, []string{"could not install plugin", "127.0.0.1", "[...]"}},
		"panic, activity listener": {func(t *testing.T, logger *slog.Logger) {
			(&HookWebhook{logger: logger, onActivity: func(string, string) { panic(plantedSecret) }}).forward("cmd-1", "IDLE")
		}, []string{"listener panicked"}},
		"panic, sync cycle": {func(t *testing.T, logger *slog.Logger) {
			_, sync, _ := origins(t, logger)
			sync.guarded("push", func() { panic(errors.New(plantedSecret)) })
		}, []string{"cycle panicked", "*errors.errorString"}},
		"API": {func(t *testing.T, logger *slog.Logger) {
			NewWorkspaceAPI(logger).failed(httptest.NewRequest("GET", "/x?token="+plantedSecret, nil), errors.New(badURL))
		}, []string{"API failed", "127.0.0.1"}},
		"config file": {func(t *testing.T, logger *slog.Logger) {
			file := filepath.Join(t.TempDir(), "repository.yml")
			if err := os.WriteFile(file, []byte("version: 1\nagent: *"+plantedSecret+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			holder := NewConfigHolder(func() ConfigState { return ReadConfigFile(file) })
			holder.SetLogger(logger)
			if w := holder.Reload().Warning; w == nil || !strings.Contains(*w, plantedSecret) {
				t.Fatalf("the host is told %v", w)
			}
		}, []string{"config_invalid"}},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			redacted := daemonlog.New(&logs, nil)
			observability := receiver.New(t, nil)
			export, _, stop := telemetry.Start(telemetry.Config{Domain: receiver.Domain, Stdout: redacted,
				Token: func() string { return receiver.Token }})
			c.run(t, slog.New(slog.NewMultiHandler(redacted.Handler(), export)))
			stop()
			observability.Without(plantedSecret, plantedPath, "127.0.0.1", "insteadOf", "insteadof")
			if strings.Contains(logs.String(), plantedSecret) {
				t.Errorf("the secret is in the log: %s", &logs)
			}
			for _, want := range c.want {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("no %q in the log: %s", want, &logs)
				}
			}
		})
	}
}

type failingPlugins struct{ err error }

func (p failingPlugins) Marketplace(apigen.AgentType) string { return codingagents.PluginMarketplace }
func (p failingPlugins) InstalledIDs(apigen.AgentType) (map[string]struct{}, error) {
	return nil, nil
}
func (p failingPlugins) Install(apigen.AgentType, string) error { return p.err }
