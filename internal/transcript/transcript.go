// Package transcript reads what a Claude Code session file says about prompts and turns.
package transcript

import (
	"encoding/json"
	"slices"
	"strings"
)

// InstantLayout renders an instant as ISO-8601 UTC with milliseconds, as transcripts do.
const InstantLayout = "2006-01-02T15:04:05.000Z"

// parsePrompt recognises a main-chain prompt line: an ordinary user line, or the
// queued_command attachment Claude Code writes when it takes a typed prompt mid-turn
// (no user line is written then), or what the answer to a prompt's hook added to it (qits-5649). It
// returns the prompt text and the line's timestamp ("" when it has none).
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
		var text string
		switch at, _ := att["type"].(string); at {
		case "queued_command":
			text = strings.Join(TextBlocks(att["prompt"]), "\n")
		case "hook_additional_context":
			texts, _ := att["content"].([]any)
			for _, one := range texts {
				added, _ := one.(string)
				text += added + "\n"
			}
		}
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
