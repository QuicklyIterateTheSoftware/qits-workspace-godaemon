package workspacemode

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Environment variable names consumed by the workspace-mode daemon.
const (
	EnvURL                          = "QITS_WORKSPACE_DAEMON_URL"
	EnvToken                        = "QITS_WORKSPACE_DAEMON_TOKEN"
	EnvWorkspaceID                  = "QITS_WORKSPACE_DAEMON_WORKSPACE_ID"
	EnvRepositoryID                 = "QITS_WORKSPACE_DAEMON_REPOSITORY_ID"
	EnvProjectID                    = "QITS_WORKSPACE_DAEMON_PROJECT_ID"
	EnvRepoName                     = "QITS_WORKSPACE_DAEMON_REPO_NAME"
	EnvGitBaseURL                   = "QITS_WORKSPACE_DAEMON_GIT_BASE_URL"
	EnvBuildVersion                 = "QITS_WORKSPACE_DAEMON_BUILD_VERSION"
	EnvBuildTime                    = "QITS_WORKSPACE_DAEMON_BUILD_TIME"
	EnvHeartbeatIntervalMS          = "QITS_WORKSPACE_DAEMON_HEARTBEAT_INTERVAL_MS"
	EnvTranscriptShipPollMS         = "QITS_WORKSPACE_DAEMON_TRANSCRIPT_SHIP_POLL_MS"
	EnvReconnectMaxBackoffMS        = "QITS_WORKSPACE_DAEMON_RECONNECT_MAX_BACKOFF_MS"
	EnvTermGraceMS                  = "QITS_WORKSPACE_DAEMON_TERM_GRACE_MS"
	EnvHooksPort                    = "QITS_WORKSPACE_DAEMON_HOOKS_PORT"
	EnvBackgroundShellGrace         = "QITS_WORKSPACE_DAEMON_AGENT_WAITING_BACKGROUND_SHELL_GRACE"
	EnvBackgroundWorkGrace          = "QITS_WORKSPACE_DAEMON_AGENT_WAITING_BACKGROUND_WORK_GRACE"
	EnvAgentReadyTimeout            = "QITS_WORKSPACE_DAEMON_AGENT_READY_TIMEOUT"
	EnvDomainOverride               = "QITS_WORKSPACE_DAEMON_DOMAIN"
	EnvAgentConfiguration           = "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"
	EnvAgentConfigurationPath       = "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH"
	EnvCheckout                     = "QITS_WORKSPACE_DAEMON_CHECKOUT"
	EnvAutoPushEnabled              = "QITS_WORKSPACE_DAEMON_AUTO_PUSH_ENABLED"
	EnvAutoPushCoalesceMS           = "QITS_WORKSPACE_DAEMON_AUTO_PUSH_COALESCE_MS"
	EnvAutoPushPollMS               = "QITS_WORKSPACE_DAEMON_AUTO_PUSH_POLL_MS"
	EnvBaseSyncIntervalMS           = "QITS_WORKSPACE_DAEMON_BASE_SYNC_INTERVAL_MS"
	EnvAutoPushMaxAttempts          = "QITS_WORKSPACE_DAEMON_AUTO_PUSH_MAX_ATTEMPTS"
	EnvAutoPushBackoffInitialMS     = "QITS_WORKSPACE_DAEMON_AUTO_PUSH_BACKOFF_INITIAL_MS"
	EnvAutoPushBackoffMaxMS         = "QITS_WORKSPACE_DAEMON_AUTO_PUSH_BACKOFF_MAX_MS"
	EnvAPIPort                      = "QITS_WORKSPACE_DAEMON_API_PORT"
	EnvAPIBindAddress               = "QITS_WORKSPACE_DAEMON_API_BIND_ADDRESS"
	EnvAPIBasePath                  = "QITS_WORKSPACE_DAEMON_API_BASE_PATH"
	EnvAPIToken                     = "QITS_WORKSPACE_DAEMON_API_TOKEN"
	EnvEntityID                     = "QITS_WORKSPACE_DAEMON_ENTITY_ID"
	EnvEntityBlocked                = "QITS_WORKSPACE_DAEMON_ENTITY_BLOCKED"
	EnvEntityTitle                  = "QITS_WORKSPACE_DAEMON_ENTITY_TITLE"
	EnvEntityStatus                 = "QITS_WORKSPACE_DAEMON_ENTITY_STATUS"
	EnvQitsToken                    = "QITS_TOKEN"
	EnvEgressProxy                  = "QITS_EGRESS_PROXY"
	EnvClaudeMount                  = "QITS_WORKSPACE_CLAUDE_MOUNT"
	EnvWorkspaceImageVersion        = "QITS_WORKSPACE_IMAGE_VERSION"
	EnvAgentDefaultType             = "QITS_AGENT_DEFAULT_TYPE"
	EnvAgentActivityTrackingEnabled = "QITS_AGENT_ACTIVITY_TRACKING_ENABLED"
	EnvAgentTranscriptTailPollMS    = "QITS_AGENT_TRANSCRIPT_TAIL_POLL_MS"
	EnvRefinementModel              = "QITS_REFINEMENT_MODEL"
	EnvPlatformMCPURL               = "QITS_PLATFORM_MCP_URL"
	EnvDomain                       = "QITS_DOMAIN"
)

