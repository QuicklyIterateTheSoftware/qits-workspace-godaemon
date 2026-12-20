package projectmode

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Lifecycle values for QITS_PROJECTS_DAEMON_LIFECYCLE.
const (
	LifecycleOnDemand = "ON_DEMAND"
	LifecycleAlwaysOn = "ALWAYS_ON"
)

// Default configuration values matching qits-projects-daemon's application.properties.
const (
	DefaultHeartbeatInterval          = 20000 * time.Millisecond
	DefaultReconnectMaxBackoff        = 30000 * time.Millisecond
	DefaultTermGrace                  = 5000 * time.Millisecond
	DefaultHooksPort                  = 13337
	DefaultAPIPort                    = 13338
	DefaultAPIBindAddress             = "127.0.0.1"
	DefaultClaudeMount                = "/claude-home"
	DefaultCheckoutFollow             = true
	DefaultLifecycle                  = LifecycleOnDemand
	DefaultDelivery                   = false
	DefaultSessionCredentialsGrace    = 20 * time.Second
	DefaultActivityTrackingEnabled    = true
	DefaultTranscriptTailPollInterval = 500 * time.Millisecond
)

// Config holds every environment setting read by qits-projects-daemon.
type Config struct {
	// Control socket & identity
	URL          string
	Token        string
	TokenSubject string
	ProjectID    string
	RepoName     string
	GitBase      string

	// Build identity
	BuildVersion string
	BuildTime    string

	// Timings
	HeartbeatInterval   time.Duration
	ReconnectMaxBackoff time.Duration
	TermGrace           time.Duration

	// Loopback HTTP & hook endpoints
	HooksPort      int
	APIPort        int
	APIBindAddress string
	APIBasePath    string
	APIToken       string

	// Agent environment & configuration
	ClaudeMount            string
	ClaudeConfigDir        string
	AgentConfiguration     string
	AgentConfigurationPath string
	ImageVersion           string

	// Checkout follower
	CheckoutFollow bool

	// Front desk lifecycle & legacy delivery settings
	Lifecycle               string
	Delivery                bool
	DeliveryToken           string
	DeliveryTokenSubject    string
	SessionCredentialsGrace time.Duration

	// Platform agent defaults
	AgentDefaultType             string
	AgentActivityTrackingEnabled bool
	TranscriptTailPollInterval   time.Duration
	PlatformMCPURL               string
	Domain                       string

	// Warnings records non-fatal parse warnings (e.g. unrecognized lifecycle/delivery words).
	Warnings []string
}

// DeliveryRunnable reports whether legacy delivery settings enable delivery rights (on + token).
func (c Config) DeliveryRunnable() bool {
	return c.Delivery && strings.TrimSpace(c.DeliveryToken) != ""
}

// LoadConfigFromEnv parses Config from the current process environment.
func LoadConfigFromEnv() Config {
	return ParseConfig(os.LookupEnv)
}

