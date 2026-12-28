package transcript

import (
	"bytes"
	"io"
	"os"
	"strings"
)

// InterruptState describes what a Claude Code session file says about a main-conversation
// turn after a given byte offset.
type InterruptState int

const (
	// InterruptNone means no main-chain interruption marker was recorded after offset.
	InterruptNone InterruptState = iota
	// InterruptEnded means a main-chain interruption marker was recorded and nothing
	// since indicates the turn continued (such as a queued prompt starting).
	InterruptEnded
	// InterruptContinued means a main-chain interruption marker was recorded, but a
	// subsequent main-chain prompt, assistant response, API request, queued command
	// attachment, or remaining queued prompt shows the turn went on.
	InterruptContinued
)

func (s InterruptState) String() string {
	switch s {
	case InterruptNone:
		return "NONE"
	case InterruptEnded:
		return "ENDED"
	case InterruptContinued:
		return "CONTINUED"
	default:
		return "UNKNOWN"
	}
}

const interruptMarkerPrefix = "[Request interrupted by user"

// InterruptStatus reads path from offset (or 0 if the file shrank) and reports whether
// the main conversation recorded an interruption that ended the turn or continued into
// subsequent work. Sidechain (subagent) and metadata entries are ignored.
func InterruptStatus(path string, offset int64) InterruptState {
	if path == "" {
		return InterruptNone
	}
	size := Size(path)
	if size == 0 {
		return InterruptNone
	}
	if offset < 0 || offset > size {
		offset = 0
	}
	if offset == size {
		return InterruptNone
	}
	f, err := os.Open(path)
	if err != nil {
		return InterruptNone
	}
	defer f.Close()

	raw, err := io.ReadAll(io.NewSectionReader(f, offset, size-offset))
	if err != nil {
		return InterruptNone
	}

	var (
		sawInterrupt   bool
		continuedAfter bool
		queue          []string
	)
	for line := range bytes.Lines(raw) {
		entry := ParseLine(string(line))
		if entry == nil || Bool(entry["isSidechain"]) {
			continue
		}
		switch t, _ := entry["type"].(string); t {
		case "queue-operation":
			queue = applyQueueOperation(queue, entry)
		case "user":
			if Bool(entry["isMeta"]) {
				continue
			}
			msg, _ := entry["message"].(map[string]any)
			var content any
			if msg != nil {
				content = msg["content"]
			}
			if isInterruptContent(content) {
				sawInterrupt = true
				continuedAfter = false
			} else if sawInterrupt && IsPromptContent(content) {
				continuedAfter = true
			}
		case "assistant", "api-request":
			if sawInterrupt {
				continuedAfter = true
			}
		case "attachment":
			if !sawInterrupt {
				continue
			}
			att, _ := entry["attachment"].(map[string]any)
			if att != nil {
				if at, _ := att["type"].(string); at == "queued_command" {
					continuedAfter = true
				}
			}
		}
	}

	if !sawInterrupt {
		return InterruptNone
	}
	if continuedAfter || len(queue) > 0 {
		return InterruptContinued
	}
	return InterruptEnded
}

func isInterruptContent(content any) bool {
	for _, text := range TextBlocks(content) {
		if strings.HasPrefix(strings.TrimSpace(text), interruptMarkerPrefix) {
			return true
		}
	}
	return false
}

func applyQueueOperation(queue []string, entry map[string]any) []string {
	op, _ := entry["operation"].(string)
	content, _ := entry["content"].(string)
	switch op {
	case "enqueue":
		return append(queue, content)
	case "dequeue":
		if len(queue) > 0 {
			return queue[1:]
		}
	case "popAll", "clear":
		return nil
	case "remove":
		if content == "" {
			return queue
		}
		idx := -1
		for i, q := range queue {
			if q == content {
				idx = i
				break
			}
		}
		if idx < 0 {
			for i, q := range queue {
				if strings.Contains(q, content) || strings.Contains(content, q) {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			return append(queue[:idx], queue[idx+1:]...)
		}
	}
	return queue
}
