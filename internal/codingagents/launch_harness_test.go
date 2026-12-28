package codingagents

import (
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// Workers take turns between harnesses on one surface (qits-5618): the surface's
// model and effort are for its own harness, never for another one.
func TestASurfacesModelIsForItsOwnHarnessAlone(t *testing.T) {
	doc, err := ParseAgentConfigurationDocument(`{"version": 2, "surfaces": [{"configuration":
		{"surface": "project.agent", "harness": "CLAUDE", "model": "opus", "effort": "high", "permissionMode": "SKIP_PERMISSIONS"}}]}`, "test.json")
	if err != nil {
		t.Fatal(err)
	}
	s := NewAgentLaunchService(nil, nil, nil, nil, fakeDefaults{configs: NewAgentSurfaceConfigurations(doc)}, nil, nil, "", 19002, "")
	for harness, want := range map[apigen.AgentType][2]string{
		apigen.AgentTypeClaude: {"opus", "high"},
		apigen.AgentTypeAgy:    {"", ""},
		apigen.AgentTypeKimi:   {"", ""},
	} {
		r, err := s.RenderedInteractive(AgentMcpScopeProject, apigen.AgentSurfaceProjectAgent, "Go.", PinnedSession{CommandID: "c"}, harness, "", nil, "")
		if err != nil {
			t.Fatal(harness, err)
		}
		if got := [2]string{r.Record.Model, r.Record.Effort}; got != want {
			t.Errorf("%s runs %q, want %q", harness, got, want)
		}
	}
}
