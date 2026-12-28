package codingagents

import (
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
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

func TestAnAntigravityFreshLaunchWithOpeningPromptTypesRemoteControlOnceIdle(t *testing.T) {
	doc, err := ParseAgentConfigurationDocument(`{"version":2,"surfaces":[
		{"surface":"project.agent","harness":"AGY","remoteControl":true,"permissionMode":"SKIP_PERMISSIONS"}]}`, "test")
	if err != nil {
		t.Fatal(err)
	}
	fcmd := newFakeAgentCommands()
	svc := NewAgentLaunchService(fcmd, nil, nil, nil, fakeDefaults{agentType: apigen.AgentTypeAgy, configs: NewAgentSurfaceConfigurations(doc)},
		nil, nil, t.TempDir(), 1, "")
	svc.StoreName("worker-12")()

	// Fresh interactive AGY launch with an opening prompt omits --remote-control, keeps --log-file,
	// and types /remote-control before /rename once the opening turn finishes.
	cmd, err := svc.LaunchInteractive(AgentLaunchRequest{
		Scope:          AgentMcpScopeRepository,
		Surface:        apigen.AgentSurfaceProjectAgent,
		AgentType:      apigen.AgentTypeAgy,
		InitialContext: "Run qits help guide",
	})
	if err != nil {
		t.Fatal(err)
	}
	launched := fcmd.launchedAgents[len(fcmd.launchedAgents)-1]
	if strings.Contains(launched.script, "--remote-control") {
		t.Fatalf("fresh AGY launch with -i must omit --remote-control:\n%s", launched.script)
	}
	if !strings.Contains(launched.script, "--log-file") {
		t.Fatalf("fresh AGY launch with -i must keep --log-file:\n%s", launched.script)
	}
	// SessionStart IDLE before BUSY (opening turn has not begun): nothing typed.
	svc.OnActivity(cmd.ID, "IDLE")
	if len(fcmd.guardedCalls) != 0 {
		t.Fatalf("typed before opening turn began: %q", fcmd.guardedCalls)
	}
	svc.OnActivity(cmd.ID, "BUSY")
	if len(fcmd.guardedCalls) != 0 {
		t.Fatalf("typed while busy: %q", fcmd.guardedCalls)
	}
	// Held for dialog on first IDLE: retries on next IDLE.
	fcmd.guardedResult = commands.GuardedInputHeldForDialog
	svc.OnActivity(cmd.ID, "IDLE")
	fcmd.guardedResult = commands.GuardedInputWritten
	svc.OnActivity(cmd.ID, "IDLE")
	svc.OnActivity(cmd.ID, "IDLE")
	want := []string{
		cmd.ID + ":" + RemoteControlCommand,
		cmd.ID + ":" + RemoteControlCommand,
		cmd.ID + ":" + RenameCommand + "worker-12",
	}
	if !slices.Equal(fcmd.guardedCalls, want) {
		t.Fatalf("got %q, want %q", fcmd.guardedCalls, want)
	}

	// Resumed interactive AGY launch with an opening prompt keeps --remote-control on CLI and
	// does not type /remote-control on IDLE (only /rename).
	const sid = "11111111-2222-3333-4444-555555555555"
	fcmd.ownsSession[sid] = true
	fcmd.guardedCalls = nil
	resumed, err := svc.LaunchInteractive(AgentLaunchRequest{
		Scope:           AgentMcpScopeRepository,
		Surface:         apigen.AgentSurfaceProjectAgent,
		AgentType:       apigen.AgentTypeAgy,
		ResumeSessionID: sid,
		InitialContext:  "carry on",
	})
	if err != nil {
		t.Fatal(err)
	}
	resumedLaunch := fcmd.launchedAgents[len(fcmd.launchedAgents)-1]
	if !strings.Contains(resumedLaunch.script, " --remote-control ") {
		t.Fatalf("resumed AGY launch must keep --remote-control:\n%s", resumedLaunch.script)
	}
	svc.OnActivity(resumed.ID, "BUSY")
	svc.OnActivity(resumed.ID, "IDLE")
	if !slices.Equal(fcmd.guardedCalls, []string{resumed.ID + ":" + RenameCommand + "worker-12"}) {
		t.Fatalf("resumed AGY launch calls = %q", fcmd.guardedCalls)
	}
}
