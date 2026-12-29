package codingagents

import (
	"encoding/json"
	"fmt"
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
	// AgyPluginMarketplace is Google's own Antigravity plugin marketplace. agy knows it once signed in.
	AgyPluginMarketplace = "antigravity-plugins-official"

	pluginInstallTimeout = 2 * time.Minute
)

var pluginIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// AgentPluginService installs and lists the plugins of Claude Code and Antigravity on the shared
// credential volume.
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

// marketplace is the marketplace the workspace's harness installs from, "" when it has no plugins.
func (s *AgentPluginService) marketplace() string {
	if s.defaults == nil {
		return ""
	}
	switch s.defaults.DefaultAgentType() {
	case apigen.AgentTypeClaude:
		return PluginMarketplace
	case apigen.AgentTypeAgy:
		return AgyPluginMarketplace
	}
	return ""
}

// ListInstalled returns the harness's plugins on the shared volume: those Claude Code's settings.json
// records, or those agy lists, by their bare name, as agy does not say where one came from.
func (s *AgentPluginService) ListInstalled() ([]InstalledPluginDTO, error) {
	switch s.marketplace() {
	case PluginMarketplace:
		return s.installed(), nil
	case AgyPluginMarketplace:
		return s.agyInstalled()
	}
	return nil, errNoPlugins()
}

// Install installs pluginID from the harness's marketplace onto the shared volume and returns the
// refreshed installed list.
func (s *AgentPluginService) Install(pluginID string) ([]InstalledPluginDTO, error) {
	marketplace := s.marketplace()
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
	return s.ListInstalled()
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

func (s *AgentPluginService) installed() []InstalledPluginDTO {
	return ParseEnabledPlugins(readFileOrEmpty(s.settingsPath()))
}

func (s *AgentPluginService) settingsPath() string {
	return sharedSettingsPath(s.claudeMount)
}

func sharedSettingsPath(claudeMount string) string {
	return filepath.Join(claudeMount, ".claude", "settings.json")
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
