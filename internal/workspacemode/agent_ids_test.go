package workspacemode

import "testing"

func TestValidAgentID(t *testing.T) {
	if !ValidAgentID("agent_1.2-3") || ValidAgentID("../bad") || ValidAgentID("") {
		t.Error("ValidAgentID mismatch")
	}
}