// CheckoutRelease is the EnvCheckout of a project's own workspace: its desk, its named agents and
// its refinement sessions read one checkout that follows the releases, and write nothing.
const CheckoutRelease = "release"

// Default configuration values matching Java's application.properties and @ConfigProperty defaults.
const (
	DefaultHeartbeatIntervalMS      int64 = 20000
	DefaultTranscriptShipPollMS     int64 = 3000
	DefaultReconnectMaxBackoffMS    int64 = 30000
	DefaultTermGraceMS              int64 = 5000
	DefaultHooksPort                      = 13337
	DefaultBackgroundShellGrace           = 25 * time.Minute
	DefaultBackgroundWorkGrace            = 60 * time.Minute
	DefaultAgentReadyTimeout              = 60 * time.Second
	DefaultClaudeMount                    = "/claude-home"
	DefaultAgentActivityTracking          = true
	DefaultTranscriptTailPollMS     int64 = 500
	DefaultAPIPort                        = 13338
	DefaultAPIBindAddress                 = "127.0.0.1"
	DefaultAutoPushEnabled                = true
	DefaultAutoPushCoalesceMS       int64 = 500
	DefaultAutoPushPollMS           int64 = 10000
	DefaultBaseSyncIntervalMS       int64 = 60000
	DefaultAutoPushMaxAttempts            = 5
	DefaultAutoPushBackoffInitialMS int64 = 500
	DefaultAutoPushBackoffMaxMS     int64 = 5000
)

// Config holds all environment-injected configuration for the workspace-mode daemon.
type Config struct {
	URL         string
	Token       string
	WorkspaceID string
	RepoID      string
	ProjectID   string
	RepoName    string
	GitBaseURL  string

	BuildVersion string
	BuildTime    string

	HeartbeatIntervalMS   int64
	TranscriptShipPollMS  int64
	ReconnectMaxBackoffMS int64
	TermGraceMS           int64

	HooksPort            int
	BackgroundShellGrace time.Duration
	BackgroundWorkGrace  time.Duration
	AgentReadyTimeout    time.Duration

	ClaudeMount string
	// EgressProxy and QitsToken: with both, the logins on ClaudeMount are placeholders of qits-egress (EgressPlaceholders).
	EgressProxy string
	QitsToken   string

	AgentDefaultType             string
	AgentActivityTrackingEnabled bool
	TranscriptTailPollMS         int64
	RefinementModel              string
	Domain                       string

	AgentConfiguration     string
	AgentConfigurationPath string

	WorkspaceImageVersion string
	PlatformMCPURL        string

	EntityID      string
	EntityBlocked bool
	EntityTitle   string
	EntityStatus  string

	APIPort        int
	APIBindAddress string
	APIBasePath    string
	APIToken       string

	// ReleaseCheckout: the checkout is read-only, at the wrapper's newest released version, and
	// its agents all work in it (CheckoutRelease, qits-4851).
	ReleaseCheckout bool

	AutoPushEnabled          bool
	AutoPushCoalesceMS       int64
	AutoPushPollMS           int64
	BaseSyncIntervalMS       int64
	AutoPushMaxAttempts      int
	AutoPushBackoffInitialMS int64
	AutoPushBackoffMaxMS     int64
}