// ParseConfig parses Config using the provided lookup function (such as os.LookupEnv).
// Unknown enum/boolean/duration values fall back to safe defaults and append a warning.
func ParseConfig(lookup func(string) (string, bool)) Config {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	cfg := Config{
		HeartbeatInterval:            DefaultHeartbeatInterval,
		ReconnectMaxBackoff:          DefaultReconnectMaxBackoff,
		TermGrace:                    DefaultTermGrace,
		HooksPort:                    DefaultHooksPort,
		APIPort:                      DefaultAPIPort,
		APIBindAddress:               DefaultAPIBindAddress,
		ClaudeMount:                  DefaultClaudeMount,
		CheckoutFollow:               DefaultCheckoutFollow,
		Lifecycle:                    DefaultLifecycle,
		Delivery:                     DefaultDelivery,
		SessionCredentialsGrace:      DefaultSessionCredentialsGrace,
		AgentActivityTrackingEnabled: DefaultActivityTrackingEnabled,
		TranscriptTailPollInterval:   DefaultTranscriptTailPollInterval,
	}

	warn := func(format string, args ...any) {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf(format, args...))
	}

	get := func(key string) (string, bool) {
		v, ok := lookup(key)
		if !ok {
			return "", false
		}
		return v, true
	}

	// MicroProfile/SmallRye resolves `qits.projects-daemon.token=${QITS_TOKEN:}`,
	// so QITS_PROJECTS_DAEMON_TOKEN overrides QITS_TOKEN when both are set.
	getWithFallback := func(primary, fallback string) string {
		if v, ok := get(primary); ok && strings.TrimSpace(v) != "" {
			return v
		}
		if v, ok := get(fallback); ok {
			return v
		}
		return ""
	}

	getString := func(key string) string {
		v, _ := get(key)
		return v
	}

	getStringDefault := func(key, def string) string {
		if v, ok := get(key); ok && strings.TrimSpace(v) != "" {
			return v
		}
		return def
	}

	getInt := func(key string, def int) int {
		v, ok := get(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			warn("invalid %s=%q; using default %d", key, v, def)
			return def
		}
		return n
	}

	getMillis := func(key string, def time.Duration) time.Duration {
		v, ok := get(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			warn("invalid %s=%q; using default %v", key, v, def)
			return def
		}
		return time.Duration(ms) * time.Millisecond
	}

	getBool := func(key string, def bool) bool {
		v, ok := get(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			warn("invalid %s=%q; using default %v", key, v, def)
			return def
		}
		return b
	}

	cfg.URL = getString("QITS_PROJECTS_DAEMON_URL")
	cfg.Token = getWithFallback("QITS_PROJECTS_DAEMON_TOKEN", "QITS_TOKEN")
	cfg.TokenSubject = getWithFallback("QITS_PROJECTS_DAEMON_TOKEN_SUBJECT", "QITS_TOKEN_SUBJECT")
	cfg.ProjectID = getString("QITS_PROJECTS_DAEMON_PROJECT_ID")
	cfg.RepoName = getString("QITS_PROJECTS_DAEMON_REPO_NAME")
	cfg.GitBase = getString("QITS_PROJECTS_DAEMON_GIT_BASE")

	cfg.BuildVersion = getString("QITS_PROJECTS_DAEMON_BUILD_VERSION")
	cfg.BuildTime = getString("QITS_PROJECTS_DAEMON_BUILD_TIME")

	cfg.HeartbeatInterval = getMillis("QITS_PROJECTS_DAEMON_HEARTBEAT_INTERVAL_MS", DefaultHeartbeatInterval)
	cfg.ReconnectMaxBackoff = getMillis("QITS_PROJECTS_DAEMON_RECONNECT_MAX_BACKOFF_MS", DefaultReconnectMaxBackoff)
	cfg.TermGrace = getMillis("QITS_PROJECTS_DAEMON_TERM_GRACE_MS", DefaultTermGrace)

	cfg.HooksPort = getInt("QITS_PROJECTS_DAEMON_HOOKS_PORT", DefaultHooksPort)
	cfg.APIPort = getInt("QITS_PROJECTS_DAEMON_API_PORT", DefaultAPIPort)
	cfg.APIBindAddress = getStringDefault("QITS_PROJECTS_DAEMON_API_BIND_ADDRESS", DefaultAPIBindAddress)
	cfg.APIBasePath = getString("QITS_PROJECTS_DAEMON_API_BASE_PATH")
	cfg.APIToken = getString("QITS_PROJECTS_DAEMON_API_TOKEN")

	cfg.ClaudeMount = getStringDefault("QITS_PROJECTS_DAEMON_CLAUDE_MOUNT", DefaultClaudeMount)
	cfg.ClaudeConfigDir = getString("CLAUDE_CONFIG_DIR")
	cfg.AgentConfiguration = getString("QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION")
	cfg.AgentConfigurationPath = getString("QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION_PATH")
	cfg.ImageVersion = getString("QITS_PROJECTS_DAEMON_IMAGE_VERSION")

	cfg.CheckoutFollow = getBool("QITS_PROJECTS_DAEMON_CHECKOUT_FOLLOW", DefaultCheckoutFollow)

	if raw, ok := get("QITS_PROJECTS_DAEMON_LIFECYCLE"); ok {
		cfg.Lifecycle = parseLifecycle(raw, warn)
	}
	if raw, ok := get("QITS_PROJECTS_DAEMON_DELIVERY"); ok {
		cfg.Delivery = parseDelivery(raw, warn)
	}
	cfg.DeliveryToken = getWithFallback("QITS_PROJECTS_DAEMON_DELIVERY_TOKEN", "QITS_DELIVERY_TOKEN")
	cfg.DeliveryTokenSubject = getWithFallback("QITS_PROJECTS_DAEMON_DELIVERY_TOKEN_SUBJECT", "QITS_DELIVERY_TOKEN_SUBJECT")

	if raw, ok := get("QITS_PROJECTS_DAEMON_SESSION_CREDENTIALS_GRACE"); ok && strings.TrimSpace(raw) != "" {
		d, err := ParseISO8601Duration(raw)
		if err != nil {
			warn("invalid QITS_PROJECTS_DAEMON_SESSION_CREDENTIALS_GRACE=%q; using default %v", raw, DefaultSessionCredentialsGrace)
		} else {
			cfg.SessionCredentialsGrace = d
		}
	}

	cfg.AgentDefaultType = getString("QITS_AGENT_DEFAULT_TYPE")
	cfg.AgentActivityTrackingEnabled = getBool("QITS_AGENT_ACTIVITY_TRACKING_ENABLED", DefaultActivityTrackingEnabled)
	cfg.TranscriptTailPollInterval = getMillis("QITS_AGENT_TRANSCRIPT_TAIL_POLL_MS", DefaultTranscriptTailPollInterval)
	cfg.PlatformMCPURL = getString("QITS_PLATFORM_MCP_URL")
	cfg.Domain = getString("QITS_DOMAIN")

	return cfg
}

