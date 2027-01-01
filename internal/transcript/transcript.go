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
	case "USER_INPUT":
		content, _ := entry["content"].(string)
		text := extractAgyUserRequest(content)
		if strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if createdAt, _ := entry["created_at"].(string); createdAt != "" {
			ts = createdAt
		}
		return text, ts, true
	}
	return "", "", false
}

// extractAgyUserRequest returns the text of every <USER_REQUEST> block in an Antigravity USER_INPUT
// step, joined by a blank line and excluding <ADDITIONAL_METADATA> blocks. Content with no
// <USER_REQUEST> block is returned as-is.
func extractAgyUserRequest(content string) string {
	const openTag, closeTag = "<USER_REQUEST>", "</USER_REQUEST>"
	_, rest, found := strings.Cut(content, openTag)
	if !found {
		return content
	}
	var texts []string
	for found {
		var text string
		text, rest, _ = strings.Cut(rest, closeTag)
		if text = strings.TrimSpace(text); text != "" {
			texts = append(texts, text)
		}
		_, rest, found = strings.Cut(rest, openTag)
	}
	return strings.Join(texts, "\n\n")
}

type queueState struct {
	queue []string
}

// apply updates the queue from one transcript line, returning the enqueued content and true on an enqueue.
func (q *queueState) apply(line string) (enqueued string, ok bool) {
	entry := ParseLine(line)
	if entry == nil {
		return "", false
	}
	if t, _ := entry["type"].(string); t != "queue-operation" {
		return "", false
	}
	op, _ := entry["operation"].(string)
	content, _ := entry["content"].(string)
	switch op {
	case "enqueue":
		q.queue = append(q.queue, content)
		return content, true
	case "dequeue":
		if len(q.queue) > 0 {
			q.queue = q.queue[1:]
		}
	case "popAll", "clear":
		q.queue = nil
	case "remove":
		if content == "" {
			return "", false
		}
		idx := -1
		for i, one := range q.queue {
			if one == content {
				idx = i
				break
			}
		}
		if idx < 0 {
			for i, one := range q.queue {
				if strings.Contains(one, content) || strings.Contains(content, one) {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			q.queue = append(q.queue[:idx], q.queue[idx+1:]...)
		}
	}
	return "", false
}

func (q *queueState) has(wanted func(prompt string) bool) bool {
	return slices.ContainsFunc(q.queue, wanted)
}

func harnessQueued(lines []string, wanted func(prompt string) bool) bool {
	var q queueState
	for _, line := range lines {
		q.apply(line)
	}
	return q.has(wanted)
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
