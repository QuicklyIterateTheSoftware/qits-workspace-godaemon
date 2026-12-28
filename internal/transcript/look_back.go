package transcript

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

// Fate is what a session file shows of a text after an offset: its last entry, and what follows that one.
type Fate struct {
	Found    bool
	Whole    bool   // the entry has the text itself, not only the mark
	UUID     string // of the entry
	PromptID string // of the prompt that had the text
	// Answered: the model's answer or an interruption follows, so the text stays in the conversation. When
	// the text was not found, that is any answer after the offset.
	Answered bool
	// Queued: the text waits in Claude Code's own queue.
	Queued bool
}

// LookBack looks for the last entry with the whole of text after offset, or for one that a hook added with
// mark in it, "" for none. It stops at the first answer behind the text. A file that became shorter is read
// from its start.
//
// The chain of parentUuid does not tell whether the model has a prompt: the prompt after one that was taken
// back can hang below it (qits-5741).
func LookBack(path string, offset int64, text, mark string) (fate Fate) {
	size := Size(path)
	if size == 0 {
		return fate
	}
	f, err := os.Open(path)
	if err != nil {
		return fate
	}
	defer f.Close()
	if offset > size {
		offset = 0
	}
	in := bufio.NewReaderSize(io.NewSectionReader(f, offset, size-offset), 1<<16)
	var queue []string
	var promptID string // of the nearest entry that has one
	var left bool       // another prompt's turn began before any answer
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
		if bytes.Contains(line, []byte(`"queue-operation"`)) {
			queue = append(queue, string(line))
			continue
		}
		answer := bytes.Contains(line, []byte(`"assistant"`))
		if !answer && !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`queued_command`)) &&
			!bytes.Contains(line, []byte(`hook_additional_context`)) || answer && !fate.Found && fate.Answered {
			continue
		}
		var entry struct {
			Type             string `json:"type"`
			UUID             string `json:"uuid"`
			PromptID         string `json:"promptId"`
			TurnPromptID     string `json:"turnPromptId"`
			PromptSource     string `json:"promptSource"` // of a prompt that begins a turn
			IsSidechain      bool   `json:"isSidechain"`
			IsCompactSummary bool   `json:"isCompactSummary"` // may quote the text
		}
		if json.Unmarshal(line, &entry) != nil || entry.IsSidechain || entry.IsCompactSummary {
			continue
		}
		promptID = cmp.Or(entry.PromptID, promptID)
		prompt, _, isPrompt := parsePrompt(string(line))
		if isPrompt {
			whole := ContainsText(prompt, text)
			if whole || mark != "" && entry.Type == "attachment" && strings.Contains(prompt, mark) {
				fate = Fate{Found: true, Whole: whole, UUID: entry.UUID, PromptID: promptID}
				left = false
				continue
			}
		}
		switch {
		case left:
		case entry.Type == "assistant", isPrompt && strings.HasPrefix(strings.TrimSpace(prompt), "[Request interrupted by user"):
			fate.Answered = true
			if fate.Found {
				return fate
			}
		case fate.PromptID != "" && entry.PromptSource != "" && entry.TurnPromptID != "" && entry.TurnPromptID != fate.PromptID:
			left = true
		}
	}
	fate.Queued = TextQueued(queue, text)
	return fate
}