func parseLifecycle(raw string, warn func(string, ...any)) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return LifecycleOnDemand
	}
	switch strings.ToUpper(v) {
	case LifecycleAlwaysOn:
		return LifecycleAlwaysOn
	case LifecycleOnDemand:
		return LifecycleOnDemand
	default:
		warn("Unknown qits.projects-daemon.lifecycle %q (expected ALWAYS_ON or ON_DEMAND); treating it as ON_DEMAND.", v)
		return LifecycleOnDemand
	}
}

func parseDelivery(raw string, warn func(string, ...any)) bool {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "off") {
		return false
	}
	if strings.EqualFold(v, "on") {
		return true
	}
	warn("Unknown qits.projects-daemon.delivery %q (expected on or off); treating it as off.", v)
	return false
}

// ParseISO8601Duration parses a Java Duration.parse compatible subset (e.g. PT20S, PT1M30S, PT2H, PT0.5S, P1DT2H).
func ParseISO8601Duration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	if !strings.HasPrefix(s, "P") && !strings.HasPrefix(s, "p") {
		return 0, fmt.Errorf("invalid ISO-8601 duration %q", raw)
	}
	s = s[1:]

	var datePart, timePart string
	if idx := strings.IndexAny(s, "Tt"); idx >= 0 {
		datePart = s[:idx]
		timePart = s[idx+1:]
		if timePart == "" {
			return 0, fmt.Errorf("invalid ISO-8601 duration %q: trailing T", raw)
		}
	} else {
		datePart = s
	}
	if datePart == "" && timePart == "" {
		return 0, fmt.Errorf("invalid ISO-8601 duration %q", raw)
	}

	var total float64
	if datePart != "" {
		if !strings.HasSuffix(datePart, "D") && !strings.HasSuffix(datePart, "d") {
			return 0, fmt.Errorf("invalid ISO-8601 duration %q: only days supported in date part", raw)
		}
		daysStr := datePart[:len(datePart)-1]
		days, err := strconv.ParseInt(daysStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid ISO-8601 duration %q: %w", raw, err)
		}
		total += float64(days) * 24 * float64(time.Hour)
	}

	if timePart != "" {
		numStart := -1
		seen := false
		for i := 0; i < len(timePart); i++ {
			c := timePart[i]
			if (c >= '0' && c <= '9') || c == '.' || c == ',' {
				if numStart == -1 {
					numStart = i
				}
				continue
			}
			if numStart == -1 {
				return 0, fmt.Errorf("invalid ISO-8601 duration %q", raw)
			}
			numStr := strings.ReplaceAll(timePart[numStart:i], ",", ".")
			numStart = -1
			var unit time.Duration
			switch c {
			case 'H', 'h':
				unit = time.Hour
			case 'M', 'm':
				unit = time.Minute
			case 'S', 's':
				unit = time.Second
			default:
				return 0, fmt.Errorf("invalid ISO-8601 duration %q: unknown unit %q", raw, c)
			}
			val, err := strconv.ParseFloat(numStr, 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
				return 0, fmt.Errorf("invalid ISO-8601 duration %q", raw)
			}
			total += val * float64(unit)
			seen = true
		}
		if numStart != -1 || !seen {
			return 0, fmt.Errorf("invalid ISO-8601 duration %q", raw)
		}
	}

	if neg {
		total = -total
	}
	if total > math.MaxInt64 || total < math.MinInt64 {
		return 0, fmt.Errorf("ISO-8601 duration overflow: %q", raw)
	}
	return time.Duration(math.Round(total)), nil
}
