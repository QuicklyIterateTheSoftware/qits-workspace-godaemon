package codingagents

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// An Antigravity launch carries no name: a work agent's is typed at its first idle prompt, and again
// when the work item is retitled. A person's terminal is left to workspacemode/session_name.go, and
// without Remote Control nobody sees the name.
func TestAnAntigravityWorkSessionIsNamedAtItsFirstIdlePrompt(t *testing.T) {
	doc, err := ParseAgentConfigurationDocument(`{"version":2,"surfaces":[
		{"surface":"workspace.agent","harness":"AGY","remoteControl":true,"permissionMode":"SKIP_PERMISSIONS"},
		{"surface":"workspace.chat","harness":"AGY","remoteControl":false,"permissionMode":"SKIP_PERMISSIONS"}]}`, "test")
	if err != nil {
		t.Fatal(err)
	}
	fcmd := newFakeAgentCommands()
	svc := NewAgentLaunchService(fcmd, nil, nil, nil, fakeDefaults{agentType: apigen.AgentTypeAgy, configs: NewAgentSurfaceConfigurations(doc)},
		nil, nil, t.TempDir(), 1, "")
	launch := func(surface apigen.AgentSurface, personLed bool) string {
		t.Helper()
		cmd, err := svc.LaunchInteractive(AgentLaunchRequest{Scope: AgentMcpScopeRepository, Surface: surface,
			AgentType: apigen.AgentTypeAgy, PersonLed: personLed})
		if err != nil {
			t.Fatal(err)
		}
		return cmd.ID
	}
	id := launch(apigen.AgentSurfaceWorkspaceAgent, false)
	first := id + ":" + RenameCommand + svc.sessionName(containerEntityKey, "workspace.agent")
	svc.OnActivity(id, "BUSY")
	if len(fcmd.guardedCalls) != 0 {
		t.Fatalf("typed before the prompt: %q", fcmd.guardedCalls)
	}
	svc.OnActivity(id, "IDLE")
	svc.OnActivity(id, "IDLE")
	if !slices.Equal(fcmd.guardedCalls, []string{first}) {
		t.Fatalf("%q, want %q", fcmd.guardedCalls, first)
	}
	svc.SetEntityForKey(containerEntityKey, "qits-1", EntityFacts{Title: "Fix the login"})
	second := id + ":" + RenameCommand + svc.sessionName(containerEntityKey, "workspace.agent")
	if second == first || !slices.Equal(fcmd.guardedCalls, []string{first, second}) {
		t.Fatalf("%q, want %q too", fcmd.guardedCalls, second)
	}
	for _, other := range []string{launch(apigen.AgentSurfaceWorkspaceAgent, true), launch(apigen.AgentSurfaceWorkspaceChat, false)} {
		svc.OnActivity(other, "IDLE")
	}
	if len(fcmd.guardedCalls) != 2 {
		t.Fatalf("%q", fcmd.guardedCalls)
	}
}
