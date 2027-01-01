package workspacemode

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// Claude Code denies instead of asking, also where a person works in the terminal (qits-5596, qits-5903).
func TestEveryClaudeAgentDeniesPrompts(t *testing.T) {
	for name, tc := range map[string]struct {
		surface         apigen.AgentSurface
		standing, adhoc bool
	}{
		"item agent":                {surface: apigen.AgentSurfaceTicketDispatch},
		"item agent, none sent":     {},
		"worker":                    {surface: apigen.AgentSurfaceProjectAgent, standing: true},
		"worker, none sent":         {standing: true},
		"refinement room":           {surface: apigen.AgentSurfaceEpicChat},
		"desk":                      {surface: apigen.AgentSurfaceProjectWork, standing: true},
		"refiner":                   {surface: apigen.AgentSurfaceProjectRefiner, standing: true},
		"UI builder (legacy)":       {surface: apigen.AgentSurfaceProjectUiBuilder, standing: true},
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
			if got := strings.Contains(terminal.lastScript, `"permissions":{"denyInsteadOfPrompting":true}`); !got {
				t.Errorf("it asks: %s", terminal.lastScript)
			}
		})
	}
}