// LoadConfigFromEnv parses Config from os.Getenv.
func LoadConfigFromEnv() Config {
	return LoadConfig(os.Getenv)
}

// LoadConfig parses Config using the supplied getenv lookup function.
// Values that are empty or fail to parse fall back to the Java daemon's defaults.
func LoadConfig(getenv func(string) string) Config {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	get := func(key string) string {
		return strings.TrimSpace(getenv(key))
	}
	getFirst := func(keys ...string) string {
		for _, k := range keys {
			if v := get(k); v != "" {
				return v
			}
		}
		return ""
	}
	getRaw := func(key string) string {
		return getenv(key)
	}
	getStringDefault := func(key, def string) string {
		if v := get(key); v != "" {
			return v
		}
		return def
	}
	getIntDefault := func(key string, def int) int {
		v := get(key)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return def
		}
		return n
	}
	getInt64Default := func(key string, def int64) int64 {
		v := get(key)
		if v == "" {
			return def
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return def
		}
		return n
	}
	getBoolDefault := func(key string, def bool) bool {
		v := get(key)
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			return def
		}
		return b
	}
	getDurationDefault := func(key string, def time.Duration) time.Duration {
		v := get(key)
		if v == "" {
			return def
		}
		d, err := parseConfigDuration(v)
		if err != nil {
			return def
		}
		return d
	}

	return Config{
		URL:                          get(EnvURL),
		Token:                        getFirst(EnvToken, EnvQitsToken),
		WorkspaceID:                  get(EnvWorkspaceID),
		RepoID:                       get(EnvRepositoryID),
		ProjectID:                    get(EnvProjectID),
		RepoName:                     get(EnvRepoName),
		GitBaseURL:                   get(EnvGitBaseURL),
		BuildVersion:                 get(EnvBuildVersion),
		BuildTime:                    get(EnvBuildTime),
		HeartbeatIntervalMS:          getInt64Default(EnvHeartbeatIntervalMS, DefaultHeartbeatIntervalMS),
		TranscriptShipPollMS:         getInt64Default(EnvTranscriptShipPollMS, DefaultTranscriptShipPollMS),
		ReconnectMaxBackoffMS:        getInt64Default(EnvReconnectMaxBackoffMS, DefaultReconnectMaxBackoffMS),
		TermGraceMS:                  getInt64Default(EnvTermGraceMS, DefaultTermGraceMS),
		HooksPort:                    getIntDefault(EnvHooksPort, DefaultHooksPort),
		BackgroundShellGrace:         getDurationDefault(EnvBackgroundShellGrace, DefaultBackgroundShellGrace),
		BackgroundWorkGrace:          getDurationDefault(EnvBackgroundWorkGrace, DefaultBackgroundWorkGrace),
		AgentReadyTimeout:            getDurationDefault(EnvAgentReadyTimeout, DefaultAgentReadyTimeout),
		ClaudeMount:                  getStringDefault(EnvClaudeMount, DefaultClaudeMount),
		EgressProxy:                  get(EnvEgressProxy),
		QitsToken:                    get(EnvQitsToken),
		AgentDefaultType:             get(EnvAgentDefaultType),
		AgentActivityTrackingEnabled: getBoolDefault(EnvAgentActivityTrackingEnabled, DefaultAgentActivityTracking),
		TranscriptTailPollMS:         getInt64Default(EnvAgentTranscriptTailPollMS, DefaultTranscriptTailPollMS),
		RefinementModel:              get(EnvRefinementModel),
		Domain:                       getFirst(EnvDomainOverride, EnvDomain),
		AgentConfiguration:           getRaw(EnvAgentConfiguration),
		AgentConfigurationPath:       get(EnvAgentConfigurationPath),
		WorkspaceImageVersion:        get(EnvWorkspaceImageVersion),
		PlatformMCPURL:               get(EnvPlatformMCPURL),
		EntityID:                     get(EnvEntityID),
		EntityBlocked:                getBoolDefault(EnvEntityBlocked, false),
		EntityTitle:                  get(EnvEntityTitle),
		EntityStatus:                 get(EnvEntityStatus),
		APIPort:                      getIntDefault(EnvAPIPort, DefaultAPIPort),
		APIBindAddress:               getStringDefault(EnvAPIBindAddress, DefaultAPIBindAddress),
		APIBasePath:                  get(EnvAPIBasePath),
		APIToken:                     get(EnvAPIToken),
		ReleaseCheckout:              get(EnvCheckout) == CheckoutRelease,
		AutoPushEnabled:              getBoolDefault(EnvAutoPushEnabled, DefaultAutoPushEnabled),
		AutoPushCoalesceMS:           getInt64Default(EnvAutoPushCoalesceMS, DefaultAutoPushCoalesceMS),
		AutoPushPollMS:               getInt64Default(EnvAutoPushPollMS, DefaultAutoPushPollMS),
		BaseSyncIntervalMS:           getInt64Default(EnvBaseSyncIntervalMS, DefaultBaseSyncIntervalMS),
		AutoPushMaxAttempts:          getIntDefault(EnvAutoPushMaxAttempts, DefaultAutoPushMaxAttempts),
		AutoPushBackoffInitialMS:     getInt64Default(EnvAutoPushBackoffInitialMS, DefaultAutoPushBackoffInitialMS),
		AutoPushBackoffMaxMS:         getInt64Default(EnvAutoPushBackoffMaxMS, DefaultAutoPushBackoffMaxMS),
	}
}

