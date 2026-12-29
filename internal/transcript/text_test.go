package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContainsText(t *testing.T) {
	text := "Run the guide.\n\nThen\tread C:\\new " + strings.Repeat("0123456789 ", 60) + "END"
	typed := strings.ReplaceAll(strings.ReplaceAll(text, "\t", " "), "\n", `\n`)
	for name, tc := range map[string]struct {
		prompt, text string
		want         bool
	}{
		"as it is":              {text, text, true},
		"typed":                 {typed, text, true},
		"behind something else": {"An initial prompt.\n\n" + text, text, true},
		"pasted":                {"\n\n<pasted_content id=\"1415\">\n" + typed + "\n</pasted_content>", text, true},
		"pasted from inside a word": {typed[:5] + "\n\n<pasted_content id=\"2\">\n" + typed[5:] + "\n</pasted_content>",
			text, true},
		"a control character is not typed": {"ab", "a\x1bb", true},
		"without its beginning":            {typed[512:], text, false},
		"without its end":                  {typed[:512], text, false},
		"another text":                     {"hello", text, false},
		"nothing to look for":              {"hello", " \n", false},
	} {
		if got := ContainsText(tc.prompt, tc.text); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestTextTakenAtAndQueued(t *testing.T) {
	since := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	user := `{"type":"user","timestamp":"2026-12-22T18:00:01.500Z","message":{"content":"say\\nthis twice"}}`
	absorbed := `{"type":"attachment","timestamp":"2026-12-22T18:00:02.000Z","attachment":{"type":"queued_command","prompt":[{"type":"text","text":"say this twice"}]}}`
	handed := `{"type":"attachment","timestamp":"2026-12-22T18:00:02.000Z","attachment":{"type":"hook_additional_context","content":["A message:\nsay\nthis twice"]}}`
	queued := `{"type":"queue-operation","operation":"enqueue","content":"say this twice"}`
	for _, line := range []string{user, absorbed, handed} {
		if at, taken := TextTakenAt([]string{"", queued, line}, "say\nthis twice", since); !taken || at.Before(since) {
			t.Errorf("%s: %v %v", line, at, taken)
		}
		if _, taken := TextTakenAt([]string{line}, "say this twice", since.Add(time.Minute)); taken {
			t.Errorf("an older prompt counts: %s", line)
		}
	}
	if _, taken := TextTakenAt([]string{queued, strings.Replace(user, "say", "", 1)}, "say this twice", since); taken {
		t.Error("a queued or a cut text counts as taken")
	}
	if at, taken := TextTakenAt([]string{`{"type":"user","message":{"content":"say this twice"}}`}, "say this twice", since); !taken || !at.IsZero() {
		t.Errorf("without a time: %v %v", at, taken)
	}
	if !TextQueued([]string{queued}, "say\nthis twice") || TextQueued([]string{queued, `{"type":"queue-operation","operation":"dequeue"}`}, "say this twice") {
		t.Error("queued")
	}
}

func TestPromptLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if PromptLines(path, 0) != nil || Size(path) != 0 || Size(filepath.Dir(path)) != 0 {
		t.Fatal("there is no file yet")
	}
	first, second := `{"type":"user","n":1}`+"\n", `{"type":"assistant"}`+"\n"+`{"type":"user","n":2}`+"\n"
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := PromptLines(path, int64(len(first))); len(got) != 1 || !strings.Contains(got[0], `"n":2`) {
		t.Fatalf("%q", got)
	}
	if got := PromptLines(path, Size(path)); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	if got := PromptLines(path, 1<<30); len(got) != 2 {
		t.Fatalf("a file that was replaced: %q", got)
	}
}

func TestHasPromptID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if HasPromptID(path, 0, "p1") {
		t.Fatal("missing file matched")
	}
	first := `{"type":"user","promptId":"p1","message":{"content":"first"}}` + "\n"
	sidechain := `{"type":"user","promptId":"p-side","isSidechain":true,"message":{"content":"sub"}}` + "\n"
	mentioned := `{"type":"user","promptId":"p2","message":{"content":"mentions p-other"}}` + "\n"
	longPad := strings.Repeat("x", 70000)
	longLine := `{"type":"user","promptId":"p-long","message":{"content":"` + longPad + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(first+sidechain+mentioned+longLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if HasPromptID(path, 0, "") {
		t.Fatal("empty promptID matched")
	}
	if !HasPromptID(path, 0, "p1") {
		t.Fatal("p1 not found from start")
	}
	if HasPromptID(path, int64(len(first)), "p1") {
		t.Fatal("p1 found after its offset")
	}
	if !HasPromptID(path, int64(len(first)), "p2") {
		t.Fatal("p2 not found after offset")
	}
	if HasPromptID(path, 0, "p-side") {
		t.Fatal("sidechain promptId matched")
	}
	if HasPromptID(path, 0, "p-other") {
		t.Fatal("promptId mentioned only in content matched")
	}
	if !HasPromptID(path, int64(len(first)), "p-long") {
		t.Fatal("long line promptId not found")
	}
	if !HasPromptID(path, 1<<30, "p1") {
		t.Fatal("shrunk file did not rewind to start")
	}
}
