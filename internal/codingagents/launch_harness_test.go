package codingagents

import (
	"path/filepath"
	"strings"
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
		r, err := s.RenderedInteractive(AgentMcpScopeProject, apigen.AgentSurfaceProjectAgent, "Go.", PinnedSession{CommandID: "c"}, harness, nil, "")
		if err != nil {
			t.Fatal(harness, err)
		}
		if got := [2]string{r.Record.Model, r.Record.Effort}; got != want {
			t.Errorf("%s runs %q, want %q", harness, got, want)
		}
	}
}

// The plugins a surface disables are off in the harness that starts, whatever the shared volume says;
// a surface that disables none leaves the volume's as they are.
func TestASurfacesDisabledPluginsAreOffAtLaunch(t *testing.T) {
	doc, err := ParseAgentConfigurationDocument(`{"version": 2, "surfaces": [
		{"configuration": {"surface": "project.agent", "harness": "CLAUDE", "permissionMode": "PROMPT",
			"disabledPlugins": ["noisy@claude-plugins-official", "gdocs@antigravity-plugins-official"]}},
		{"configuration": {"surface": "project.work", "harness": "CLAUDE", "permissionMode": "PROMPT"}}]}`, "test.json")
	if err != nil {
		t.Fatal(err)
	}
	mount := t.TempDir()
	put(t, filepath.Join(mount, ".gemini", "config", "config.json"), `{"plugins":{"gdocs":{"enabled":true},"kept":{"enabled":true}}}`)
	put(t, filepath.Join(mount, ".claude", "settings.json"), `{"enabledPlugins":{"noisy@claude-plugins-official":true}}`)
	s := NewAgentLaunchService(nil, nil, nil, nil, fakeDefaults{configs: NewAgentSurfaceConfigurations(doc)}, nil, nil, mount, 19002, "")
	render := func(surface apigen.AgentSurface, harness apigen.AgentType, interactive bool) LaunchSpec {
		t.Helper()
		var r RenderedLaunch
		var err error
		if interactive {
			r, err = s.RenderedInteractive(AgentMcpScopeProject, surface, "Go.", PinnedSession{CommandID: "c"}, harness, nil, "")
		} else {
			r, err = s.RenderedChat(AgentMcpScopeProject, surface, PinnedSession{CommandID: "c"}, harness, nil, "")
		}
		if err != nil {
			t.Fatal(harness, err)
		}
		return r.Spec
	}
	for _, interactive := range []bool{true, false} {
		script := render(apigen.AgentSurfaceProjectAgent, apigen.AgentTypeClaude, interactive).Script
		if want := `"enabledPlugins":{"gdocs@antigravity-plugins-official":false,"noisy@claude-plugins-official":false}`; !strings.Contains(script, want) {
			t.Errorf("Claude Code, interactive %v: no %s in %s", interactive, want, script)
		}
		if script := render(apigen.AgentSurfaceProjectWork, apigen.AgentTypeClaude, interactive).Script; strings.Contains(script, "enabledPlugins") {
			t.Errorf("a surface that disables none: %s", script)
		}
	}
	sameJSON(t, agyConfigOf(t, render(apigen.AgentSurfaceProjectAgent, apigen.AgentTypeAgy, true), mount),
		`{"plugins":{"gdocs":{"enabled":false},"kept":{"enabled":true},"noisy":{"enabled":false}}}`)
}
