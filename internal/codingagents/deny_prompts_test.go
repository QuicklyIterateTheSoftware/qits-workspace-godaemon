package codingagents

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// The one --settings object has the key exactly where the launch asks for it, and then no hook tells of a
// dialog that never opens (qits-5596).
func TestDenyPromptsIsASettingBesideTheOthers(t *testing.T) {
	const session = "11111111-2222-4333-8444-555555555555"
	fake := newFakeAgentCommands()
	fake.ownsSession[session] = true
	svc := NewAgentLaunchService(fake, nil, nil, nil, nil, nil, nil, t.TempDir(), 1, "http://127.0.0.1:9/h")
	for name, req := range map[string]AgentLaunchRequest{
		"new":     {},
		"resumed": {ResumeSessionID: session},
		"forked":  {ResumeSessionID: session, Fork: true},
	} {
		for _, mode := range []apigen.AgentLaunchMode{apigen.AgentLaunchModeInteractive, apigen.AgentLaunchModeChat} {
			for _, deny := range []bool{true, false} {
				t.Run(name+" "+mode.String()+map[bool]string{true: " denies", false: " asks"}[deny], func(t *testing.T) {
					req.Scope, req.Surface, req.Mode = AgentMcpScopeRepository, apigen.AgentSurfaceTicketDispatch, mode
					req.AgentType, req.TrackActivity, req.DenyPrompts = apigen.AgentTypeClaude, true, deny
					if _, err := svc.Launch(req); err != nil {
						t.Fatal(err)
					}
					var script string
					if mode == apigen.AgentLaunchModeChat {
						script = fake.launchedChats[len(fake.launchedChats)-1].script
					} else {
						script = fake.launchedAgents[len(fake.launchedAgents)-1].script
					}
					if strings.Contains(script, " --resume ") != (name != "new") || strings.Contains(script, " --fork-session ") != (name == "forked") {
						t.Fatal(script)
					}
					settings := claudeSettings(t, script)
					permissions, has := settings["permissions"].(map[string]any)
					if has != deny || deny && (len(permissions) != 1 || permissions["denyInsteadOfPrompting"] != true) {
						t.Errorf("permissions %v", settings["permissions"])
					}
					if settings["attribution"] == nil {
						t.Errorf("no attribution in %v", settings)
					}
					hooks := settings["hooks"].(map[string]any)
					terminal := mode == apigen.AgentLaunchModeInteractive
					for event, want := range map[string]bool{"PermissionRequest": terminal && !deny, "PostToolBatch": terminal,
						"SubagentStop": terminal, "Notification": true, "PreToolUse": true} {
						if (hooks[event] != nil) != want {
							t.Errorf("hook %s: %v, want %v", event, hooks[event] != nil, want)
						}
					}
				})
			}
		}
	}
}

// claudeSettings is the one --settings object of a rendered launch.
func claudeSettings(t *testing.T, script string) map[string]any {
	t.Helper()
	if strings.Count(script, " --settings ") != 1 {
		t.Fatalf("not one --settings: %s", script)
	}
	_, rest, _ := strings.Cut(script, " --settings '")
	var settings map[string]any
	// The shell writes a quote inside single quotes as '\''.
	if err := json.NewDecoder(strings.NewReader(strings.ReplaceAll(rest, `'\''`, "'"))).Decode(&settings); err != nil {
		t.Fatalf("%v in %s", err, rest)
	}
	return settings
}
