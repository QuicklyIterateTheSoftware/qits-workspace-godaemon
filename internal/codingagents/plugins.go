package codingagents

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	// PluginMarketplace is the official Claude Code plugin marketplace.
	PluginMarketplace = "claude-plugins-official"

	pluginInstallTimeout = 2 * time.Minute
)

var pluginIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// AgentPluginService installs and lists Claude Code plugins on the shared
// credential volume and per-agent config checkouts.
type AgentPluginService struct {
	processes     ProcessRunner
	claudeMount   string
	workspaceRoot string
	defaults      AgentDefaults
}

// NewAgentPluginService creates an AgentPluginService.
func NewAgentPluginService(
	processes ProcessRunner,
	claudeMount, workspaceRoot string,
	defaults AgentDefaults,
) *AgentPluginService {
	return &AgentPluginService{
		processes:     processes,
		claudeMount:   claudeMount,
		workspaceRoot: workspaceRoot,
		defaults:      defaults,
	}
}

// ListInstalled returns the plugins recorded in the shared volume's settings.json.
func (s *AgentPluginService) ListInstalled() ([]InstalledPluginDTO, error) {
	if err := s.requireClaude(); err != nil {
		return nil, err
	}
	return s.installed(), nil
}

// Install installs pluginId@claude-plugins-official onto the shared volume and
// returns the refreshed installed list.
func (s *AgentPluginService) Install(pluginID string) ([]InstalledPluginDTO, error) {
	if err := s.requireClaude(); err != nil {
		return nil, err
	}
	if !pluginIDPattern.MatchString(pluginID) {
		return nil, commands.NewInvalidCommandRequestError("Invalid plugin id: " + pluginID)
	}
	res, err := s.processes.Exec(
		[]string{"claude", "plugin", "install", pluginID + "@" + PluginMarketplace},
		s.workspaceRoot,
		map[string]string{"HOME": s.claudeMount},
		pluginInstallTimeout,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to install plugin %s: %w", pluginID, err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		return nil, fmt.Errorf("Failed to install plugin %s: %s", pluginID, res.Output())
	}
	return s.installed(), nil
}

// ListFor returns the plugins recorded in agentConfigDir/settings.json.
func (s *AgentPluginService) ListFor(agentConfigDir string) ([]InstalledPluginDTO, error) {
	if err := s.requireClaude(); err != nil {
		return nil, err
	}
	return ParseEnabledPlugins(readFileOrEmpty(agentSettingsPath(agentConfigDir))), nil
}

// EnableFor installs pluginID onto the shared volume and enables it in
// agentConfigDir/settings.json, preserving all other keys and entries.
func (s *AgentPluginService) EnableFor(agentConfigDir, pluginID string) ([]InstalledPluginDTO, error) {
	if _, err := s.Install(pluginID); err != nil {
		return nil, err
	}
	path := agentSettingsPath(agentConfigDir)
	raw := readFileOrEmpty(path)
	var settings map[string]any
	if strings.TrimSpace(raw) == "" {
		settings = make(map[string]any)
	} else {
		if err := json.Unmarshal([]byte(raw), &settings); err != nil || settings == nil {
			return nil, fmt.Errorf("Not a JSON object, refusing to overwrite: %s", path)
		}
	}
	enabled, ok := settings["enabledPlugins"].(map[string]any)
	if !ok || enabled == nil {
		enabled = make(map[string]any)
		settings["enabledPlugins"] = enabled
	}
	enabled[pluginID+"@"+PluginMarketplace] = true

	encoded, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("Failed to encode settings for %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("Failed to create dir for %s: %w", path, err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("Failed to write %s: %w", path, err)
	}
	return s.ListFor(agentConfigDir)
}

// InstalledIDs returns the keys of `plugins` in installed_plugins.json on the shared volume.
func (s *AgentPluginService) InstalledIDs() []string {
	raw := readFileOrEmpty(s.installedPluginsPath())
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	root, err := decodeJSONObjectOrdered(raw)
	if err != nil {
		return nil
	}
	pluginsVal, has := root.get("plugins")
	if !has {
		return nil
	}
	pluginsObj, ok := pluginsVal.(*orderedObject)
	if !ok {
		return nil
	}
	return pluginsObj.keys()
}

// LaunchEnabledPlugins computes the merged enabledPlugins map for a launch with
// an agent config checkout: the agent's own entries plus false for every plugin
// named in the shared volume's settings.json that the agent does not mention.
func LaunchEnabledPlugins(claudeMount, agentConfigDir string) map[string]bool {
	merged := enabledPluginsMap(readFileOrEmpty(agentSettingsPath(agentConfigDir)))
	if strings.TrimSpace(claudeMount) != "" {
		shared := enabledPluginsMap(readFileOrEmpty(sharedSettingsPath(claudeMount)))
		for id := range shared {
			if _, exists := merged[id]; !exists {
				merged[id] = false
			}
		}
	}
	return merged
}

// ParseEnabledPlugins parses enabledPlugins from Claude Code settings.json,
// preserving document key order. Missing/malformed JSON yields an empty slice.
func ParseEnabledPlugins(raw string) []InstalledPluginDTO {
	if strings.TrimSpace(raw) == "" {
		return []InstalledPluginDTO{}
	}
	root, err := decodeJSONObjectOrdered(raw)
	if err != nil {
		return []InstalledPluginDTO{}
	}
	enabledVal, has := root.get("enabledPlugins")
	if !has {
		return []InstalledPluginDTO{}
	}
	enabledObj, ok := enabledVal.(*orderedObject)
	if !ok {
		return []InstalledPluginDTO{}
	}
	out := make([]InstalledPluginDTO, 0, enabledObj.len())
	for _, entry := range enabledObj.entries {
		b, _ := entry.value.(bool)
		out = append(out, InstalledPluginDTO{PluginID: entry.key, Enabled: b})
	}
	return out
}

func enabledPluginsMap(raw string) map[string]bool {
	out := make(map[string]bool)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var root struct {
		EnabledPlugins map[string]any `json:"enabledPlugins"`
	}
	if err := json.Unmarshal([]byte(raw), &root); err != nil || root.EnabledPlugins == nil {
		return out
	}
	for k, v := range root.EnabledPlugins {
		b, _ := v.(bool)
		out[k] = b
	}
	return maps.Clone(out)
}

func (s *AgentPluginService) installed() []InstalledPluginDTO {
	return ParseEnabledPlugins(readFileOrEmpty(s.settingsPath()))
}

func (s *AgentPluginService) settingsPath() string {
	return sharedSettingsPath(s.claudeMount)
}

func (s *AgentPluginService) installedPluginsPath() string {
	return filepath.Join(s.claudeMount, ".claude", "plugins", "installed_plugins.json")
}

func sharedSettingsPath(claudeMount string) string {
	return filepath.Join(claudeMount, ".claude", "settings.json")
}

func agentSettingsPath(agentConfigDir string) string {
	return filepath.Join(agentConfigDir, "settings.json")
}

func (s *AgentPluginService) requireClaude() error {
	if s.defaults == nil || s.defaults.DefaultAgentType() != apigen.AgentTypeClaude {
		return commands.NewInvalidCommandRequestError("LSP plugins are only supported by Claude Code")
	}
	return nil
}

func readFileOrEmpty(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}
