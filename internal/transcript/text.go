package transcript

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var (
	pastedTag     = regexp.MustCompile(`</?pasted_content\b[^>]*>`)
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
// prompts recorded at or after since. A line without a readable time counts, with the zero time.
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

// PromptLines reads the lines after offset that can tell about a prompt: user lines, attachments and
// queue operations. A file that became shorter is read from its start.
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
		if bytes.Contains(line, []byte(`"user"`)) || bytes.Contains(line, []byte(`queued_command`)) ||
			bytes.Contains(line, []byte(`queue-operation`)) || bytes.Contains(line, []byte(`hook_additional_context`)) {
			lines = append(lines, string(line))
		}
	}
	return lines
}
