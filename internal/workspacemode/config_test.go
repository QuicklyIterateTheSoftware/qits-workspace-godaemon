package workspacemode

import (
	"testing"
	"time"
)

func TestLoadConfigDefaults(t *testing.T) {
	cfg := LoadConfig(func(string) string { return "" })
	if cfg.HeartbeatIntervalMS != 20000 {
		t.Errorf("HeartbeatIntervalMS = %d, want 20000", cfg.HeartbeatIntervalMS)
	}
	if cfg.TranscriptShipPollMS != 3000 {
		t.Errorf("TranscriptShipPollMS = %d, want 3000", cfg.TranscriptShipPollMS)
	}
	if cfg.ReconnectMaxBackoffMS != 30000 {
		t.Errorf("ReconnectMaxBackoffMS = %d, want 30000", cfg.ReconnectMaxBackoffMS)
	}
	if cfg.TermGraceMS != 5000 {
		t.Errorf("TermGraceMS = %d, want 5000", cfg.TermGraceMS)
	}
	if cfg.HooksPort != 13337 {
		t.Errorf("HooksPort = %d, want 13337", cfg.HooksPort)
	}
	if cfg.BackgroundShellGrace != 25*time.Minute {
		t.Errorf("BackgroundShellGrace = %v, want 25m", cfg.BackgroundShellGrace)
	}
	if cfg.BackgroundWorkGrace != 60*time.Minute {
		t.Errorf("BackgroundWorkGrace = %v, want 60m", cfg.BackgroundWorkGrace)
	}
	if cfg.AgentReadyTimeout != 60*time.Second {
		t.Errorf("AgentReadyTimeout = %v, want 60s", cfg.AgentReadyTimeout)
	}
	if cfg.ClaudeMount != "/claude-home" {
		t.Errorf("ClaudeMount = %q, want /claude-home", cfg.ClaudeMount)
	}
	if !cfg.AgentActivityTrackingEnabled {
		t.Error("AgentActivityTrackingEnabled should default true")
	}
	if cfg.TranscriptTailPollMS != 500 {
		t.Errorf("TranscriptTailPollMS = %d, want 500", cfg.TranscriptTailPollMS)
	}
	if cfg.APIPort != 13338 {
		t.Errorf("APIPort = %d, want 13338", cfg.APIPort)
	}
	if cfg.APIBindAddress != "127.0.0.1" {
		t.Errorf("APIBindAddress = %q, want 127.0.0.1", cfg.APIBindAddress)
	}
	if !cfg.AutoPushEnabled {
		t.Error("AutoPushEnabled should default true")
	}
	if cfg.AutoPushCoalesceMS != 500 || cfg.AutoPushPollMS != 10000 || cfg.BaseSyncIntervalMS != 60000 {
		t.Errorf("unexpected sync defaults: %+v", cfg)
	}
	if cfg.AutoPushMaxAttempts != 5 || cfg.AutoPushBackoffInitialMS != 500 || cfg.AutoPushBackoffMaxMS != 5000 {
		t.Errorf("unexpected retry defaults: %+v", cfg)
	}
}

