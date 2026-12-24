package workspacemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// DefaultConfigRelPath is the preferred checkout config file path under the base clone.
const DefaultConfigRelPath = ".config/qits/repository.yml"

// LegacyConfigRelPath is the fallback checkout config file path under the base clone.
const LegacyConfigRelPath = ".qits-config.yml"

// DaemonQitsConfig mirrors Java's DaemonQitsConfig record tree 1:1.
type DaemonQitsConfig struct {
	Repository *RepositorySection
	Frameworks []FrameworkDecl
	Actions    []ActionDecl
	Bootstrap  []BootstrapDecl
	Agent      *AgentSection
}

// RepositorySection holds repository-level settings.
type RepositorySection struct {
	MainBranch *string
	Archetype  *string
}

// FrameworkDecl declares a framework root inside the repository.
type FrameworkDecl struct {
	Kind string
	Root *string
}

// ActionDecl declares a workspace action.
type ActionDecl struct {
	ID          string
	Name        string
	Description *string
	Execute     *string
	Check       *string
	Interactive bool
	Environment map[string]*string
}

// BootstrapDecl declares a bootstrap step.
type BootstrapDecl struct {
	ID          string
	Name        string
	Description *string
	Execute     *string
	Check       *string
	Environment map[string]*string
}

// AgentSection holds repository-scoped coding-agent preferences.
type AgentSection struct {
	DefaultType      *string
	ActivityTracking *bool
	RefinementModel  *string
}

// EmptyConfig returns an empty non-nil DaemonQitsConfig matching DaemonQitsConfig.EMPTY.
func EmptyConfig() DaemonQitsConfig {
	return DaemonQitsConfig{
		Frameworks: []FrameworkDecl{},
		Actions:    []ActionDecl{},
		Bootstrap:  []BootstrapDecl{},
	}
}

// ConfigError represents a structural error in a repository config YAML file.
type ConfigError struct {
	Message string
	Cause   error
}

func (e *ConfigError) Error() string { return e.Message }
func (e *ConfigError) Unwrap() error { return e.Cause }

// ParseConfig parses YAML content into a DaemonQitsConfig, matching Java's ConfigParser.
// Blank content or a bare null YAML document returns EmptyConfig().
// Legacy unknown top-level keys (such as services: or daemons:) are silently ignored.
func ParseConfig(content string) (DaemonQitsConfig, error) {
	if isJavaBlank(content) {
		return EmptyConfig(), nil
	}
	var root any
	if err := yaml.Unmarshal([]byte(content), &root); err != nil {
		return DaemonQitsConfig{}, &ConfigError{
			Message: "Invalid YAML: " + err.Error(),
			Cause:   err,
		}
	}
	if root == nil {
		return EmptyConfig(), nil
	}
	m, err := yamlAsMap(root, "document root")
	if err != nil {
		return DaemonQitsConfig{}, err
	}
	version, ok := m["version"]
	if !ok || !yamlIsVersionOne(version) {
		return DaemonQitsConfig{}, &ConfigError{
			Message: fmt.Sprintf("Unsupported or missing 'version' (expected 1): %v", version),
		}
	}

	repo, err := parseRepositorySection(m["repository"])
	if err != nil {
		return DaemonQitsConfig{}, err
	}
	frameworks, err := parseFrameworks(m["frameworks"])
	if err != nil {
		return DaemonQitsConfig{}, err
	}
	actions, err := parseActions(m["actions"])
	if err != nil {
		return DaemonQitsConfig{}, err
	}
	bootstrap, err := parseBootstrap(m["bootstrap"])
	if err != nil {
		return DaemonQitsConfig{}, err
	}
	agent, err := parseAgentSection(m["agent"])
	if err != nil {
		return DaemonQitsConfig{}, err
	}
	return DaemonQitsConfig{
		Repository: repo,
		Frameworks: frameworks,
		Actions:    actions,
		Bootstrap:  bootstrap,
		Agent:      agent,
	}, nil
}

func yamlIsVersionOne(v any) bool {
	switch n := v.(type) {
	case int:
		return n == 1
	case int64:
		return n == 1
	case uint64:
		return n == 1
	case float64:
		return int(n) == 1
	default:
		return false
	}
}

func parseAgentSection(raw any) (*AgentSection, error) {
	if raw == nil {
		return nil, nil
	}
	m, err := yamlAsMap(raw, "agent")
	if err != nil {
		return nil, err
	}
	var tracking *bool
	if m["activity-tracking"] != nil {
		b, err := yamlBool(m["activity-tracking"])
		if err != nil {
			return nil, err
		}
		tracking = &b
	}
	return &AgentSection{
		DefaultType:      yamlStr(m, "default-type"),
		ActivityTracking: tracking,
		RefinementModel:  yamlStr(m, "refinement-model"),
	}, nil
}

