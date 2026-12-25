package codingagents

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func TestARefinementUsesAFastModelUnlessOneIsConfigured(t *testing.T) {
	for name, tc := range map[string]struct {
		harness         apigen.AgentType
		configured      string
		want, wantNever string
	}{
		"Claude Code":             {apigen.AgentTypeClaude, "", "--model 'haiku'", "--effort"},
		"Antigravity":             {apigen.AgentTypeAgy, "", "--model 'gemini-helium' --effort 'low'", ""},
		"Antigravity, blank":      {apigen.AgentTypeAgy, "  ", "--model 'gemini-helium' --effort 'low'", ""},
		"Antigravity, configured": {apigen.AgentTypeAgy, "gemini-4-neon-high", "--model 'gemini-4-neon-high'", "--effort"},
		"Kimi":                    {apigen.AgentTypeKimi, "", "", "--model"},
	} {
		t.Run(name, func(t *testing.T) {
			var script string
			runner := &fakeRunner{fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
				script = cmd[len(cmd)-1]
				return ProcessResult{Stdout: "Fix the login."}
			}}
			got, err := NewPromptRefinementService(runner, nil, fakeDefaults{agentType: tc.harness, refinementModel: tc.configured},
				t.TempDir(), t.TempDir()).Refine("uh fix the login", "")
			if err != nil || got != "Fix the login." {
				t.Fatalf("%q %v", got, err)
			}
			if !strings.Contains(script, tc.want) || tc.wantNever != "" && strings.Contains(script, tc.wantNever) {
				t.Fatalf("want %q and no %q in %s", tc.want, tc.wantNever, script)
			}
		})
	}
}
