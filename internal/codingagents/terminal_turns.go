package codingagents

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// SubmitPause waits after the turn text before typing carriage return.
	SubmitPause = 300 * time.Millisecond

	// ConsumeTimeout bounds waiting for PTY output after each chunk write.
	ConsumeTimeout = 5 * time.Second

	// TerminalChunkChars caps a single PTY write below Claude Code's 800-char paste threshold.
	TerminalChunkChars = 512

	// TerminalChunkPause spaces consecutive chunks apart.
	TerminalChunkPause = 30 * time.Millisecond

	// TypingWait is how long a text waits while another one has the input line. With the typing it has
	// to stay below the 30 s after which qits-workspaces gives up on the call and sends the text again.
	TypingWait = 20 * time.Second
)

var (
	turnNewlineRegex = regexp.MustCompile("\r\n|\r|\n")
	turnControlRegex = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x9f]`)
)

// TurnOneLine flattens a turn to one line: tabs -> spaces, other control chars removed,
// newlines -> literal "\n".
func TurnOneLine(text string) string {
	plain := turnControlRegex.ReplaceAllString(strings.ReplaceAll(text, "\t", " "), "")
	return turnNewlineRegex.ReplaceAllString(plain, `\n`)
}

// TurnEnter returns the carriage return byte that submits a PTY turn.
func TurnEnter() []byte {
	return []byte{'\r'}
}

// TurnText returns TurnOneLine encoded as UTF-8 bytes without Enter.
func TurnText(text string) []byte {
	return []byte(TurnOneLine(text))
}

// TurnChunks splits TurnOneLine into UTF-8 slices of at most TerminalChunkChars
// runes without splitting multi-byte UTF-8 characters. Empty text yields one empty slice.
func TurnChunks(text string) [][]byte {
	line := TurnOneLine(text)
	if line == "" {
		return [][]byte{{}}
	}
	var chunks [][]byte
	start := 0
	for start < len(line) {
		end := start
		count := 0
		for end < len(line) && count < TerminalChunkChars {
			_, size := utf8.DecodeRuneInString(line[end:])
			end += size
			count++
		}
		chunks = append(chunks, []byte(line[start:end]))
		start = end
	}
	return chunks
}
