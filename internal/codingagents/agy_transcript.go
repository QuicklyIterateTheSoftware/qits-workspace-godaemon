package codingagents

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// AgyTranscriptNormalizer converts persisted Antigravity CLI transcript lines
// (`brain/<conversation-id>/.system_generated/logs/transcript.jsonl`) into the
// Claude stream-json envelope format rendered by the UI and stitched by ChatSession.
type AgyTranscriptNormalizer struct {
	sessionID        string
	sidechain        string
	pendingToolCalls []string
}

// AsSidechain marks the lines as a subagent's: they carry isSidechain and agentId, and neither
// their uuids nor their call ids are those of the main conversation, whose steps count from 0 too:
// a subagent is a conversation of its own, and its id is the one they are made from.
func (n *AgyTranscriptNormalizer) AsSidechain(agentID string) *AgyTranscriptNormalizer {
	n.sidechain, n.sessionID = agentID, agentID
	return n
}

// callID names a tool call; index is -1 for a result no call is known for.
func (n *AgyTranscriptNormalizer) callID(step, index int) string {
	id := fmt.Sprintf("agy-step-%d", step)
	if n.sidechain != "" {
		id = fmt.Sprintf("agy-%s-step-%d", n.sidechain, step)
	}
	if index >= 0 {
		id += fmt.Sprintf("-%d", index)
	}
	return id
}

// NewAgyTranscriptNormalizer constructs an AgyTranscriptNormalizer for sessionID.
func NewAgyTranscriptNormalizer(sessionID string) *AgyTranscriptNormalizer {
	return &AgyTranscriptNormalizer{sessionID: sessionID}
}

// Reset clears correlation state so a truncated/replaced transcript can be
// re-imported cleanly from byte 0.
func (n *AgyTranscriptNormalizer) Reset() {
	n.pendingToolCalls = n.pendingToolCalls[:0]
}

type agyTranscriptEntry struct {
	StepIndex int                   `json:"step_index"`
	Source    string                `json:"source"`
	Type      string                `json:"type"`
	Status    string                `json:"status"`
	CreatedAt string                `json:"created_at"`
	Content   string                `json:"content"`
	Thinking  string                `json:"thinking"`
	Model     string                `json:"model"`
	Error     string                `json:"error"`
	ExitCode  *int                  `json:"exit_code"`
	ToolCalls []agyTranscriptCall   `json:"tool_calls"`
}

type agyTranscriptCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// OnWireLine normalizes one persisted agy transcript.jsonl line into zero or
// more Claude stream-json envelope lines.
func (n *AgyTranscriptNormalizer) OnWireLine(rawLine string) []string {
	if strings.TrimSpace(rawLine) == "" {
		return nil
	}
	var entry agyTranscriptEntry
	if err := json.Unmarshal([]byte(rawLine), &entry); err != nil {
		return nil
	}
	lines := n.lines(entry)
	if n.sidechain != "" {
		for i, line := range lines {
			lines[i] = n.markSidechain(line)
		}
	}
	return lines
}

// markSidechain adds the members that tell a reader an envelope is a subagent's.
func (n *AgyTranscriptNormalizer) markSidechain(line string) string {
	id, _ := json.Marshal(n.sidechain)
	return strings.TrimSuffix(line, "}") + `,"isSidechain":true,"agentId":` + string(id) + "}"
}

