package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var (
	pastedTag     = regexp.MustCompile(`</?pasted_content\b[^>]*>`)
	agyGoalEnd    = regexp.MustCompile(`<!--\s*GOAL_(COMPLETE|CANCELLED)\s*-->`)
	textUnwritten = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x9f]`)
)

// plain is what two copies of one text have in common: no paste tags, no control characters, no white
// space, and no literal \n, which is how a newline is typed. A tag comes with newlines of its own, also
// inside a word, so white space is dropped and not folded.
func plain(text string) string {
	text = pastedTag.ReplaceAllString(text, "")
	text = textUnwritten.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, `\n`, "")
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

// ContainsText reports whether prompt has the whole of text, however it was typed or pasted.
func ContainsText(prompt, text string) bool {
	want := plain(text)
	return want != "" && strings.Contains(plain(prompt), want)
}

// TextTakenAt returns when the session took a prompt that has the whole of text, looking only at
// prompts recorded at or after since. Whole-second timestamps (such as Antigravity's created_at)
// compare at second granularity and clamp to since when recorded in the same wall-clock second.
// A line without a readable time counts, with the zero time.
func TextTakenAt(lines []string, text string, since time.Time) (at time.Time, taken bool) {
	for _, line := range lines {
		prompt, ts, ok := parsePrompt(line)
		if !ok || !ContainsText(prompt, text) {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return time.Time{}, true
		}
		if !strings.Contains(ts, ".") {
			if !at.Before(since.Truncate(time.Second)) {
				if at.Before(since) {
					at = since
				}
				return at, true
			}
			continue
		}
		if !at.Before(since) {
			return at, true
		}
	}
	return time.Time{}, false
}

// TextQueued is HarnessQueued for a whole text instead of a marker.
func TextQueued(lines []string, text string) bool {
	return harnessQueued(lines, func(prompt string) bool { return ContainsText(prompt, text) })
}

// Size is the length of a session file, 0 when there is none.
func Size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	return info.Size()
}

// HasPromptID reports whether a main-chain entry with promptID appears in path after offset. A file that
// became shorter is read from its start.
func HasPromptID(path string, offset int64, promptID string) bool {
	if promptID == "" {
		return false
	}
	size := Size(path)
	if size == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if offset > size {
		offset = 0
	}
	in := bufio.NewReaderSize(io.NewSectionReader(f, offset, size-offset), 1<<16)
	var line []byte
	for err == nil {
		line = line[:0]
		var part []byte
		for part, err = in.ReadSlice('\n'); ; part, err = in.ReadSlice('\n') {
			line = append(line, part...)
			if !errors.Is(err, bufio.ErrBufferFull) {
				break
			}
		}
		if !bytes.Contains(line, []byte(`"promptId"`)) {
			continue
		}
		var entry struct {
			PromptID    string `json:"promptId"`
			IsSidechain bool   `json:"isSidechain"`
		}
		if json.Unmarshal(line, &entry) == nil && !entry.IsSidechain && entry.PromptID == promptID {
			return true
		}
	}
	return false
}

// PromptLines reads the lines after offset that can tell about a prompt: user lines, Antigravity
// USER_INPUT lines, attachments and queue operations. A file that became shorter is read from its start.
func PromptLines(path string, offset int64) []string {
	size := Size(path)
	if size == 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if offset > size {
		offset = 0
	}
	raw, err := io.ReadAll(io.NewSectionReader(f, offset, size-offset))
	if err != nil {
		return nil
	}
	var lines []string
	for line := range bytes.Lines(raw) {
		if bytes.Contains(line, []byte(`"user"`)) || bytes.Contains(line, []byte(`"USER_INPUT"`)) ||
			bytes.Contains(line, []byte(`queued_command`)) ||
			bytes.Contains(line, []byte(`queue-operation`)) || bytes.Contains(line, []byte(`hook_additional_context`)) {
			lines = append(lines, string(line))
		}
	}
	return lines
}

// SameText reports whether two copies are of one text, however each was typed or pasted.
func SameText(a, b string) bool { return plain(a) == plain(b) }

// SameStart is SameText for a long text of which a session file may have only the start.
func SameStart(a, b string) bool {
	const most = 200
	a, b = plain(a), plain(b)
	return a[:min(len(a), most)] == b[:min(len(b), most)]
}

// LastGoal is what a session file has last of the session's goal: the goal's text, and whether the harness still
// works on it. Claude Code writes that when a goal is set, after each check, and when it is met or cleared, whoever
// did that. Antigravity has the prompt that set it, and its agent's mark at the end. known is false when the file
// has nothing of a goal.
func LastGoal(path string) (text string, active, known bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	for r := bufio.NewReaderSize(f, 1<<20); ; {
		line, err := r.ReadBytes('\n')
		switch {
		case bytes.Contains(line, []byte(`"USER_INPUT"`)), bytes.Contains(line, []byte("GOAL_C")):
			var entry struct{ Type, Content string }
			if json.Unmarshal(line, &entry) != nil {
				break
			}
			if said, ok := strings.CutPrefix(entry.Content, "<USER_REQUEST>\n/goal "); ok && entry.Type == "USER_INPUT" {
				text, _, _ = strings.Cut(said, "\n</USER_REQUEST>")
				active, known = true, true
			} else if entry.Type == "PLANNER_RESPONSE" && agyGoalEnd.MatchString(entry.Content) {
				active = false
			}
		case bytes.Contains(line, []byte(`"goal_status"`)):
			var entry struct {
				IsSidechain bool `json:"isSidechain"`
				Attachment  struct {
					Type      string `json:"type"`
					Met       bool   `json:"met"`
					Condition string `json:"condition"`
				} `json:"attachment"`
			}
			if json.Unmarshal(line, &entry) == nil && !entry.IsSidechain && entry.Attachment.Type == "goal_status" {
				text, active, known = entry.Attachment.Condition, !entry.Attachment.Met, true
			}
		}
		if err != nil {
			return text, active, known
		}
	}
}
