package codingagents

import (
	"regexp"
	"strings"
	"testing"
)

// Only a session that a person can answer has dialogs. The tools are named as agy 1.6.4 names them.
func TestAgyReportsTheCallsThatMayOpenADialog(t *testing.T) {
	const url = "http://127.0.0.1:9/hooks/claude-code?commandId=c"
	agent := func(skip bool) CodingAgent {
		a := NewAgyCodeAgent().SessionReporting(url).ActivityTracking(true)
		if skip {
			a.SkipPermissions()
		}
		return a
	}
	for name, c := range map[string]struct {
		render         func() (LaunchSpec, error)
		matches, skips []string
	}{
		"skips permissions": {agent(true).Start, []string{"ask_question", "ask_permission", "call_mcp_tool"}, []string{"run_command", "read_file"}},
		"asks":              {agent(false).Start, []string{"ask_question", "call_mcp_tool", "run_command", "edit_file"}, nil},
		"chat":              {agent(true).Chat, nil, nil},
		"run":               {func() (LaunchSpec, error) { return agent(true).Run("hi") }, nil, nil},
	} {
		spec, err := c.render()
		if err != nil {
			t.Fatal(err)
		}
		hooks := agyHooks(t, spec.Script)
		for _, event := range []string{"PreToolUse", "PostToolUse"} {
			groups := hooks["qits-session-reporting"][event]
			if c.matches == nil {
				if len(groups) != 0 {
					t.Errorf("%s: %s %v", name, event, groups)
				}
				continue
			}
			if len(groups) != 1 {
				t.Fatalf("%s: %s %v", name, event, groups)
			}
			if command := groups[0]["hooks"].([]any)[0].(map[string]any)["command"].(string); !strings.Contains(command, url) {
				t.Errorf("%s: %s runs %q", name, event, command)
			}
			matcher := regexp.MustCompile("^(?:" + groups[0]["matcher"].(string) + ")$")
			for _, tool := range c.matches {
				if !matcher.MatchString(tool) {
					t.Errorf("%s: %s misses %s", name, event, tool)
				}
			}
			for _, tool := range c.skips {
				if matcher.MatchString(tool) {
					t.Errorf("%s: %s takes %s", name, event, tool)
				}
			}
		}
	}
}