func (n *AgyTranscriptNormalizer) lines(entry agyTranscriptEntry) []string {
	switch entry.Type {
	case "USER_INPUT":
		text := extractAgyUserRequest(entry.Content)
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []string{agyEncodeUserText(n.sessionID, entry.CreatedAt, entry.StepIndex, text)}
	case "PLANNER_RESPONSE":
		var out []string
		if strings.TrimSpace(entry.Thinking) != "" {
			out = append(out, agyEncodeAssistantThinking(n.sessionID, entry.CreatedAt, entry.StepIndex, entry.Thinking))
		}
		if strings.TrimSpace(entry.Content) != "" {
			out = append(out, agyEncodeAssistantText(n.sessionID, entry.CreatedAt, entry.StepIndex, entry.Content))
		}
		for i, tc := range entry.ToolCalls {
			name := strings.TrimSpace(tc.Name)
			if name == "" {
				name = "tool"
			}
			callID := n.callID(entry.StepIndex, i)
			n.pendingToolCalls = append(n.pendingToolCalls, callID)
			out = append(out, agyEncodeToolUseWithIdx(n.sessionID, entry.CreatedAt, entry.StepIndex, i, callID, name, normalizeAgyToolArgs(tc.Args)))
		}
		if strings.TrimSpace(entry.Error) != "" {
			out = append(out, agyEncodeErrorResult(n.sessionID, entry.Error))
		}
		return out
	case "GENERIC":
		callID := n.callID(entry.StepIndex, -1)
		if len(n.pendingToolCalls) > 0 {
			callID = n.pendingToolCalls[0]
			n.pendingToolCalls = n.pendingToolCalls[1:]
		}
		isErr := strings.TrimSpace(entry.Error) != "" || (entry.ExitCode != nil && *entry.ExitCode != 0)
		text := entry.Content
		if strings.TrimSpace(text) == "" {
			text = entry.Error
		}
		if strings.TrimSpace(text) == "" && !isErr {
			return nil
		}
		return []string{agyEncodeToolResult(n.sessionID, entry.CreatedAt, entry.StepIndex, callID, text, isErr)}
	case "SYSTEM_MESSAGE":
		if text := agyTask(entry.StepIndex, entry.Content); text != "" {
			return []string{agyEncodeUserText(n.sessionID, entry.CreatedAt, entry.StepIndex, text)}
		}
		return nil
	default:
		// CHECKPOINT, and unknown internal step types are omitted.
		return nil
	}
}

func isAgyConversationTurn(node map[string]json.RawMessage) bool {
	typ := jsonString(node, "type")
	switch typ {
	case "USER_INPUT":
		return strings.TrimSpace(extractAgyUserRequest(jsonString(node, "content"))) != ""
	case "PLANNER_RESPONSE":
		return strings.TrimSpace(jsonString(node, "content")) != ""
	case "SYSTEM_MESSAGE":
		var step int
		return json.Unmarshal(node["step_index"], &step) == nil && agyTask(step, jsonString(node, "content")) != ""
	default:
		return false
	}
}

// extractAgyUserRequest is the text of every `<USER_REQUEST>` block in a USER_INPUT step, a blank
// line between them, without the `<ADDITIONAL_METADATA>` blocks beside them. Messages queued
// before a turn starts arrive in one step. Content with no such block is returned as it is.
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

// agyTask is what a subagent was started for. Its conversation opens with that, as a message from
// its parent; no conversation of a person opens with a SYSTEM_MESSAGE.
func agyTask(step int, content string) string {
	if step != 0 {
		return ""
	}
	_, message, found := strings.Cut(content, "\n<SYSTEM_MESSAGE>\n[Message] ")
	if !found {
		return ""
	}
	_, text, found := strings.Cut(message, " content=")
	if !found {
		return ""
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "</SYSTEM_MESSAGE>"))
}

// normalizeAgyToolArgs unquotes JSON-encoded string values that agy's compact
// transcript logger stores in tool_calls[*].args (e.g. `"\"foo\""` -> `"foo"`).
func normalizeAgyToolArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok && len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
			var decoded string
			if err := json.Unmarshal([]byte(s), &decoded); err == nil {
				out[k] = decoded
				continue
			}
		}
		out[k] = v
	}
	return out
}

