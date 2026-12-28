package workspacemode

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// Claude Code denies instead of asking where nobody watches the terminal, and only there (qits-5596).
func TestOnlyAnAgentWithoutAPersonDeniesPrompts(t *testing.T) {
	for name, tc := range map[string]struct {
		surface         apigen.AgentSurface
		standing, adhoc bool
		denies          bool
	}{
		"item agent":                {surface: apigen.AgentSurfaceTicketDispatch, denies: true},
		"item agent, none sent":     {denies: true},
		"worker":                    {surface: apigen.AgentSurfaceProjectAgent, standing: true, denies: true},
		"worker, none sent":         {standing: true, denies: true},
		"delivery desk":             {surface: apigen.AgentSurfaceProjectDelivery, standing: true, denies: true},
		"refinement room":           {surface: apigen.AgentSurfaceEpicChat, denies: true},
		"front desk":                {surface: apigen.AgentSurfaceProjectWork, standing: true},
		"UI builder":                {surface: apigen.AgentSurfaceProjectUiBuilder, standing: true},
		"ad-hoc, none sent":         {adhoc: true},
		"ad-hoc on a worker's":      {surface: apigen.AgentSurfaceProjectAgent, adhoc: true},
		"ad-hoc on an item agent's": {surface: apigen.AgentSurfaceTicketDispatch, adhoc: true},
	} {
		t.Run(name, func(t *testing.T) {
			rt, terminal, _ := adhocRuntime(t)
			req := adhocStart("one")
			req.Surface, req.Standing, req.Adhoc, req.Mode = tc.surface, tc.standing, tc.adhoc, apigen.AgentLaunchModeInteractive
			if !tc.adhoc {
				req.WorkID, req.EntityID, req.WrapperBranch = "qits-1", "qits-1", "ticket/qits-1"
			}
			if _, err := rt.Start(req); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(terminal.lastScript, `"permissions":{"denyInsteadOfPrompting":true}`); got != tc.denies {
				t.Errorf("denies %v, want %v: %s", got, tc.denies, terminal.lastScript)
			}
		})
	}
}
