package codingagents

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// What Antigravity asks at its first start is answered for the owner only if they accepted the terms. Else a start that
// nobody watches is refused with that name, and a person's shows them the question (qits-5626).
func TestAntigravitysFirstStart(t *testing.T) {
	const asked = `{"consumerOnboardingComplete":false,"enterpriseOnboardingComplete":false,"onboardingComplete":false,"x":1}`
	const written = `{"consumerOnboardingComplete":true,"onboardingComplete":true}`
	for name, c := range map[string]struct {
		file             string // "" is none
		accepted, person bool
		refused          bool
		want             string // the file afterwards
	}{
		"nobody there":                 {"", false, false, true, ""},
		"nobody there, asked before":   {asked, false, false, true, asked},
		"nobody there, not to be read": {"{", false, false, true, "{"},
		"a person":                     {"", false, true, false, ""},
		"answered":                     {`{"onboardingComplete":true}`, false, false, false, `{"onboardingComplete":true}`},
		"accepted":                     {"", true, false, false, written},
		"accepted, for a person":       {"", true, true, false, written},
		"accepted, asked before": {asked, true, false, false,
			`{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":false,"onboardingComplete":true,"x":1}`},
		"accepted, not to be read": {"null", true, false, false, written},
		"accepted, answered":       {`{"onboardingComplete":true}`, true, false, false, `{"onboardingComplete":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			mount := t.TempDir()
			signInAgy(t, mount)
			file := filepath.Join(mount, ".gemini", "antigravity-cli", "cache", "onboarding.json")
			if c.file != "" {
				if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(c.file), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			ws := t.TempDir()
			svc := NewAgentLaunchService(newFakeAgentCommands(), NewAgentAuthStatus(&fakeRunner{}, mount, ws), nil, nil,
				fakeDefaults{agentType: apigen.AgentTypeAgy}, fakeMcpServers{}, nil, mount, 13337, "")
			_, err := svc.Launch(AgentLaunchRequest{Scope: AgentMcpScopeRepository, Surface: apigen.AgentSurfaceProjectAgent,
				Mode: apigen.AgentLaunchModeInteractive, AgentType: apigen.AgentTypeAgy, DenyPrompts: !c.person, AgyTermsAccepted: c.accepted})
			var terms *AgyTermsError
			if errors.As(err, &terms) != c.refused || !c.refused && err != nil ||
				c.refused && !strings.HasPrefix(err.Error(), "Antigravity asks for its terms") {
				t.Fatalf("the start: %v", err)
			}
			raw, _ := os.ReadFile(file)
			var got any
			if json.Unmarshal(raw, &got) == nil {
				raw, _ = json.Marshal(got)
			}
			if string(raw) != c.want {
				t.Errorf("the file has %s, want %s", raw, c.want)
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(file), "onboarding-*")); len(left) > 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}
