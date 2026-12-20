package projectmode

import (
	"testing"
	"time"
)

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestParseConfigDefaults(t *testing.T) {
	cfg := ParseConfig(mapLookup(nil))

	if cfg.HeartbeatInterval != 20*time.Second {
		t.Fatalf("HeartbeatInterval = %v", cfg.HeartbeatInterval)
	}
	if cfg.ReconnectMaxBackoff != 30*time.Second {
		t.Fatalf("ReconnectMaxBackoff = %v", cfg.ReconnectMaxBackoff)
	}
	if cfg.TermGrace != 5*time.Second {
		t.Fatalf("TermGrace = %v", cfg.TermGrace)
	}
	if cfg.HooksPort != 13337 {
		t.Fatalf("HooksPort = %d", cfg.HooksPort)
	}
	if cfg.APIPort != 13338 {
		t.Fatalf("APIPort = %d", cfg.APIPort)
	}
	if cfg.APIBindAddress != "127.0.0.1" {
		t.Fatalf("APIBindAddress = %q", cfg.APIBindAddress)
	}
	if cfg.ClaudeMount != "/claude-home" {
		t.Fatalf("ClaudeMount = %q", cfg.ClaudeMount)
	}
	if !cfg.CheckoutFollow {
		t.Fatal("CheckoutFollow default should be true")
	}
	if cfg.Lifecycle != LifecycleOnDemand {
		t.Fatalf("Lifecycle = %q", cfg.Lifecycle)
	}
	if cfg.Delivery {
		t.Fatal("Delivery default should be false")
	}
	if cfg.DeliveryRunnable() {
		t.Fatal("DeliveryRunnable should be false by default")
	}
	if cfg.SessionCredentialsGrace != 20*time.Second {
		t.Fatalf("SessionCredentialsGrace = %v", cfg.SessionCredentialsGrace)
	}
	if !cfg.AgentActivityTrackingEnabled {
		t.Fatal("AgentActivityTrackingEnabled default should be true")
	}
	if cfg.TranscriptTailPollInterval != 500*time.Millisecond {
		t.Fatalf("TranscriptTailPollInterval = %v", cfg.TranscriptTailPollInterval)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", cfg.Warnings)
	}
}

