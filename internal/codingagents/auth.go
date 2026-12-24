package codingagents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	authProbeTimeout = 30 * time.Second

	// ClaudeEgressPlaceholderToken is written to .credentials.json when qits-egress
	// holds the real Claude OAuth login for this node.
	ClaudeEgressPlaceholderToken = "qits-egress-placeholder"
)

// AgentAuthStatus checks whether a coding agent has a usable login on the
// shared credential volume.
type AgentAuthStatus struct {
	processes     ProcessRunner
	claudeMount   string
	workspaceRoot string
}

// NewAgentAuthStatus constructs an AgentAuthStatus.
func NewAgentAuthStatus(processes ProcessRunner, claudeMount, workspaceRoot string) *AgentAuthStatus {
	return &AgentAuthStatus{
		processes:     processes,
		claudeMount:   claudeMount,
		workspaceRoot: workspaceRoot,
	}
}

// IsLoggedIn reports whether agentType is signed in on the shared credential volume.
func (s *AgentAuthStatus) IsLoggedIn(agentType apigen.AgentType) (bool, error) {
	info, err := os.Stat(s.workspaceRoot)
	if err != nil || !info.IsDir() {
		return false, commands.NewCheckoutUnavailableError(
			"No checkout at " + s.workspaceRoot + " — the self-provision did not complete.")
	}
	switch agentType {
	case apigen.AgentTypeClaude:
		return s.probeClaude(), nil
	case apigen.AgentTypeKimi:
		return s.probeKimi(), nil
	case apigen.AgentTypeAgy:
		return s.probeAgy(), nil
	default:
		return false, nil
	}
}

func (s *AgentAuthStatus) probeClaude() bool {
	if s.processes == nil {
		return false
	}
	res, err := s.processes.Exec(
		[]string{"claude", "auth", "status"},
		s.workspaceRoot,
		map[string]string{"HOME": s.claudeMount},
		authProbeTimeout,
	)
	if err != nil || res.TimedOut {
		return false
	}
	return ParseClaudeLoggedIn(res.ExitCode, res.Output())
}

func (s *AgentAuthStatus) probeKimi() bool {
	if s.processes == nil {
		return false
	}
	kimiHome := filepath.Join(s.claudeMount, ".kimi-code")
	res, err := s.processes.Exec(
		[]string{
			"bash",
			"-c",
			`test -f "$KIMI_CODE_HOME/credentials" || test -f "$KIMI_CODE_HOME/credentials/kimi-code.json"`,
		},
		s.workspaceRoot,
		map[string]string{"KIMI_CODE_HOME": kimiHome},
		authProbeTimeout,
	)
	if err != nil || res.TimedOut {
		return false
	}
	return res.ExitCode == 0
}

func (s *AgentAuthStatus) probeAgy() bool {
	if s.processes == nil {
		return false
	}
	res, err := s.processes.Exec(
		[]string{
			"bash",
			"-c",
			`test -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified" || test -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"`,
		},
		s.workspaceRoot,
		map[string]string{"HOME": s.claudeMount},
		authProbeTimeout,
	)
	if err != nil || res.TimedOut {
		return false
	}
	return res.ExitCode == 0
}

// ParseClaudeLoggedIn parses `claude auth status` JSON output, falling back to exit code.
func ParseClaudeLoggedIn(exitCode int, output string) bool {
	if strings.Contains(output, `"loggedIn"`) {
		compact := strings.ReplaceAll(output, " ", "")
		return strings.Contains(compact, `"loggedIn":true`)
	}
	return exitCode == 0
}

// IsEgressPlaceholderCredentials reports whether credentialsJson contains
// qits-egress's placeholder accessToken.
func IsEgressPlaceholderCredentials(credentialsJSON string) bool {
	if strings.TrimSpace(credentialsJSON) == "" {
		return false
	}
	var root struct {
		ClaudeAiOauth *struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(credentialsJSON), &root); err != nil {
		return false
	}
	return root.ClaudeAiOauth != nil && root.ClaudeAiOauth.AccessToken == ClaudeEgressPlaceholderToken
}

// ClaudeLoginHeldByEgress reads <claudeMount>/.claude/.credentials.json and reports
// whether it carries qits-egress's placeholder token.
func ClaudeLoginHeldByEgress(claudeMount string) bool {
	if strings.TrimSpace(claudeMount) == "" {
		return false
	}
	path := filepath.Join(configDirFor(claudeMount, apigen.AgentTypeClaude), ".credentials.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return IsEgressPlaceholderCredentials(string(raw))
}