func TestLoadConfigOverridesAndFallbacks(t *testing.T) {
	env := map[string]string{
		EnvURL:                          "ws://qits:8080/workspaces/daemon/ws-1",
		EnvQitsToken:                    "tok-from-qits-token",
		EnvWorkspaceID:                  "ws-1",
		EnvRepositoryID:                 "repo-1",
		EnvProjectID:                    "proj-1",
		EnvRepoName:                     "my-repo",
		EnvGitBaseURL:                   "http://githost:8080/git",
		EnvBuildVersion:                 "2026.1220.1",
		EnvBuildTime:                    "2026-12-20T12:00:00Z",
		EnvHeartbeatIntervalMS:          "15000",
		EnvTranscriptShipPollMS:         "0",
		EnvReconnectMaxBackoffMS:        "45000",
		EnvTermGraceMS:                  "9000",
		EnvHooksPort:                    "14447",
		EnvBackgroundShellGrace:         "PT10M",
		EnvBackgroundWorkGrace:          "2h",
		EnvAgentReadyTimeout:            "45",
		EnvClaudeMount:                  "/custom-claude",
		EnvWorkspaceImageVersion:        "img-1",
		EnvAgentDefaultType:             "kimi",
		EnvAgentActivityTrackingEnabled: "false",
		EnvAgentTranscriptTailPollMS:    "250",
		EnvRefinementModel:              "haiku",
		EnvPlatformMCPURL:               "http://mcp:8080/mcp",
		EnvDomain:                       "example.test",
		EnvEntityID:                     "qits-42",
		EnvEntityBlocked:                "true",
		EnvEntityTitle:                  "Do thing",
		EnvEntityStatus:                 "IMPLEMENTING",
		EnvAPIPort:                      "14448",
		EnvAPIBindAddress:               "127.0.0.2",
		EnvAPIBasePath:                  "/workspaces/container/ws-1/",
		EnvAPIToken:                     "api-tok",
		EnvAutoPushEnabled:              "false",
		EnvAutoPushCoalesceMS:           "100",
		EnvAutoPushPollMS:               "2000",
		EnvBaseSyncIntervalMS:           "0",
		EnvAutoPushMaxAttempts:          "3",
		EnvAutoPushBackoffInitialMS:     "200",
		EnvAutoPushBackoffMaxMS:         "1000",
		EnvAgentConfiguration:           `{"a":1}`,
		EnvAgentConfigurationPath:       "/tmp/qits/agent-configuration.json",
	}
	cfg := LoadConfig(func(k string) string { return env[k] })

	if cfg.Token != "tok-from-qits-token" {
		t.Errorf("Token = %q", cfg.Token)
	}
	if cfg.Domain != "example.test" {
		t.Errorf("Domain = %q", cfg.Domain)
	}
	if cfg.BackgroundShellGrace != 10*time.Minute {
		t.Errorf("BackgroundShellGrace = %v", cfg.BackgroundShellGrace)
	}
	if cfg.BackgroundWorkGrace != 2*time.Hour {
		t.Errorf("BackgroundWorkGrace = %v", cfg.BackgroundWorkGrace)
	}
	if cfg.AgentReadyTimeout != 45*time.Second {
		t.Errorf("AgentReadyTimeout = %v", cfg.AgentReadyTimeout)
	}
	if cfg.AgentActivityTrackingEnabled || cfg.AutoPushEnabled {
		t.Error("expected booleans overridden to false")
	}
	if cfg.ClaudeMount != "/custom-claude" || cfg.WorkspaceImageVersion != "img-1" || cfg.AgentDefaultType != "kimi" {
		t.Errorf("unexpected string overrides: %+v", cfg)
	}
	if cfg.TranscriptTailPollMS != 250 || cfg.RefinementModel != "haiku" || cfg.PlatformMCPURL != "http://mcp:8080/mcp" {
		t.Errorf("unexpected agent overrides: %+v", cfg)
	}
	if !cfg.EntityBlocked || cfg.EntityID != "qits-42" || cfg.EntityTitle != "Do thing" || cfg.EntityStatus != "IMPLEMENTING" {
		t.Errorf("unexpected entity overrides: %+v", cfg)
	}
	if err := cfg.ValidateAgentConfiguration(); err != nil {
		t.Errorf("ValidateAgentConfiguration unexpected error: %v", err)
	}

	pe := cfg.ProvisionEnv()
	if pe.WorkspaceID != "ws-1" || pe.RepoID != "repo-1" || pe.ProjectID != "proj-1" || pe.RepoName != "my-repo" || pe.GitBaseURL != "http://githost:8080/git" {
		t.Errorf("unexpected ProvisionEnv: %+v", pe)
	}

	env[EnvToken] = "override-token"
	env[EnvDomainOverride] = "override.test"
	cfg2 := LoadConfig(func(k string) string { return env[k] })
	if cfg2.Token != "override-token" || cfg2.Domain != "override.test" {
		t.Errorf("expected explicit daemon token/domain override: token=%q domain=%q", cfg2.Token, cfg2.Domain)
	}
}

func TestValidateAgentConfiguration(t *testing.T) {
	if err := (Config{}).ValidateAgentConfiguration(); err != nil {
		t.Errorf("empty config should pass: %v", err)
	}
	if err := (Config{AgentConfiguration: "{}"}).ValidateAgentConfiguration(); err == nil {
		t.Error("doc without path should fail")
	}
	if err := (Config{AgentConfigurationPath: "/tmp/x.json"}).ValidateAgentConfiguration(); err == nil {
		t.Error("path without doc should fail")
	}
	if err := (Config{AgentConfiguration: "{}", AgentConfigurationPath: "/tmp/x.json"}).ValidateAgentConfiguration(); err != nil {
		t.Errorf("both set should pass: %v", err)
	}
}

func TestLoadConfigInvalidNumbersAndDurationsFallback(t *testing.T) {
	env := map[string]string{
		EnvHooksPort:            "not-a-port",
		EnvHeartbeatIntervalMS:  "nope",
		EnvAutoPushEnabled:      "maybe",
		EnvBackgroundShellGrace: "invalid",
	}
	cfg := LoadConfig(func(k string) string { return env[k] })
	if cfg.HooksPort != DefaultHooksPort || cfg.HeartbeatIntervalMS != DefaultHeartbeatIntervalMS || !cfg.AutoPushEnabled || cfg.BackgroundShellGrace != DefaultBackgroundShellGrace {
		t.Errorf("expected defaults on invalid values: %+v", cfg)
	}
}