func TestParseConfigAllVars(t *testing.T) {
	env := map[string]string{
		"QITS_PROJECTS_DAEMON_URL":                       "ws://qits-projects:8080/projects/daemon/proj-1",
		"QITS_TOKEN":                                     "tok-container",
		"QITS_TOKEN_SUBJECT":                             "sub-container",
		"QITS_PROJECTS_DAEMON_PROJECT_ID":                "proj-1",
		"QITS_PROJECTS_DAEMON_REPO_NAME":                 "qits-qits",
		"QITS_PROJECTS_DAEMON_GIT_BASE":                  "http://qits-githost:8080/git",
		"QITS_PROJECTS_DAEMON_BUILD_VERSION":             "2026.1220.1",
		"QITS_PROJECTS_DAEMON_BUILD_TIME":                "2026-12-20T10:00:00Z",
		"QITS_PROJECTS_DAEMON_HEARTBEAT_INTERVAL_MS":     "15000",
		"QITS_PROJECTS_DAEMON_RECONNECT_MAX_BACKOFF_MS":  "60000",
		"QITS_PROJECTS_DAEMON_TERM_GRACE_MS":             "3000",
		"QITS_PROJECTS_DAEMON_HOOKS_PORT":                "23337",
		"QITS_PROJECTS_DAEMON_API_PORT":                  "23338",
		"QITS_PROJECTS_DAEMON_API_BIND_ADDRESS":          "0.0.0.0",
		"QITS_PROJECTS_DAEMON_API_BASE_PATH":             "/projects/container/proj-1/",
		"QITS_PROJECTS_DAEMON_API_TOKEN":                 "api-secret",
		"QITS_PROJECTS_DAEMON_CLAUDE_MOUNT":              "/mnt/claude",
		"CLAUDE_CONFIG_DIR":                              "/mnt/claude/cfg",
		"QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION":       "surfaces: []",
		"QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION_PATH":  "/etc/qits/agent.yaml",
		"QITS_PROJECTS_DAEMON_IMAGE_VERSION":             "2026.1220.0",
		"QITS_PROJECTS_DAEMON_CHECKOUT_FOLLOW":           "false",
		"QITS_PROJECTS_DAEMON_LIFECYCLE":                 "always_on",
		"QITS_PROJECTS_DAEMON_DELIVERY":                  "ON",
		"QITS_DELIVERY_TOKEN":                            "tok-delivery",
		"QITS_DELIVERY_TOKEN_SUBJECT":                    "sub-delivery",
		"QITS_PROJECTS_DAEMON_SESSION_CREDENTIALS_GRACE": "PT45S",
		"QITS_AGENT_DEFAULT_TYPE":                        "CODEX",
		"QITS_AGENT_ACTIVITY_TRACKING_ENABLED":           "false",
		"QITS_AGENT_TRANSCRIPT_TAIL_POLL_MS":             "250",
		"QITS_PLATFORM_MCP_URL":                          "http://mcp:8080/mcp",
		"QITS_DOMAIN":                                    "wohlben.eu",
	}

	cfg := ParseConfig(mapLookup(env))
	if len(cfg.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", cfg.Warnings)
	}
	if cfg.URL != env["QITS_PROJECTS_DAEMON_URL"] ||
		cfg.Token != "tok-container" ||
		cfg.TokenSubject != "sub-container" ||
		cfg.ProjectID != "proj-1" ||
		cfg.RepoName != "qits-qits" ||
		cfg.GitBase != "http://qits-githost:8080/git" ||
		cfg.BuildVersion != "2026.1220.1" ||
		cfg.BuildTime != "2026-12-20T10:00:00Z" ||
		cfg.HeartbeatInterval != 15*time.Second ||
		cfg.ReconnectMaxBackoff != 60*time.Second ||
		cfg.TermGrace != 3*time.Second ||
		cfg.HooksPort != 23337 ||
		cfg.APIPort != 23338 ||
		cfg.APIBindAddress != "0.0.0.0" ||
		cfg.APIBasePath != "/projects/container/proj-1/" ||
		cfg.APIToken != "api-secret" ||
		cfg.ClaudeMount != "/mnt/claude" ||
		cfg.ClaudeConfigDir != "/mnt/claude/cfg" ||
		cfg.AgentConfiguration != "surfaces: []" ||
		cfg.AgentConfigurationPath != "/etc/qits/agent.yaml" ||
		cfg.ImageVersion != "2026.1220.0" ||
		cfg.CheckoutFollow ||
		cfg.Lifecycle != LifecycleAlwaysOn ||
		!cfg.Delivery ||
		cfg.DeliveryToken != "tok-delivery" ||
		cfg.DeliveryTokenSubject != "sub-delivery" ||
		!cfg.DeliveryRunnable() ||
		cfg.SessionCredentialsGrace != 45*time.Second ||
		cfg.AgentDefaultType != "CODEX" ||
		cfg.AgentActivityTrackingEnabled ||
		cfg.TranscriptTailPollInterval != 250*time.Millisecond ||
		cfg.PlatformMCPURL != "http://mcp:8080/mcp" ||
		cfg.Domain != "wohlben.eu" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func TestParseConfigOverridesAndInvalidValues(t *testing.T) {
	cfg := ParseConfig(mapLookup(map[string]string{
		"QITS_TOKEN":                                     "fallback-tok",
		"QITS_PROJECTS_DAEMON_TOKEN":                     "override-tok",
		"QITS_DELIVERY_TOKEN":                            "fallback-del",
		"QITS_PROJECTS_DAEMON_DELIVERY_TOKEN":            "override-del",
		"QITS_PROJECTS_DAEMON_LIFECYCLE":                 "BOGUS",
		"QITS_PROJECTS_DAEMON_DELIVERY":                  "MAYBE",
		"QITS_PROJECTS_DAEMON_HOOKS_PORT":                "notanint",
		"QITS_PROJECTS_DAEMON_HEARTBEAT_INTERVAL_MS":     "badms",
		"QITS_PROJECTS_DAEMON_CHECKOUT_FOLLOW":           "notabool",
		"QITS_PROJECTS_DAEMON_SESSION_CREDENTIALS_GRACE": "nope",
	}))
	if cfg.Token != "override-tok" || cfg.DeliveryToken != "override-del" {
		t.Fatalf("override precedence wrong: token=%q delivery=%q", cfg.Token, cfg.DeliveryToken)
	}
	if cfg.Lifecycle != LifecycleOnDemand {
		t.Fatalf("expected ON_DEMAND fallback, got %q", cfg.Lifecycle)
	}
	if cfg.Delivery {
		t.Fatal("expected delivery=false fallback")
	}
	if cfg.HooksPort != DefaultHooksPort || cfg.HeartbeatInterval != DefaultHeartbeatInterval || !cfg.CheckoutFollow || cfg.SessionCredentialsGrace != DefaultSessionCredentialsGrace {
		t.Fatalf("expected defaults on invalid values: %+v", cfg)
	}
	if len(cfg.Warnings) != 6 {
		t.Fatalf("expected 6 warnings, got %d: %v", len(cfg.Warnings), cfg.Warnings)
	}
}

func TestParseISO8601Duration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"PT20S", 20 * time.Second},
		{"PT1M30S", 90 * time.Second},
		{"PT2H", 2 * time.Hour},
		{"PT0.5S", 500 * time.Millisecond},
		{"P1DT2H", 26 * time.Hour},
		{"-PT5S", -5 * time.Second},
		{"pt10s", 10 * time.Second},
	}
	for _, tc := range cases {
		got, err := ParseISO8601Duration(tc.in)
		if err != nil {
			t.Fatalf("ParseISO8601Duration(%q) error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ParseISO8601Duration(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"", "20s", "P", "PT", "P1M", "PT1X", "PT10"} {
		if _, err := ParseISO8601Duration(bad); err == nil {
			t.Errorf("expected ParseISO8601Duration(%q) to fail", bad)
		}
	}
	// Edge cases: nil lookup, LoadConfigFromEnv, blank lifecycle/delivery, +PT5S, invalid days, leading unit, overflow.
	_ = LoadConfigFromEnv()
	cfg := ParseConfig(nil)
	if cfg.Lifecycle != LifecycleOnDemand {
		t.Fatalf("expected ON_DEMAND default")
	}
	cfg2 := ParseConfig(mapLookup(map[string]string{
		"QITS_PROJECTS_DAEMON_LIFECYCLE": "   ",
		"QITS_PROJECTS_DAEMON_DELIVERY":  "   ",
	}))
	if cfg2.Lifecycle != LifecycleOnDemand || cfg2.Delivery {
		t.Fatalf("expected defaults for blank lifecycle/delivery")
	}
	if d, err := ParseISO8601Duration("+PT5S"); err != nil || d != 5*time.Second {
		t.Fatalf("expected +5s, got %v, %v", d, err)
	}
	for _, bad := range []string{"PXD", "PTH", "PT1e309S", "P999999999D"} {
		if _, err := ParseISO8601Duration(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