func agyUUID(sessionID string, stepIndex int, kind string) string {
	key := fmt.Sprintf("qits-agy:%s:%d:%s", sessionID, stepIndex, kind)
	sum := md5.Sum([]byte(key))
	sum[6] = (sum[6] & 0x0f) | 0x30
	sum[8] = (sum[8] & 0x3f) | 0x80
	return hex.EncodeToString(sum[0:4]) + "-" +
		hex.EncodeToString(sum[4:6]) + "-" +
		hex.EncodeToString(sum[6:8]) + "-" +
		hex.EncodeToString(sum[8:10]) + "-" +
		hex.EncodeToString(sum[10:16])
}

func agyEncodeEnvelope(typ, role, sessionID, timestamp, id string, blocks []any) string {
	type message struct {
		Role    string `json:"role"`
		Content []any  `json:"content"`
	}
	env := struct {
		Type      string  `json:"type"`
		Message   message `json:"message"`
		UUID      string  `json:"uuid"`
		SessionID string  `json:"sessionId,omitempty"`
		Timestamp string  `json:"timestamp,omitempty"`
	}{
		Type:      typ,
		Message:   message{Role: role, Content: blocks},
		UUID:      id,
		SessionID: sessionID,
		Timestamp: timestamp,
	}
	b, _ := json.Marshal(env)
	return string(b)
}

func agyEncodeUserText(sessionID, timestamp string, stepIndex int, text string) string {
	return agyEncodeEnvelope("user", "user", sessionID, timestamp, agyUUID(sessionID, stepIndex, "user"), []any{
		struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: "text", Text: text},
	})
}

func agyEncodeAssistantText(sessionID, timestamp string, stepIndex int, text string) string {
	return agyEncodeEnvelope("assistant", "assistant", sessionID, timestamp, agyUUID(sessionID, stepIndex, "text"), []any{
		struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: "text", Text: text},
	})
}

func agyEncodeAssistantThinking(sessionID, timestamp string, stepIndex int, thinking string) string {
	return agyEncodeEnvelope("assistant", "assistant", sessionID, timestamp, agyUUID(sessionID, stepIndex, "thinking"), []any{
		struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking"`
		}{Type: "thinking", Thinking: thinking},
	})
}

func agyEncodeToolUse(sessionID, timestamp string, stepIndex int, callID, name string, input map[string]any) string {
	return agyEncodeToolUseWithIdx(sessionID, timestamp, stepIndex, 0, callID, name, input)
}

func agyEncodeToolUseWithIdx(sessionID, timestamp string, stepIndex, callIdx int, callID, name string, input map[string]any) string {
	block := struct {
		Type  string         `json:"type"`
		ID    string         `json:"id"`
		Name  string         `json:"name"`
		Input map[string]any `json:"input,omitempty"`
	}{Type: "tool_use", ID: callID, Name: name, Input: input}
	return agyEncodeEnvelope("assistant", "assistant", sessionID, timestamp, agyUUID(sessionID, stepIndex, fmt.Sprintf("tool-%d", callIdx)), []any{block})
}

func agyEncodeToolResult(sessionID, timestamp string, stepIndex int, callID, content string, isErr bool) string {
	block := struct {
		Type      string `json:"type"`
		ToolUseID string `json:"tool_use_id,omitempty"`
		Content   string `json:"content"`
		IsError   bool   `json:"is_error,omitempty"`
	}{Type: "tool_result", ToolUseID: callID, Content: content, IsError: isErr}
	return agyEncodeEnvelope("user", "user", sessionID, timestamp, agyUUID(sessionID, stepIndex, "tool_result"), []any{block})
}

func agyEncodeErrorResult(sessionID, errText string) string {
	payload := struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		IsError   bool   `json:"is_error"`
		Result    string `json:"result"`
		SessionID string `json:"session_id,omitempty"`
	}{
		Type:      "result",
		Subtype:   "error",
		IsError:   true,
		Result:    errText,
		SessionID: sessionID,
	}
	b, _ := json.Marshal(payload)
	return string(b)
}
