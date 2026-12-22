// Package transcript reads what a Claude Code session file says about prompts and turns.
package transcript

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// PromptAt returns the timestamp of the first real user prompt whose text contains marker.
// A prompt Claude Code absorbed mid-turn (a queued_command attachment) counts as one.
func PromptAt(lines []string, marker string) *string {
	for _, line := range lines {
		text, ts, ok := parsePrompt(line)
		if ok && strings.Contains(text, marker) {
			if ts == "" {
				return nil
			}
			return &ts
		}
	}
	return nil
}

// LastPromptAt returns the timestamp of the last real user prompt.
func LastPromptAt(lines []string) *string {
	var at *string
	for _, line := range lines {
		if _, ts, ok := parsePrompt(line); ok && ts != "" {
			cp := ts
			at = &cp
		}
	}
	return at
}

// PromptSince reports whether a real user prompt was recorded at or after sinceMs (epoch ms).
func PromptSince(lines []string, sinceMs int64) bool {
	for _, line := range lines {
		_, ts, ok := parsePrompt(line)
		if !ok || ts == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		if t.UnixMilli() >= sinceMs {
			return true
		}
	}
	return false
}

// InstantLayout renders an instant as ISO-8601 UTC with milliseconds, as transcripts do.
const InstantLayout = "2006-01-02T15:04:05.000Z"

// TurnEndedAt returns when the transcript's last turn ended, or nil while one is running.
// It looks at the last main-chain (non-sidechain, non-meta) user or assistant entry and the
// entries after it: a later system turn_duration or stop_hook_summary entry ends the turn at
// its timestamp, and so does that last entry being an assistant end_turn. A user line last,
// an assistant tool_use last, or a prompt still pending in Claude Code's input queue after it
// is a running turn. Other entry types are ignored.
func TurnEndedAt(lines []string) *time.Time {
	entries := make([]map[string]any, 0, len(lines))
	last := -1
	for _, line := range lines {
		entry := ParseLine(line)
		if entry == nil {
			continue
		}
		entries = append(entries, entry)
		if Bool(entry["isSidechain"]) || Bool(entry["isMeta"]) {
			continue
		}
		if t, _ := entry["type"].(string); t == "user" || t == "assistant" {
			last = len(entries) - 1
		}
	}
	if last < 0 {
		return nil
	}
	after := entries[last+1:]
	pending := 0
	for _, entry := range after {
		if t, _ := entry["type"].(string); t != "queue-operation" {
			continue
		}
		switch op, _ := entry["operation"].(string); op {
		case "enqueue":
			pending++
		case "dequeue", "remove":
			if pending > 0 {
				pending--
			}
		case "popAll", "clear":
			pending = 0
		}
	}
	if pending > 0 {
		return nil
	}
	for _, entry := range after {
		if t, _ := entry["type"].(string); t != "system" {
			continue
		}
		if st, _ := entry["subtype"].(string); st != "turn_duration" && st != "stop_hook_summary" {
			continue
		}
		if at := entryTime(entry); at != nil {
			return at
		}
	}
	entry := entries[last]
	if t, _ := entry["type"].(string); t != "assistant" {
		return nil
	}
	msg, _ := entry["message"].(map[string]any)
	if msg == nil {
		return nil
	}
	if reason, _ := msg["stop_reason"].(string); reason != "end_turn" {
		return nil
	}
	return entryTime(entry)
}

func entryTime(entry map[string]any) *time.Time {
	ts, _ := entry["timestamp"].(string)
	if ts == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return nil
	}
	return &t
}

// parsePrompt recognises a main-chain prompt line: an ordinary user line, or the
// queued_command attachment Claude Code writes when it takes a typed prompt mid-turn
// (no user line is written then). It returns the prompt text and the line's timestamp
// ("" when it has none).
func parsePrompt(line string) (text, ts string, ok bool) {
	entry := ParseLine(line)
	if entry == nil || Bool(entry["isSidechain"]) || Bool(entry["isMeta"]) {
		return "", "", false
	}
	ts, _ = entry["timestamp"].(string)
	switch t, _ := entry["type"].(string); t {
	case "user":
		msg, _ := entry["message"].(map[string]any)
		var content any
		if msg != nil {
			content = msg["content"]
		}
		if !IsPromptContent(content) {
			return "", "", false
		}
		return strings.Join(TextBlocks(content), "\n"), ts, true
	case "attachment":
		att, _ := entry["attachment"].(map[string]any)
		if att == nil {
			return "", "", false
		}
		if at, _ := att["type"].(string); at != "queued_command" {
			return "", "", false
		}
		text := strings.Join(TextBlocks(att["prompt"]), "\n")
		if strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if ts == "" {
			ts, _ = att["timestamp"].(string)
		}
		return text, ts, true
	}
	return "", "", false
}

// HarnessQueued reports whether a prompt containing marker still waits in Claude Code's own
// input queue: it replays the transcript's queue-operation lines over a FIFO list of contents
// (enqueue appends, dequeue pops the head, remove drops the matching entry, popAll/clear empty
// it) and looks for marker in what is left.
func HarnessQueued(lines []string, marker string) bool {
	return marker != "" && harnessQueued(lines, func(prompt string) bool { return strings.Contains(prompt, marker) })
}

func harnessQueued(lines []string, wanted func(prompt string) bool) bool {
	var queue []string
	drop := func(i int) { queue = append(queue[:i], queue[i+1:]...) }
	for _, line := range lines {
		entry := ParseLine(line)
		if entry == nil {
			continue
		}
		if t, _ := entry["type"].(string); t != "queue-operation" {
			continue
		}
		op, _ := entry["operation"].(string)
		content, _ := entry["content"].(string)
		switch op {
		case "enqueue":
			queue = append(queue, content)
		case "dequeue":
			if len(queue) > 0 {
				queue = queue[1:]
			}
		case "popAll", "clear":
			queue = nil
		case "remove":
			if content == "" {
				continue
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
				drop(idx)
			}
		}
	}
	return slices.ContainsFunc(queue, wanted)
}

// IsPromptContent reports whether a user line's content is a prompt, not a tool result.
func IsPromptContent(content any) bool {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c) != ""
	case []any:
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := block["type"].(string); t != "tool_result" {
				return true
			}
		}
	}
	return false
}

// TextBlocks returns the non-blank texts of a message's content.
func TextBlocks(content any) []string {
	var out []string
	switch c := content.(type) {
	case string:
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	case []any:
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := block["type"].(string); t == "text" {
				if text, ok := block["text"].(string); ok && strings.TrimSpace(text) != "" {
					out = append(out, text)
				}
			}
		}
	}
	return out
}

// ParseLine decodes one transcript line, or returns nil.
func ParseLine(line string) map[string]any {
	if strings.TrimSpace(line) == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return nil
	}
	return obj
}

// Bool reads an optional JSON boolean.
func Bool(v any) bool {
	b, _ := v.(bool)
	return b
}
