package codingagents

import (
	"encoding/json"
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

func TestLaunchRequestModelAndEffortOverrides(t *testing.T) {
	doc, err := ParseAgentConfigurationDocument(`{"version": 2, "surfaces": [{"configuration":
		{"surface": "project.agent", "harness": "CLAUDE", "model": "opus", "effort": "high", "permissionMode": "SKIP_PERMISSIONS"}}]}`, "test.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		configs    *AgentSurfaceConfigurations
		harness    apigen.AgentType
		model      string
		effort     string
		wantModel  string
		wantEffort string
	}{
		{
			name:       "claude explicit model and effort override surface",
			configs:    NewAgentSurfaceConfigurations(doc),
			harness:    apigen.AgentTypeClaude,
			model:      "sonnet",
			effort:     "medium",
			wantModel:  "sonnet",
			wantEffort: "medium",
		},
		{
			name:       "claude effort override keeps surface model",
			configs:    NewAgentSurfaceConfigurations(doc),
			harness:    apigen.AgentTypeClaude,
			effort:     "medium",
			wantModel:  "opus",
			wantEffort: "medium",
		},
		{
			name:       "claude unset falls back to surface",
			configs:    NewAgentSurfaceConfigurations(doc),
			harness:    apigen.AgentTypeClaude,
			wantModel:  "opus",
			wantEffort: "high",
		},
		{
			name:       "agy explicit model and effort",
			configs:    NewAgentSurfaceConfigurations(doc),
			harness:    apigen.AgentTypeAgy,
			model:      "gemini-4-neon",
			effort:     "medium",
			wantModel:  "gemini-4-neon",
			wantEffort: "medium",
		},
		{
			name:       "agy effort override does not inherit claude surface model",
			configs:    NewAgentSurfaceConfigurations(doc),
			harness:    apigen.AgentTypeAgy,
			effort:     "medium",
			wantModel:  "",
			wantEffort: "medium",
		},
		{
			name:       "agy unset falls back to harness default",
			configs:    NewAgentSurfaceConfigurations(doc),
			harness:    apigen.AgentTypeAgy,
			wantModel:  "",
			wantEffort: "",
		},
		{
			name:       "shipped claude effort only leaves model default",
			configs:    ShippedSurfaceConfigurations(),
			harness:    apigen.AgentTypeClaude,
			effort:     "medium",
			wantModel:  "",
			wantEffort: "medium",
		},
		{
			name:       "shipped claude unset leaves model and effort default",
			configs:    ShippedSurfaceConfigurations(),
			harness:    apigen.AgentTypeClaude,
			wantModel:  "",
			wantEffort: "",
		},
		{
			name:       "shipped agy explicit model and effort",
			configs:    ShippedSurfaceConfigurations(),
			harness:    apigen.AgentTypeAgy,
			model:      "gemini-4-neon",
			effort:     "medium",
			wantModel:  "gemini-4-neon",
			wantEffort: "medium",
		},
		{
			name:       "shipped agy unset leaves model and effort default",
			configs:    ShippedSurfaceConfigurations(),
			harness:    apigen.AgentTypeAgy,
			wantModel:  "",
			wantEffort: "",
		},
	}

	for _, tc := range cases {
		for _, mode := range []apigen.AgentLaunchMode{apigen.AgentLaunchModeChat, apigen.AgentLaunchModeInteractive} {
			t.Run(tc.name+"/"+mode.String(), func(t *testing.T) {
				cmds := newFakeAgentCommands()
				svc := NewAgentLaunchService(cmds, nil, nil, nil, fakeDefaults{configs: tc.configs}, nil, nil, "", 19002, "")
				_, err := svc.Launch(AgentLaunchRequest{
					Scope:            AgentMcpScopeRepository,
					Surface:          apigen.AgentSurfaceProjectAgent,
					Mode:             mode,
					AgentType:        tc.harness,
					Model:            tc.model,
					Effort:           tc.effort,
					AgyTermsAccepted: true,
				})
				if err != nil {
					t.Fatalf("Launch: %v", err)
				}
				var script, launchRecord string
				if mode == apigen.AgentLaunchModeInteractive {
					if len(cmds.launchedAgents) != 1 {
						t.Fatalf("launchedAgents = %d, want 1", len(cmds.launchedAgents))
					}
					script = cmds.launchedAgents[0].script
					launchRecord = cmds.launchedAgents[0].meta.LaunchRecord
				} else {
					if len(cmds.launchedChats) != 1 {
						t.Fatalf("launchedChats = %d, want 1", len(cmds.launchedChats))
					}
					script = cmds.launchedChats[0].script
					launchRecord = cmds.launchedChats[0].meta.LaunchRecord
				}
				var rec struct {
					Model  string `json:"model"`
					Effort string `json:"effort"`
				}
				if err := json.Unmarshal([]byte(launchRecord), &rec); err != nil {
					t.Fatalf("unmarshal LaunchRecord: %v", err)
				}
				if rec.Model != tc.wantModel || rec.Effort != tc.wantEffort {
					t.Errorf("record = (%q, %q), want (%q, %q)", rec.Model, rec.Effort, tc.wantModel, tc.wantEffort)
				}
				if tc.wantModel == "" {
					if strings.Contains(script, "--model ") {
						t.Errorf("expected no --model flag, got script: %s", script)
					}
				} else if want := "--model '" + tc.wantModel + "'"; !strings.Contains(script, want) {
					t.Errorf("expected %q in script: %s", want, script)
				}
				if tc.wantEffort == "" {
					if strings.Contains(script, "--effort ") {
						t.Errorf("expected no --effort flag, got script: %s", script)
					}
				} else if want := "--effort '" + tc.wantEffort + "'"; !strings.Contains(script, want) {
					t.Errorf("expected %q in script: %s", want, script)
				}
			})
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