func parseRepositorySection(raw any) (*RepositorySection, error) {
	if raw == nil {
		return nil, nil
	}
	m, err := yamlAsMap(raw, "repository")
	if err != nil {
		return nil, err
	}
	return &RepositorySection{
		MainBranch: yamlStr(m, "main-branch"),
		Archetype:  yamlEnumOf(m["archetype"]),
	}, nil
}

func parseFrameworks(raw any) ([]FrameworkDecl, error) {
	items, err := yamlAsList(raw, "frameworks")
	if err != nil {
		return nil, err
	}
	out := make([]FrameworkDecl, 0, len(items))
	for _, item := range items {
		m, err := yamlAsMap(item, "frameworks[]")
		if err != nil {
			return nil, err
		}
		kind, err := yamlReqStr(m, "kind", "frameworks[]")
		if err != nil {
			return nil, err
		}
		out = append(out, FrameworkDecl{
			Kind: kind,
			Root: yamlStr(m, "root"),
		})
	}
	return out, nil
}

func parseActions(raw any) ([]ActionDecl, error) {
	items, err := yamlAsList(raw, "actions")
	if err != nil {
		return nil, err
	}
	out := make([]ActionDecl, 0, len(items))
	for _, item := range items {
		m, err := yamlAsMap(item, "actions[]")
		if err != nil {
			return nil, err
		}
		name, err := yamlReqStr(m, "name", "actions[]")
		if err != nil {
			return nil, err
		}
		interactive := false
		if m["interactive"] != nil {
			b, err := yamlBool(m["interactive"])
			if err != nil {
				return nil, err
			}
			interactive = b
		}
		env, err := yamlStrMap(m["environment"], "actions[].environment")
		if err != nil {
			return nil, err
		}
		id := name
		if rawID := yamlStr(m, "id"); rawID != nil {
			id = *rawID
		}
		out = append(out, ActionDecl{
			ID:          id,
			Name:        name,
			Description: yamlStr(m, "description"),
			Execute:     yamlStr(m, "execute"),
			Check:       yamlStr(m, "check"),
			Interactive: interactive,
			Environment: env,
		})
	}
	return out, nil
}

func parseBootstrap(raw any) ([]BootstrapDecl, error) {
	items, err := yamlAsList(raw, "bootstrap")
	if err != nil {
		return nil, err
	}
	out := make([]BootstrapDecl, 0, len(items))
	for _, item := range items {
		m, err := yamlAsMap(item, "bootstrap[]")
		if err != nil {
			return nil, err
		}
		name, err := yamlReqStr(m, "name", "bootstrap[]")
		if err != nil {
			return nil, err
		}
		env, err := yamlStrMap(m["environment"], "bootstrap[].environment")
		if err != nil {
			return nil, err
		}
		id := name
		if rawID := yamlStr(m, "id"); rawID != nil {
			id = *rawID
		}
		out = append(out, BootstrapDecl{
			ID:          id,
			Name:        name,
			Description: yamlStr(m, "description"),
			Execute:     yamlStr(m, "execute"),
			Check:       yamlStr(m, "check"),
			Environment: env,
		})
	}
	return out, nil
}

func yamlAsMap(raw any, where string) (map[string]any, error) {
	if m, ok := raw.(map[string]any); ok {
		return m, nil
	}
	if m, ok := raw.(map[any]any); ok {
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[yamlScalarString(k)] = v
		}
		return out, nil
	}
	return nil, &ConfigError{
		Message: fmt.Sprintf("Expected a mapping at %s, got: %s", where, yamlTypeOf(raw)),
	}
}

func yamlAsList(raw any, where string) ([]any, error) {
	if raw == nil {
		return []any{}, nil
	}
	if l, ok := raw.([]any); ok {
		return l, nil
	}
	return nil, &ConfigError{
		Message: fmt.Sprintf("Expected a list at %s, got: %s", where, yamlTypeOf(raw)),
	}
}

func yamlStr(m map[string]any, key string) *string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	s := yamlScalarString(v)
	if isJavaBlank(s) {
		return nil
	}
	return &s
}

func yamlReqStr(m map[string]any, key, where string) (string, error) {
	v := yamlStr(m, key)
	if v == nil {
		return "", &ConfigError{
			Message: fmt.Sprintf("Missing required '%s' at %s", key, where),
		}
	}
	return *v, nil
}

func yamlBool(v any) (bool, error) {
	b, ok := v.(bool)
	if !ok {
		return false, &ConfigError{
			Message: fmt.Sprintf("Expected a boolean, got: %s", yamlTypeOf(v)),
		}
	}
	return b, nil
}