// ProvisionEnv builds the Provisioner input from this Config.
func (c Config) ProvisionEnv() ProvisionEnv {
	return ProvisionEnv{
		WorkspaceID: c.WorkspaceID,
		RepoID:      c.RepoID,
		ProjectID:   c.ProjectID,
		RepoName:    c.RepoName,
		GitBaseURL:  c.GitBaseURL,
	}
}

// ValidateAgentConfiguration enforces the "both or neither" invariant from AgentConfigurationFile.
func (c Config) ValidateAgentConfiguration() error {
	hasDoc := strings.TrimSpace(c.AgentConfiguration) != ""
	hasPath := strings.TrimSpace(c.AgentConfigurationPath) != ""
	if hasPath && !hasDoc {
		return fmt.Errorf("%s names %s but %s is empty. The two are one setting: send both or neither",
			EnvAgentConfigurationPath, c.AgentConfigurationPath, EnvAgentConfiguration)
	}
	if hasDoc && !hasPath {
		return fmt.Errorf("%s carries a document but %s says nowhere to put it. Send both or neither",
			EnvAgentConfiguration, EnvAgentConfigurationPath)
	}
	return nil
}

// parseConfigDuration accepts Go durations ("25m", "60s", "1h30m"), SmallRye bare seconds ("60"),
// and simple ISO-8601 durations ("PT25M", "PT60S", "PT1H30M").
func parseConfigDuration(s string) (time.Duration, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	upper := strings.ToUpper(s)
	if strings.HasPrefix(upper, "PT") && len(upper) > 2 {
		normalized := strings.ToLower(upper[2:])
		return time.ParseDuration(normalized)
	}
	return 0, fmt.Errorf("invalid duration %q", s)
}
