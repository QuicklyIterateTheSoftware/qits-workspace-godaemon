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
	Found bool
	Whole bool   // the entry has the text itself, not only the mark
	UUID  string // of the entry
	// PromptID is what the hooks call the turn that has the text: of prompts that waited in Claude Code's
	// queue and began one turn together, the last one's.
	PromptID string
	// Answered: the model's answer to the text or an interruption follows, so it stays in the conversation.
	// When the text was not found, that is any answer after the offset written while the text is not in the queue.
	Answered bool
	// Opened: any non-synthetic answer or interruption appeared after the offset.
	Opened bool
	// First: the found entry belongs to the unopened start of the conversation (no answer before it).
	First bool
	// Queued: the text waits in Claude Code's own queue. Waited: it did so after the offset.
	Queued, Waited bool
}

// fileEntry is what the look needs of an entry of the session file.
type fileEntry struct {
	Type             string `json:"type"`
	UUID             string `json:"uuid"`
	Parent           string `json:"parentUuid"`
	BeforeCompaction string `json:"logicalParentUuid"` // the parent of a compact_boundary
	PromptID         string `json:"promptId"`
	PromptSource     string `json:"promptSource"` // of a prompt that begins a turn
	IsSidechain      bool   `json:"isSidechain"`
	IsCompactSummary bool   `json:"isCompactSummary"` // may quote the text
}

// LookBack looks for the last entry with the whole of text after offset, or for one that a hook added with
// mark in it, "" for none. It stops at the first answer to the text. A file that became shorter is read
// from its start. unopened reports that no answer existed before offset in path.
func LookBack(path string, offset int64, text, mark string, unopened bool) Fate {
	return lookBack(path, offset, func(entry fileEntry, prompt string) (found, whole bool) {
		whole = ContainsText(prompt, text)
		return whole || mark != "" && entry.Type == "attachment" && strings.Contains(prompt, mark), whole
	}, func(prompt string) bool { return ContainsText(prompt, text) }, unopened)
}

// TurnAnswered reports whether the model answered the prompt promptID after offset, whatever its text is in
// the file.
func TurnAnswered(path string, offset int64, promptID string) bool {
	fate := lookBack(path, offset, func(entry fileEntry, _ string) (found, whole bool) {
		return entry.PromptID == promptID, false
	}, nil, false)
	return fate.Found && fate.Answered
}

// lookBack follows the chain of parentUuid. An answer belongs to the entry that is looked for when it hangs
// below it: what the person does after taking a prompt back hangs beside it, also where no hook tells of it,
// as with a shell line (qits-5741).
//
// Only the first prompt of a conversation is different. When that one is taken back, the next prompt still
// hangs below it, so there the next prompt ends what belongs to it.
func lookBack(path string, offset int64, wanted func(entry fileEntry, prompt string) (found, whole bool), queued func(prompt string) bool, unopenedAtStart bool) (fate Fate) {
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
	unopenedBefore := unopenedAtStart && offset > 0
	in := bufio.NewReaderSize(io.NewSectionReader(f, offset, size-offset), 1<<16)
	var promptID string           // of the nearest entry that has one
	var source string             // PromptSource of the found one
	var first bool                // the found one is of the conversation's first prompt
	below := map[string]bool{}    // the found entry and all that hangs below it
	unopened := map[string]bool{} // what hangs at the start of the conversation, with no answer before it
	seen := map[string]bool{}     // non-sidechain entries seen after offset
	var q queueState
	var inQueue bool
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
			if queued != nil {
				if content, enqueued := q.apply(string(line)); enqueued && queued(content) {
					fate.Waited = true
					if !fate.Found {
						fate.Answered = false
					}
				}
				inQueue = q.has(queued)
			}
			continue
		}
		var entry fileEntry
		if !bytes.Contains(line, []byte(`"parentUuid"`)) || json.Unmarshal(line, &entry) != nil || entry.IsSidechain {
			continue
		}
		parent := cmp.Or(entry.Parent, entry.BeforeCompaction)
		prompt, _, isPrompt := parsePrompt(string(line))
		isPrompt = isPrompt && !entry.IsCompactSummary
		promptID = cmp.Or(entry.PromptID, promptID)
		interrupted := isPrompt && strings.HasPrefix(strings.TrimSpace(prompt), "[Request interrupted by user")
		// What Claude Code writes itself when it opens a conversation that ends with a prompt is no answer.
		answer := interrupted || entry.Type == "assistant" &&
			!(bytes.Contains(line, []byte(`"<synthetic>"`)) && bytes.Contains(line, []byte(`"No response requested."`)))
		parentUnopened := parent == "" || unopened[parent] || (unopenedBefore && !seen[parent])
		if entry.UUID != "" {
			seen[entry.UUID] = true
		}
		if answer {
			fate.Opened = true
		} else if parentUnopened && entry.UUID != "" {
			unopened[entry.UUID] = true
		}
		if isPrompt && !interrupted {
			if found, whole := wanted(entry, prompt); found {
				fate = Fate{Found: true, Whole: whole, UUID: entry.UUID, PromptID: promptID, Opened: fate.Opened, First: unopened[entry.UUID], Waited: fate.Waited}
				source, first = entry.PromptSource, unopened[entry.UUID]
				clear(below)
				below[entry.UUID] = true
				continue
			}
		}
		switch {
		case !fate.Found:
			if !inQueue {
				fate.Answered = fate.Answered || answer
			}
		case answer && (below[parent] || interrupted && entry.PromptID != "" && entry.PromptID == fate.PromptID):
			fate.Answered = true
			return fate
		case !below[parent]:
		case first && isPrompt && entry.PromptID != fate.PromptID && !(source == "queued" && entry.PromptSource == "queued") &&
			(entry.PromptSource != "" || strings.HasPrefix(prompt, "<bash-input>")):
			// The first prompt was taken back, and this is the next one.
		default:
			below[entry.UUID] = true
			if entry.PromptSource != "" {
				fate.PromptID = cmp.Or(entry.PromptID, fate.PromptID)
			}
		}
	}
	fate.Queued = !(fate.Found && fate.Answered) && inQueue
	return fate
}
