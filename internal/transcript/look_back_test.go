package transcript

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLookBack(t *testing.T) {
	const (
		text       = `{"type":"user","uuid":"u1","parentUuid":"a0","promptId":"p1","promptSource":"typed","message":{"content":"say\\nthis"}}`
		answer     = `{"type":"assistant","uuid":"a1","parentUuid":"u1"}`
		added      = `{"type":"attachment","uuid":"x1","parentUuid":"u1","attachment":{"type":"date"}}`
		subagents  = `{"type":"assistant","uuid":"a1","parentUuid":"u1","isSidechain":true}`
		opened     = `{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"model":"<synthetic>","content":[{"type":"text","text":"No response requested."}]}}`
		stopped    = `{"type":"user","uuid":"i1","parentUuid":"u1","promptId":"p1","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`
		next       = `{"type":"user","uuid":"u2","parentUuid":"a0","promptId":"p2","promptSource":"typed","message":{"content":"next"}}`
		shell      = `{"type":"user","uuid":"u2","parentUuid":"a0","promptId":"p2","message":{"content":"<bash-input>ls</bash-input>"}}`
		nextAnswer = `{"type":"assistant","uuid":"a2","parentUuid":"u2"}`
		toolResult = `{"type":"user","uuid":"t1","parentUuid":"a0","promptId":"p1","message":{"content":[{"type":"tool_result","content":"say this"}]}}`
		absorbed   = `{"type":"attachment","uuid":"u3","parentUuid":"t1","attachment":{"type":"queued_command","prompt":"say this"}}`
		marked     = `{"type":"attachment","uuid":"u4","parentUuid":"u2","attachment":{"type":"hook_additional_context","content":["see MARK"]}}`
		quotesMark = `{"type":"user","uuid":"u5","parentUuid":"a0","promptId":"p5","message":{"content":"see MARK"}}`
		summary    = `{"type":"user","uuid":"u6","parentUuid":"u1","promptId":"p6","isCompactSummary":true,"message":{"content":"they said: say this"}}`
		boundary   = `{"type":"system","uuid":"c1","parentUuid":null,"logicalParentUuid":"u1","subtype":"compact_boundary"}`
		goal       = `{"type":"user","uuid":"g1","parentUuid":"u1","promptId":"p7","message":{"content":"Goal set: x"}}`
		queued     = `{"type":"queue-operation","operation":"enqueue","content":"say this"}`
		dequeued   = `{"type":"queue-operation","operation":"dequeue"}`
		popAll     = `{"type":"queue-operation","operation":"popAll"}`
	)
	with := func(line string, pairs ...string) string { return strings.NewReplacer(pairs...).Replace(line) }
	var (
		// The first prompt of a conversation, and what still hangs below it when it was taken back.
		first      = with(text, `"a0"`, "null")
		firstNext  = with(next, "a0", "u1")
		firstShell = with(shell, "a0", "u1")
		// Two that waited, and begin one turn.
		waited = with(text, "typed", "queued")
		last   = with(next, "a0", "u1", "typed", "queued")
	)
	found := Fate{Found: true, Whole: true, UUID: "u1", PromptID: "p1"}
	foundOpened := found
	foundOpened.Opened = true
	firstFoundOpened := foundOpened
	firstFoundOpened.First = true
	heard := foundOpened
	heard.Answered = true
	firstHeard := heard
	firstHeard.First = true
	turn := heard
	turn.PromptID = "p2"
	firstTurn := turn
	firstTurn.First = true
	for name, tc := range map[string]struct {
		lines []string
		want  Fate
	}{
		"nothing":                       {nil, Fate{}},
		"no entry, no answer":           {[]string{next, "", "{", "7"}, Fate{}},
		"no entry, an answer":           {[]string{answer, next}, Fate{Answered: true, Opened: true}},
		"no entry, a subagent's":        {[]string{subagents}, Fate{}},
		"the entry":                     {[]string{answer, text}, foundOpened},
		"an answer":                     {[]string{text, answer}, heard},
		"an answer below what is added": {[]string{text, added, with(answer, "u1", "x1")}, heard},
		"a long line before":            {[]string{text, strings.Repeat("x", 1<<18), answer}, heard},
		"a subagent's answer":           {[]string{text, subagents}, found},
		"no answer, only opened again":  {[]string{text, opened}, found},
		"the late answer before it":     {[]string{text, with(answer, "u1", "a0")}, foundOpened},
		"interrupted":                   {[]string{text, stopped}, heard},
		"interrupted, below another":    {[]string{text, with(stopped, "u1", "gone")}, heard},
		"answered in the next turn":     {[]string{text, next, nextAnswer}, foundOpened},
		"interrupted in the next":       {[]string{text, next, with(stopped, "p1", "p2", "u1", "u2")}, foundOpened},
		"a shell line":                  {[]string{text, shell, nextAnswer}, foundOpened},
		"the first, answered":           {[]string{first, added, with(answer, "u1", "x1")}, firstHeard},
		"the first, then another":       {[]string{first, firstNext, nextAnswer}, firstFoundOpened},
		"the first, then a shell line":  {[]string{first, firstShell, nextAnswer}, firstFoundOpened},
		"the first, with its goal":      {[]string{first, goal, with(answer, "u1", "g1")}, firstHeard},
		"waited with another":           {[]string{waited, last, nextAnswer}, turn},
		"with a prompt typed later":     {[]string{waited, with(last, "queued", "typed"), nextAnswer}, turn},
		"the first, with another":       {[]string{with(waited, `"a0"`, "null"), last, nextAnswer}, firstTurn},
		"compacted, then answered":      {[]string{text, boundary, with(summary, "u1", "c1"), with(answer, "u1", "u6")}, heard},
		"a goal set in the turn":        {[]string{text, goal, with(answer, "u1", "g1")}, heard},
		"sent once more":                {[]string{text, next, nextAnswer, with(text, "u1", "u9", "p1", "p9")}, Fate{Found: true, Whole: true, UUID: "u9", PromptID: "p9", Opened: true}},
		"sent once more and answered":   {[]string{text, next, text, answer}, heard},
		"a tool's output":               {[]string{toolResult}, Fate{}},
		"absorbed":                      {[]string{toolResult, absorbed}, Fate{Found: true, Whole: true, UUID: "u3", PromptID: "p1"}},
		"the mark":                      {[]string{next, marked}, Fate{Found: true, UUID: "u4", PromptID: "p2"}},
		"the mark in a prompt":          {[]string{quotesMark}, Fate{}},
		"quoted by a summary":           {[]string{text, summary}, found},
		"queued":                        {[]string{queued}, Fate{Queued: true, Waited: true}},
		"no longer queued":              {[]string{queued, dequeued}, Fate{Waited: true}},
		"queued once more":              {[]string{text, next, queued}, Fate{Found: true, Whole: true, UUID: "u1", PromptID: "p1", Queued: true, Waited: true}},
		"answer before enqueue":         {[]string{answer, queued, dequeued}, Fate{Opened: true, Waited: true}},
		"answer while queued, dequeue":  {[]string{queued, answer, dequeued}, Fate{Opened: true, Waited: true}},
		"answer while queued, popAll":   {[]string{queued, answer, popAll}, Fate{Opened: true, Waited: true}},
		"answer after popAll":           {[]string{queued, popAll, answer}, Fate{Answered: true, Opened: true, Waited: true}},
		"answer after dequeue":          {[]string{queued, dequeued, answer}, Fate{Answered: true, Opened: true, Waited: true}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			before := text + "\n" + answer + "\n"
			if err := os.WriteFile(path, []byte(before+strings.Join(tc.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := LookBack(path, int64(len(before)), "say this", "MARK", false); got != tc.want {
				t.Fatalf("%+v, want %+v", got, tc.want)
			}
			for prompt, want := range map[string]bool{"p1": tc.want.Found && tc.want.Answered, "p2": slices.Contains(tc.lines, nextAnswer) || name == "interrupted in the next", "none": false} {
				if name == "sent once more" { // as p9
					continue
				}
				if got := TurnAnswered(path, int64(len(before)), prompt); got != want {
					t.Errorf("%s answered: %v, want %v", prompt, got, want)
				}
			}
		})
	}
	t.Run("unopened across offset", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		before := first + "\n"
		u2 := with(next, "a0", "u1")
		x2 := `{"type":"attachment","uuid":"x2","parentUuid":"u2","attachment":{"type":"hook_additional_context","content":["say this"]}}`
		b1 := `{"type":"user","uuid":"b1","parentUuid":"x2","promptId":"b1","message":{"content":"<bash-input>echo hi</bash-input>"}}`
		aB := `{"type":"assistant","uuid":"ab","parentUuid":"b1"}`
		if err := os.WriteFile(path, []byte(before+strings.Join([]string{u2, x2, b1, aB}, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := LookBack(path, int64(len(before)), "say this", "", true)
		want := Fate{Found: true, Whole: true, UUID: "x2", PromptID: "p2", Opened: true, First: true}
		if got != want {
			t.Fatalf("unopened=true: %+v, want %+v", got, want)
		}
		if opened := LookBack(path, int64(len(before)), "say this", "", false); !opened.Answered || opened.First {
			t.Fatalf("unopened=false: %+v", opened)
		}
		// Answered on the second prompt before the shell line: counts as answered.
		a2 := `{"type":"assistant","uuid":"a2","parentUuid":"x2"}`
		if err := os.WriteFile(path, []byte(before+strings.Join([]string{u2, x2, a2, with(b1, "x2", "a2"), aB}, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := LookBack(path, int64(len(before)), "say this", "", true); !got.Found || !got.Answered || !got.Opened || !got.First {
			t.Fatalf("answered before shell: %+v", got)
		}
		// An answer after offset before u2 opens the conversation so u2 is not first.
		a0 := `{"type":"assistant","uuid":"a0","parentUuid":"u1"}`
		if err := os.WriteFile(path, []byte(before+strings.Join([]string{a0, next, with(x2, "u2", "u2"), b1, aB}, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := LookBack(path, int64(len(before)), "say this", "", true); !got.Found || !got.Answered || !got.Opened || got.First {
			t.Fatalf("opened after offset: %+v", got)
		}
	})
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if got := LookBack(path, 0, "say this", "", false); got != (Fate{}) {
		t.Fatalf("without a file: %+v", got)
	}
	if err := os.WriteFile(path, []byte(text+"\n"+marked+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LookBack(path, 1<<30, "say this", "", false); got != found {
		t.Fatalf("a file that became shorter: %+v", got)
	}
}
