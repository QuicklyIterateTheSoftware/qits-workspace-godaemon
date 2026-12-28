package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLookBack(t *testing.T) {
	const (
		text       = `{"type":"user","uuid":"u1","promptId":"p1","turnPromptId":"p1","promptSource":"typed","message":{"content":"say\\nthis"}}`
		next       = `{"type":"user","uuid":"u2","promptId":"p2","turnPromptId":"p2","promptSource":"typed","message":{"content":"next"}}`
		answer     = `{"type":"assistant","uuid":"a"}`
		subagents  = `{"type":"assistant","isSidechain":true}`
		stopped    = `{"type":"user","promptId":"p1","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`
		toolResult = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","content":"say this"}]}}`
		absorbed   = `{"type":"attachment","uuid":"u3","attachment":{"type":"queued_command","prompt":"say this"}}`
		marked     = `{"type":"attachment","uuid":"u4","attachment":{"type":"hook_additional_context","content":["see MARK"]}}`
		quotesMark = `{"type":"user","uuid":"u5","promptId":"p5","message":{"content":"see MARK"}}`
		summary    = `{"type":"user","uuid":"u6","promptId":"p6","isCompactSummary":true,"message":{"content":"they said: say this"}}`
		goal       = `{"type":"user","promptId":"p7","turnPromptId":"p7","message":{"content":"Goal set: x"}}`
		queued     = `{"type":"queue-operation","operation":"enqueue","content":"say this"}`
		dequeued   = `{"type":"queue-operation","operation":"dequeue"}`
	)
	found := Fate{Found: true, Whole: true, UUID: "u1", PromptID: "p1"}
	heard := found
	heard.Answered = true
	for name, tc := range map[string]struct {
		lines []string
		want  Fate
	}{
		"nothing":                     {nil, Fate{}},
		"no entry, no answer":         {[]string{next, "", "{", "7"}, Fate{}},
		"no entry, an answer":         {[]string{answer, next}, Fate{Answered: true}},
		"no entry, a subagent's":      {[]string{subagents}, Fate{}},
		"the entry":                   {[]string{answer, text}, found},
		"an answer":                   {[]string{text, answer}, heard},
		"a long line before":          {[]string{text, strings.Repeat("x", 1<<18), answer}, heard},
		"a subagent's answer":         {[]string{text, subagents}, found},
		"interrupted":                 {[]string{text, stopped}, heard},
		"answered in the next turn":   {[]string{text, next, answer}, found},
		"interrupted in the next":     {[]string{text, next, strings.Replace(stopped, "p1", "p2", 1)}, found},
		"a goal set in the turn":      {[]string{text, goal, answer}, heard},
		"sent once more":              {[]string{text, next, answer, strings.NewReplacer("u1", "u9", "p1", "p9").Replace(text)}, Fate{Found: true, Whole: true, UUID: "u9", PromptID: "p9"}},
		"sent once more and answered": {[]string{text, next, text, answer}, heard},
		"a tool's output":             {[]string{toolResult}, Fate{}},
		"absorbed":                    {[]string{toolResult, absorbed}, Fate{Found: true, Whole: true, UUID: "u3", PromptID: "p1"}},
		"the mark":                    {[]string{next, marked}, Fate{Found: true, UUID: "u4", PromptID: "p2"}},
		"the mark in a prompt":        {[]string{quotesMark}, Fate{}},
		"quoted by a summary":         {[]string{text, summary}, found},
		"queued":                      {[]string{queued}, Fate{Queued: true}},
		"no longer queued":            {[]string{queued, dequeued}, Fate{}},
		"queued once more":            {[]string{text, next, queued}, Fate{Found: true, Whole: true, UUID: "u1", PromptID: "p1", Queued: true}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			before := text + "\n" + answer + "\n"
			if err := os.WriteFile(path, []byte(before+strings.Join(tc.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := LookBack(path, int64(len(before)), "say this", "MARK"); got != tc.want {
				t.Fatalf("%+v, want %+v", got, tc.want)
			}
		})
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if got := LookBack(path, 0, "say this", ""); got != (Fate{}) {
		t.Fatalf("without a file: %+v", got)
	}
	if err := os.WriteFile(path, []byte(text+"\n"+marked+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LookBack(path, 1<<30, "say this", ""); got != found {
		t.Fatalf("a file that became shorter: %+v", got)
	}
}
