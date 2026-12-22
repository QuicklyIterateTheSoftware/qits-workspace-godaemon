package codingagents

import (
	"strings"
	"testing"
)

func TestSkipInitialPromptLeavesOutTheConfiguredFirstTurn(t *testing.T) {
	svc := NewAgentLaunchService(newFakeAgentCommands(), nil, nil, nil, nil, nil, nil, t.TempDir(), 1, "")
	cfg := AgentSurfaceConfiguration{InitialPrompt: "Start working."}
	for _, tc := range []struct {
		req  AgentLaunchRequest
		want string
	}{
		{AgentLaunchRequest{}, "Start working."},
		{AgentLaunchRequest{InitialContext: "Hi."}, "Start working.|Hi."},
		{AgentLaunchRequest{SkipInitialPrompt: true}, ""},
		{AgentLaunchRequest{SkipInitialPrompt: true, InitialContext: "Hi."}, "Hi."},
	} {
		if got := strings.Join(svc.openingTurns(cfg, tc.req), "|"); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.req, got, tc.want)
		}
	}
}

func TestAnEntityIDGivenLaterNamesTheSession(t *testing.T) {
	svc := NewAgentLaunchService(newFakeAgentCommands(), nil, nil, nil, nil, nil, nil, t.TempDir(), 1, "")
	if got := svc.sessionName(containerEntityKey, "workspace.agent"); got != "qits workspace.agent" {
		t.Fatalf("got %q", got)
	}
	svc.SetEntityForKey("", "qits-7", EntityFacts{Title: "One"})
	svc.SetEntity(EntityFacts{Title: "Two"}) // keeps the id
	if got := svc.sessionName(containerEntityKey, "workspace.agent"); got != "qits-7 Two" {
		t.Fatalf("got %q", got)
	}
}
