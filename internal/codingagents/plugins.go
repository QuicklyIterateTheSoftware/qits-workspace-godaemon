package codingagents

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	// PluginMarketplace is the official Claude Code plugin marketplace.
	PluginMarketplace = "claude-plugins-official"
	// AgyPluginMarketplace is Google's own Antigravity plugin marketplace. agy knows it once signed in.
	AgyPluginMarketplace = "antigravity-plugins-official"
	// agyMarketplaces begins the name of each Antigravity marketplace.
	agyMarketplaces = "antigravity-plugins-"

	pluginInstallTimeout = 2 * time.Minute
)

var pluginIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// AgentPluginService installs and lists the plugins of Claude Code and Antigravity on the shared
// credential volume and in per-agent config checkouts. An agent's checkout keeps those of both in
// one enabledPlugins object; the marketplace in the key says whose a plugin is.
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

// Marketplace is the marketplace that harness installs from, "" when it has no plugins. The zero
// harness is the workspace's default.
func (s *AgentPluginService) Marketplace(harness apigen.AgentType) string {
	if harness.IsZero() && s.defaults != nil {
		harness = s.defaults.DefaultAgentType()
	}
	switch harness {
	case apigen.AgentTypeClaude:
		return PluginMarketplace
	case apigen.AgentTypeAgy:
		return AgyPluginMarketplace
	}
	return ""
}

// ListInstalled returns the default harness's plugins on the shared volume.
func (s *AgentPluginService) ListInstalled() ([]InstalledPluginDTO, error) {
	return s.ListInstalledOf(apigen.AgentType{})
}

// ListInstalledOf returns harness's plugins on the shared volume: those Claude Code's settings.json
// records, or those agy lists, by their bare name, as agy does not say where one came from.
func (s *AgentPluginService) ListInstalledOf(harness apigen.AgentType) ([]InstalledPluginDTO, error) {
	switch s.Marketplace(harness) {
	case PluginMarketplace:
		return s.installed(), nil
	case AgyPluginMarketplace:
		return s.agyInstalled()
	}
	return nil, errNoPlugins()
}

// Install installs pluginID from the default harness's marketplace onto the shared volume and
// returns the refreshed installed list.
func (s *AgentPluginService) Install(pluginID string) ([]InstalledPluginDTO, error) {
	return s.InstallOf(apigen.AgentType{}, pluginID)
}

// InstallOf is Install for harness.
func (s *AgentPluginService) InstallOf(harness apigen.AgentType, pluginID string) ([]InstalledPluginDTO, error) {
	marketplace := s.Marketplace(harness)
	if marketplace == "" {
		return nil, errNoPlugins()
	}
	cli := "claude"
	if marketplace == AgyPluginMarketplace {
		cli = "agy"
	}
	if !pluginIDPattern.MatchString(pluginID) {
		return nil, commands.NewInvalidCommandRequestError("Invalid plugin id: " + pluginID)
	}
	res, err := s.processes.Exec(
		[]string{cli, "plugin", "install", pluginID + "@" + marketplace},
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
	return s.ListInstalledOf(harness)
}

// agyInstalled asks agy: a plugin is a folder there, on unless its manifest or config.json says no.
func (s *AgentPluginService) agyInstalled() ([]InstalledPluginDTO, error) {
	res, err := s.processes.Exec([]string{"agy", "plugin", "list", "--json"}, s.workspaceRoot,
		map[string]string{"HOME": s.claudeMount}, ProbeTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to list plugins: %w", err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		return nil, fmt.Errorf("Failed to list plugins: %s", res.Output())
	}
	var listed []struct {
		Path    string `json:"path"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &listed); err != nil {
		return nil, fmt.Errorf("failed to read agy's plugin list: %w", err)
	}
	out := make([]InstalledPluginDTO, 0, len(listed))
	for _, p := range listed {
		out = append(out, InstalledPluginDTO{PluginID: filepath.Base(p.Path), Enabled: p.Enabled})
	}
	return out, nil
}

// ListFor returns the default harness's plugins recorded in agentConfigDir/settings.json.
func (s *AgentPluginService) ListFor(agentConfigDir string) ([]InstalledPluginDTO, error) {
	marketplace := s.Marketplace(apigen.AgentType{})
	if marketplace == "" {
		return nil, errNoPlugins()
	}
	return slices.DeleteFunc(ParseEnabledPlugins(readFileOrEmpty(agentSettingsPath(agentConfigDir))), func(p InstalledPluginDTO) bool {
		return agyPlugin(p.PluginID) != (marketplace == AgyPluginMarketplace)
	}), nil
}

// agyPlugin tells whether a qualified plugin id is of an Antigravity marketplace.
func agyPlugin(id string) bool {
	_, marketplace, _ := strings.Cut(id, "@")
	return strings.HasPrefix(marketplace, agyMarketplaces)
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
	enabled[pluginID+"@"+s.Marketplace(apigen.AgentType{})] = true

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
// on the shared volume that the agent does not mention. Claude Code's are keyed by their
// qualified id, Antigravity's by their folder.
func LaunchEnabledPlugins(harness apigen.AgentType, claudeMount, agentConfigDir string) map[string]bool {
	merged := enabledPluginsMap(readFileOrEmpty(agentSettingsPath(agentConfigDir)))
	if harness == apigen.AgentTypeAgy {
		states := map[string]bool{}
		if strings.TrimSpace(claudeMount) != "" {
			shared, _ := os.ReadDir(filepath.Join(claudeMount, ".gemini", "config", "plugins"))
			for _, plugin := range shared {
				states[plugin.Name()] = false
			}
		}
		for id, on := range merged {
			if agyPlugin(id) {
				states[agyPluginName(id)] = on
			}
		}
		return states
	}
	maps.DeleteFunc(merged, func(id string, _ bool) bool { return agyPlugin(id) })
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

func errNoPlugins() error {
	return commands.NewInvalidCommandRequestError("Plugins are only supported by Claude Code and Antigravity")
}

func readFileOrEmpty(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}
