package codingagents

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	authProbeTimeout = 30 * time.Second
	// agyAuthTimeout is short, as each start waits for it: signed out, agy answers within a second.
	agyAuthTimeout = 5 * time.Second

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
	signedIn, _, err := s.Check(agentType)
	return signedIn, err
}

// Check is IsLoggedIn, and what to tell a person about the answer.
func (s *AgentAuthStatus) Check(agentType apigen.AgentType) (signedIn bool, detail string, err error) {
	info, statErr := os.Stat(s.workspaceRoot)
	if statErr != nil || !info.IsDir() {
		err = commands.NewCheckoutUnavailableError(
			"No checkout at " + s.workspaceRoot + " — the self-provision did not complete.")
		return false, "Could not be checked: " + err.Error(), err
	}
	why := "Nobody has signed in on the shared credential volume."
	switch agentType {
	case apigen.AgentTypeClaude:
		signedIn = s.probeClaude()
	case apigen.AgentTypeKimi:
		signedIn = s.probeKimi()
	case apigen.AgentTypeAgy:
		signedIn, why = s.probeAgy(why)
	}
	if signedIn {
		return true, "Signed in on the shared credential volume.", nil
	}
	return false, why + " Open the " + agentType.String() +
		" sign-in terminal to complete it once for every container on this volume.", nil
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

// probeAgy reads Antigravity's token file, and then asks agy itself: agy starts also with a login that no longer works, and
// fails at the first prompt (qits-5305).
func (s *AgentAuthStatus) probeAgy(nobody string) (bool, string) {
	if strings.TrimSpace(s.claudeMount) == "" {
		return false, nobody
	}
	dir := configDirFor(s.claudeMount, apigen.AgentTypeAgy)
	raw, err := os.ReadFile(filepath.Join(dir, "antigravity-oauth-token"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nobody
	}
	if err != nil {
		return false, "The Antigravity login on the shared credential volume cannot be read."
	}
	if _, err := os.Lstat(filepath.Join(dir, agyUnifiedSession)); err == nil {
		// Whether agy takes the unified login that it reads instead is not known here.
		if held, err := os.Stat(filepath.Join(dir, "antigravity-oauth-token-unified")); err != nil || held.Size() == 0 {
			return false, "The Antigravity login on the shared credential volume is not looked at, as " + agyUnifiedSession + " lies beside it."
		}
	}
	if works, why := agyLogin(raw, time.Now()); !works {
		return false, why
	}
	if s.agySaysSignedOut() {
		return false, "Antigravity itself says that it is not signed in, though there is a login on the shared credential volume."
	}
	return true, ""
}

// agySignedOut is what `agy models` says without a login that it takes, at once and offline (agy 1.6.4).
const agySignedOut = "Please sign in"

// agySaysSignedOut asks agy, as only it knows which login it takes (qits-5626). No answer in time is no such word: with
// a login that it takes it asks Google for the models.
func (s *AgentAuthStatus) agySaysSignedOut() bool {
	if s.processes == nil {
		return false
	}
	res, err := s.processes.Exec([]string{"agy", "models"}, s.workspaceRoot, map[string]string{"HOME": s.claudeMount}, agyAuthTimeout)
	return err == nil && !res.TimedOut && res.ExitCode != 0 && strings.Contains(res.Output(), agySignedOut)
}

// agyUnifiedSession is the empty file that agy leaves beside its token for the newer, unified sign-in. While it is
// there agy does not read antigravity-oauth-token, and starts signed out without a unified one (agy 1.6.4, qits-5626).
const agyUnifiedSession = "antigravity-oauth-token-unified-session"

// agyToken is the part of an OAuth token that tells whether it still works.
type agyToken struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
}

// agyStandInAuthMethod is the only auth_method with which agy takes a stand-in, which holds nothing but the token. agy
// starts signed out with another one, without one, and with a token that is not nested (seen with agy 1.6.4, qits-5626).
const agyStandInAuthMethod = "consumer"

// agyLogin tells whether agy can work with the token file raw at now, and if not, why. A token with a
// refresh token works on after its expiry, and so does the placeholder of a login that qits-egress
// holds, whatever its expiry says (qits-5265). One without an expiry does not expire.
func agyLogin(raw []byte, now time.Time) (bool, string) {
	var file struct {
		agyToken
		AuthMethod string    `json:"auth_method"`
		Token      *agyToken `json:"token"`
	}
	if json.Unmarshal(raw, &file) != nil {
		return false, "The Antigravity login on the shared credential volume cannot be read."
	}
	token := file.agyToken
	if file.Token != nil {
		token = *file.Token
	}
	standIn := token.AccessToken == ClaudeEgressPlaceholderToken || token.RefreshToken == ClaudeEgressPlaceholderToken
	switch {
	case (token.AccessToken != "" || token.RefreshToken != "") &&
		(file.Token == nil || file.AuthMethod == "" || (standIn && file.AuthMethod != agyStandInAuthMethod)):
		return false, "The Antigravity login on the shared credential volume is in a form that Antigravity does not read."
	case token.RefreshToken != "" || token.AccessToken == ClaudeEgressPlaceholderToken:
		return true, ""
	case token.AccessToken == "":
		return false, "The Antigravity login on the shared credential volume holds no token."
	case !token.Expiry.IsZero() && !token.Expiry.After(now):
		return false, "The Antigravity login expired at " + token.Expiry.UTC().Format(time.RFC3339) +
			" and holds no refresh token."
	}
	return true, ""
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

// IsAgyEgressPlaceholderCredentials reports whether raw Antigravity OAuth JSON
// carries qits-egress's placeholder token (nested or flat layout).
func IsAgyEgressPlaceholderCredentials(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	var root struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Token        *struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
	}
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return false
	}
	if root.Token != nil {
		return root.Token.AccessToken == ClaudeEgressPlaceholderToken ||
			root.Token.RefreshToken == ClaudeEgressPlaceholderToken
	}
	return root.AccessToken == ClaudeEgressPlaceholderToken ||
		root.RefreshToken == ClaudeEgressPlaceholderToken
}

// AgyLoginHeldByEgress reads <claudeMount>/.gemini/antigravity-cli/antigravity-oauth-token(-unified)
// and reports whether it carries qits-egress's placeholder token (qits-5265).
func AgyLoginHeldByEgress(claudeMount string) bool {
	if strings.TrimSpace(claudeMount) == "" {
		return false
	}
	dir := configDirFor(claudeMount, apigen.AgentTypeAgy)
	for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if IsAgyEgressPlaceholderCredentials(string(raw)) {
			return true
		}
	}
	return false
}
