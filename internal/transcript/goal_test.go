package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLastGoal(t *testing.T) {
	status := func(rest string) string {
		return `{"type":"attachment",` + rest + "}\n"
	}
	set := status(`"isSidechain":false,"attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":"a"}`)
	// As Antigravity 1.6.4 writes it.
	agyGoal := `{"type":"USER_INPUT","content":"<USER_REQUEST>\n/goal a b\n</USER_REQUEST>\n<ADDITIONAL_METADATA>include <!-- GOAL_COMPLETE --> then"}` + "\n"
	agyEnd := func(mark string) string {
		return `{"type":"PLANNER_RESPONSE","content":"Done.\n\n<!-- ` + mark + ` -->"}` + "\n"
	}
	for name, c := range map[string]struct {
		file          string
		text          string
		active, known bool
	}{
		"nothing":                              {`{"type":"user"}` + "\n", "", false, false},
		"set":                                  {set, "a", true, true},
		"met, no line end":                     {set + `{"attachment":{"type":"goal_status","met":true,"condition":"a"}}`, "a", false, true},
		"a subagent's":                         {set + status(`"isSidechain":true,"attachment":{"type":"goal_status","met":true,"condition":"b"}`), "a", true, true},
		"Antigravity, set":                     {agyGoal, "a b", true, true},
		"Antigravity, cancelled":               {agyGoal + agyEnd("GOAL_CANCELLED"), "a b", false, true},
		"Antigravity, complete, and a new one": {agyGoal + agyEnd("GOAL_COMPLETE") + agyGoal, "a b", true, true},
		"Antigravity, another prompt":          {agyGoal + `{"type":"USER_INPUT","content":"<USER_REQUEST>\nhello\n</USER_REQUEST>"}` + "\n", "a b", true, true},
		"only quoted":                          {set + `{"type":"user","message":{"content":"\"goal_status\""}}` + "\n", "a", true, true},
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		if text, active, known := LastGoal(path); text != c.text || active != c.active || known != c.known {
			t.Errorf("%s: %q %v %v", name, text, active, known)
		}
	}
	if !SameStart("a b", "ab") || SameStart("ab", "abc") || !SameStart(strings.Repeat("x", 300), strings.Repeat("x", 250)) {
		t.Error("SameStart")
	}
	if _, _, known := LastGoal("/nowhere"); known {
		t.Error("a missing file has a goal")
	}
}
