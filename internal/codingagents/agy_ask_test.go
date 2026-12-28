package codingagents

import (
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// Without a person Antigravity's questions are refused, and no hook tells of a dialog that never opens.
func TestAntigravityAsksNobodyWhereNobodyIs(t *testing.T) {
	fake := newFakeAgentCommands()
	svc := NewAgentLaunchService(fake, nil, nil, nil, nil, nil, nil, t.TempDir(), 1, "http://127.0.0.1:9/h")
	for _, deny := range []bool{true, false} {
		req := AgentLaunchRequest{Scope: AgentMcpScopeRepository, Surface: apigen.AgentSurfaceTicketDispatch,
			Mode: apigen.AgentLaunchModeInteractive, AgentType: apigen.AgentTypeAgy, TrackActivity: true, DenyPrompts: deny,
			AgyTermsAccepted: true}
		if _, err := svc.Launch(req); err != nil {
			t.Fatal(err)
		}
		script := fake.launchedAgents[len(fake.launchedAgents)-1].script
		line := regexp.MustCompile(`(?m)^\( umask 077; printf '%s\\n' '(.*"qits-environment-guard".*)' > "\$HOME/.gemini/config/hooks.json" \)$`).FindStringSubmatch(script)
		if line == nil {
			t.Fatal(script)
		}
		var config map[string]struct {
			PreToolUse []struct {
				Matcher string
				Hooks   []struct{ Command string }
			}
		}
		if err := json.Unmarshal([]byte(strings.ReplaceAll(line[1], `'\''`, "'")), &config); err != nil {
			t.Fatal(err)
		}
		refuses := config["qits-no-questions"].PreToolUse
		if (len(refuses) == 1) != deny {
			t.Fatalf("deny %v: %+v", deny, refuses)
		}
		for _, tool := range []string{"ask_question", "ask_permission"} {
			told := regexp.MustCompile("^(" + config["qits-session-reporting"].PreToolUse[0].Matcher + ")$").MatchString(tool)
			if told == deny {
				t.Errorf("deny %v: the daemon is told of %s: %v", deny, tool, told)
			}
			if deny && !regexp.MustCompile("^("+refuses[0].Matcher+")$").MatchString(tool) {
				t.Errorf("%s is not refused", tool)
			}
		}
		if !deny {
			continue
		}
		var answer struct{ Decision, Reason string }
		out, err := exec.Command("bash", "-c", refuses[0].Hooks[0].Command).Output()
		if err != nil || json.Unmarshal(out, &answer) != nil || answer.Decision != "deny" || answer.Reason != AgyAskRefusal {
			t.Fatalf("%s %v", out, err)
		}
	}
}