func yamlStrMap(raw any, where string) (map[string]*string, error) {
	if raw == nil {
		return map[string]*string{}, nil
	}
	m, err := yamlAsMap(raw, where)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*string, len(m))
	for k, v := range m {
		if v == nil {
			out[k] = nil
		} else {
			s := yamlScalarString(v)
			out[k] = &s
		}
	}
	return out, nil
}

func yamlEnumOf(v any) *string {
	if v == nil {
		return nil
	}
	s := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(yamlScalarString(v))), "-", "_")
	return &s
}

func yamlScalarString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func yamlTypeOf(v any) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprintf("%T", v)
}

// EmptyConfigJSON returns the JSON wire representation of EmptyConfig().
func EmptyConfigJSON() string {
	return ConfigToJSON(EmptyConfig())
}

// ConfigToJSON serializes cfg to the QitsConfig-shaped JSON expected by ConfigView.
// Matches Java's ConfigJson.toJson: repository, frameworks, actions, bootstrap are emitted
// (agent is intentionally omitted); collections and environment maps are always non-null;
// primitive interactive is always emitted; absent optional strings are omitted.
func ConfigToJSON(cfg DaemonQitsConfig) string {
	type repoJSON struct {
		MainBranch *string `json:"mainBranch,omitempty"`
		Archetype  *string `json:"archetype,omitempty"`
	}
	type frameworkJSON struct {
		Kind *string `json:"kind,omitempty"`
		Root *string `json:"root,omitempty"`
	}
	type actionJSON struct {
		ID          *string            `json:"id,omitempty"`
		Name        *string            `json:"name,omitempty"`
		Description *string            `json:"description,omitempty"`
		Execute     *string            `json:"execute,omitempty"`
		Check       *string            `json:"check,omitempty"`
		Interactive bool               `json:"interactive"`
		Environment map[string]*string `json:"environment"`
	}
	type bootstrapJSON struct {
		ID          *string            `json:"id,omitempty"`
		Name        *string            `json:"name,omitempty"`
		Description *string            `json:"description,omitempty"`
		Execute     *string            `json:"execute,omitempty"`
		Check       *string            `json:"check,omitempty"`
		Environment map[string]*string `json:"environment"`
	}
	type rootJSON struct {
		Repository *repoJSON       `json:"repository,omitempty"`
		Frameworks []frameworkJSON `json:"frameworks"`
		Actions    []actionJSON    `json:"actions"`
		Bootstrap  []bootstrapJSON `json:"bootstrap"`
	}

	root := rootJSON{
		Frameworks: make([]frameworkJSON, 0, len(cfg.Frameworks)),
		Actions:    make([]actionJSON, 0, len(cfg.Actions)),
		Bootstrap:  make([]bootstrapJSON, 0, len(cfg.Bootstrap)),
	}
	if cfg.Repository != nil {
		root.Repository = &repoJSON{
			MainBranch: cfg.Repository.MainBranch,
			Archetype:  cfg.Repository.Archetype,
		}
	}
	for _, f := range cfg.Frameworks {
		var kind *string
		if f.Kind != "" {
			kind = S(f.Kind)
		}
		root.Frameworks = append(root.Frameworks, frameworkJSON{Kind: kind, Root: f.Root})
	}
	for _, a := range cfg.Actions {
		id := a.ID
		if isJavaBlank(id) {
			id = a.Name
		}
		var idPtr, namePtr *string
		if id != "" {
			idPtr = S(id)
		}
		if a.Name != "" {
			namePtr = S(a.Name)
		}
		env := a.Environment
		if env == nil {
			env = map[string]*string{}
		}
		root.Actions = append(root.Actions, actionJSON{
			ID:          idPtr,
			Name:        namePtr,
			Description: a.Description,
			Execute:     a.Execute,
			Check:       a.Check,
			Interactive: a.Interactive,
			Environment: env,
		})
	}
	for _, b := range cfg.Bootstrap {
		id := b.ID
		if isJavaBlank(id) {
			id = b.Name
		}
		var idPtr, namePtr *string
		if id != "" {
			idPtr = S(id)
		}
		if b.Name != "" {
			namePtr = S(b.Name)
		}
		env := b.Environment
		if env == nil {
			env = map[string]*string{}
		}
		root.Bootstrap = append(root.Bootstrap, bootstrapJSON{
			ID:          idPtr,
			Name:        namePtr,
			Description: b.Description,
			Execute:     b.Execute,
			Check:       b.Check,
			Environment: env,
		})
	}
	data, _ := json.Marshal(root)
	return string(data)
}

