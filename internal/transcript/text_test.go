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

func TestPromptLinesAgyUserInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	first := `{"step_index":0,"source":"user","type":"USER_INPUT","created_at":"2027-01-01T19:00:00Z","content":"<USER_REQUEST>\nfirst\n</USER_REQUEST>"}` + "\n"
	rest := `{"step_index":1,"source":"model","type":"PLANNER_RESPONSE","created_at":"2027-01-01T19:00:01Z","content":"ok"}` + "\n" +
		`{"step_index":2,"source":"tool","type":"GENERIC","created_at":"2027-01-01T19:00:02Z","content":"done"}` + "\n" +
		`{"step_index":3,"source":"system","type":"CHECKPOINT","created_at":"2027-01-01T19:00:03Z","content":""}` + "\n" +
		`{"step_index":4,"source":"user","type":"USER_INPUT","created_at":"2027-01-01T19:00:04Z","content":"<USER_REQUEST>\nsecond\n</USER_REQUEST>"}` + "\n"
	if err := os.WriteFile(path, []byte(first+rest), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := PromptLines(path, 0); len(got) != 2 || !strings.Contains(got[0], "first") || !strings.Contains(got[1], "second") {
		t.Fatalf("from 0: %q", got)
	}
	if got := PromptLines(path, int64(len(first))); len(got) != 1 || !strings.Contains(got[0], "second") {
		t.Fatalf("from offset: %q", got)
	}
}

func TestTextTakenAtAgyUserInput(t *testing.T) {
	since := time.Date(2027, 1, 1, 19, 9, 18, 727_000_000, time.UTC)

	sameSecond := `{"type":"USER_INPUT","created_at":"2027-01-01T19:09:18Z","content":"<USER_REQUEST>\n<q.n>Wait closed</q.n>\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nonly-in-meta\n</ADDITIONAL_METADATA>"}`
	if at, taken := TextTakenAt([]string{sameSecond}, "<q.n>Wait closed</q.n>", since); !taken || !at.Equal(since) {
		t.Fatalf("same-second USER_INPUT: got (%v, %v), want (%v, true)", at, taken, since)
	}
	if _, taken := TextTakenAt([]string{sameSecond}, "only-in-meta", since); taken {
		t.Fatal("text only inside ADDITIONAL_METADATA matched")
	}

	multiBlock := `{"type":"USER_INPUT","created_at":"2027-01-01T19:09:19Z","content":"<USER_REQUEST>\nfirst block\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nignored-meta\n</ADDITIONAL_METADATA>\n<USER_REQUEST>\nsecond block\n</USER_REQUEST>"}`
	wantNextSec := time.Date(2027, 1, 1, 19, 9, 19, 0, time.UTC)
	for _, wantText := range []string{"first block", "second block"} {
		if at, taken := TextTakenAt([]string{multiBlock}, wantText, since); !taken || !at.Equal(wantNextSec) {
			t.Fatalf("multi-block %q: got (%v, %v), want (%v, true)", wantText, at, taken, wantNextSec)
		}
	}
	if _, taken := TextTakenAt([]string{multiBlock}, "ignored-meta", since); taken {
		t.Fatal("ADDITIONAL_METADATA between USER_REQUEST blocks matched")
	}

	untagged := `{"type":"USER_INPUT","created_at":"2027-01-01T19:09:18Z","content":"plain untagged input"}`
	if at, taken := TextTakenAt([]string{untagged}, "plain untagged input", since); !taken || !at.Equal(since) {
		t.Fatalf("untagged fallback: got (%v, %v), want (%v, true)", at, taken, since)
	}

	for _, blank := range []string{
		`{"type":"USER_INPUT","created_at":"2027-01-01T19:09:19Z","content":"   \n\t "}`,
		`{"type":"USER_INPUT","created_at":"2027-01-01T19:09:19Z","content":"<USER_REQUEST>\n  \n</USER_REQUEST>"}`,
	} {
		if _, _, ok := parsePrompt(blank); ok {
			t.Fatalf("blank USER_INPUT was accepted: %s", blank)
		}
	}

	earlierSecond := `{"type":"USER_INPUT","created_at":"2027-01-01T19:09:17Z","content":"<USER_REQUEST>\nstale\n</USER_REQUEST>"}`
	if _, taken := TextTakenAt([]string{earlierSecond}, "stale", since); taken {
		t.Fatal("earlier-second whole-second created_at matched")
	}

	// Fallback to timestamp when created_at is absent; created_at wins when both exist.
	tsFallback := `{"type":"USER_INPUT","timestamp":"2027-01-01T19:09:19Z","content":"<USER_REQUEST>\nfallback\n</USER_REQUEST>"}`
	if at, taken := TextTakenAt([]string{tsFallback}, "fallback", since); !taken || !at.Equal(wantNextSec) {
		t.Fatalf("timestamp fallback: got (%v, %v), want (%v, true)", at, taken, wantNextSec)
	}
	bothTimes := `{"type":"USER_INPUT","timestamp":"2027-01-01T19:09:17Z","created_at":"2027-01-01T19:09:19Z","content":"<USER_REQUEST>\nboth\n</USER_REQUEST>"}`
	if at, taken := TextTakenAt([]string{bothTimes}, "both", since); !taken || !at.Equal(wantNextSec) {
		t.Fatalf("created_at precedence: got (%v, %v), want (%v, true)", at, taken, wantNextSec)
	}

	// Millisecond timestamps keep exact sub-second comparison.
	for _, ts := range []string{"2027-01-01T19:09:18.000Z", "2027-01-01T19:09:18.500Z", "2027-01-01T19:09:18.726Z"} {
		line := `{"type":"user","timestamp":"` + ts + `","message":{"content":"exact"}}`
		if _, taken := TextTakenAt([]string{line}, "exact", since); taken {
			t.Fatalf("sub-second timestamp %s before since matched", ts)
		}
	}
	exactLine := `{"type":"user","timestamp":"2027-01-01T19:09:18.727Z","message":{"content":"exact"}}`
	if at, taken := TextTakenAt([]string{exactLine}, "exact", since); !taken || !at.Equal(since) {
		t.Fatalf("exact millisecond match: got (%v, %v), want (%v, true)", at, taken, since)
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