// ConfigState holds a parsed config, its wire JSON, and an optional warning when degraded.
type ConfigState struct {
	Config     DaemonQitsConfig
	ConfigJSON string
	Warning    *string
}

// ReadConfig reads the base clone's preferred or legacy config file.
func ReadConfig() ConfigState {
	return ReadConfigFiles(
		filepath.Join(ProvisionBaseDir, DefaultConfigRelPath),
		filepath.Join(ProvisionBaseDir, LegacyConfigRelPath),
	)
}

// ReadConfigFiles reads file if it is a regular file, else falls back to legacyFile.
func ReadConfigFiles(file, legacyFile string) ConfigState {
	if isRegularFile(file) {
		return ReadConfigFile(file)
	}
	return ReadConfigFile(legacyFile)
}

// ReadConfigFile reads and parses a single config file, degrading to empty + warning on failure.
func ReadConfigFile(file string) ConfigState {
	if !isRegularFile(file) {
		return ConfigState{
			Config:     EmptyConfig(),
			ConfigJSON: EmptyConfigJSON(),
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		w := fmt.Sprintf("could not read %s: %s", filepath.Base(file), err.Error())
		return ConfigState{
			Config:     EmptyConfig(),
			ConfigJSON: EmptyConfigJSON(),
			Warning:    &w,
		}
	}
	cfg, err := ParseConfig(string(raw))
	if err != nil {
		var ce *ConfigError
		msg := err.Error()
		if errors.As(err, &ce) {
			msg = ce.Message
		}
		return ConfigState{
			Config:     EmptyConfig(),
			ConfigJSON: EmptyConfigJSON(),
			Warning:    &msg,
		}
	}
	return ConfigState{
		Config:     cfg,
		ConfigJSON: ConfigToJSON(cfg),
	}
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// ConfigHolder caches the checkout config and supports SIGHUP live reload while preserving
// the last good read whenever a reload degrades with a warning.
type ConfigHolder struct {
	reader func() ConfigState
	logger *slog.Logger

	mu            sync.Mutex
	state         ConfigState
	holdsGoodRead bool
}

// NewConfigHolder creates a ConfigHolder backed by reader.
func NewConfigHolder(reader func() ConfigState) *ConfigHolder {
	return &ConfigHolder{
		reader: reader,
		logger: slog.Default(),
		state: ConfigState{
			Config:     EmptyConfig(),
			ConfigJSON: EmptyConfigJSON(),
		},
	}
}

// NewCheckoutConfigHolder creates a ConfigHolder reading ProvisionBaseDir's config files.
func NewCheckoutConfigHolder() *ConfigHolder {
	return NewConfigHolder(ReadConfig)
}

// SetLogger overrides the logger used on reload.
func (h *ConfigHolder) SetLogger(logger *slog.Logger) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if logger != nil {
		h.logger = logger
	}
}

// State returns the current ConfigState.
func (h *ConfigHolder) State() ConfigState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state
}

// Config returns the current DaemonQitsConfig.
func (h *ConfigHolder) Config() DaemonQitsConfig {
	return h.State().Config
}

var yamlErrorLine = regexp.MustCompile(`\bline \d+\b`)

// Reload reads the config and swaps it in, keeping the last good config when the new read
// returns a warning. Concurrent reloads are serialized.
func (h *ConfigHolder) Reload() ConfigState {
	h.mu.Lock()
	defer h.mu.Unlock()

	before := h.state
	read := h.reader()
	var after ConfigState
	kept := read.Warning != nil && h.holdsGoodRead
	if kept {
		after = ConfigState{
			Config:     before.Config,
			ConfigJSON: before.ConfigJSON,
			Warning:    read.Warning,
		}
	} else {
		after = read
		h.holdsGoodRead = read.Warning == nil
	}
	h.state = after

	h.logger.Info("checkout config read",
		"actionsBefore", len(before.Config.Actions), "actions", len(after.Config.Actions),
		"bootstrapStepsBefore", len(before.Config.Bootstrap), "bootstrapSteps", len(after.Config.Bootstrap),
		"frameworksBefore", len(before.Config.Frameworks), "frameworks", len(after.Config.Frameworks))
	if after.Warning != nil {
		// The warning can quote the repository's file. The host gets it in full.
		h.logger.Warn("checkout config not usable", "reason", daemonlog.ConfigInvalid,
			"keptLastGood", kept, "line", yamlErrorLine.FindString(*after.Warning))
	}
	return after
}

// WatchSIGHUP reloads the holder whenever SIGHUP is delivered until ctx is canceled.
func (h *ConfigHolder) WatchSIGHUP(ctx context.Context) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				h.Reload()
			}
		}
	}()
}
