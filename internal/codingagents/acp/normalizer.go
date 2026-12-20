package acp

import (
	"encoding/json"
	"strings"
)

// KimiEventNormalizer normalizes Kimi Code's conversation into the Claude event
// envelope rendered by the frontend (chat-stream.ts), from both:
//   - OnAcpUpdate: live ACP session/update notifications
//   - OnWireLine: persisted wire.jsonl lines replayed by the transcript importer
//
// Stateful and single-threaded by construction (one instance per live session
// or per imported transcript file).
type KimiEventNormalizer struct {
	sessionID        string
	sidechainAgentID string

	assistantBuf       strings.Builder
	thoughtBuf         strings.Builder
	assistantIdx       int
	thoughtIdx         int
	userIdx            int
	toolResultsEmitted map[string]struct{}
}

// NewKimiEventNormalizer creates a normalizer for sessionID (may be "" until
// session/new completes).
func NewKimiEventNormalizer(sessionID string) *KimiEventNormalizer {
	return &KimiEventNormalizer{
		sessionID:          sessionID,
		toolResultsEmitted: make(map[string]struct{}),
	}
}

// SetSessionID records the session id once known from session/new.
func (n *KimiEventNormalizer) SetSessionID(sessionID string) {
	n.sessionID = sessionID
}

// AsSidechain marks this normalizer as importing a subagent sidechain so emitted
// lines carry isSidechain/agentId and minted uuids never collide with main.
func (n *KimiEventNormalizer) AsSidechain(agentID string) *KimiEventNormalizer {
	n.sidechainAgentID = agentID
	return n
}

// Reset clears coalescing/indexing state so a truncated/replaced transcript can
// be re-imported cleanly from the top.
func (n *KimiEventNormalizer) Reset() {
	n.assistantBuf.Reset()
	n.thoughtBuf.Reset()
	n.assistantIdx = 0
	n.thoughtIdx = 0
	n.userIdx = 0
	clear(n.toolResultsEmitted)
}

// OnAcpUpdateJSON parses raw JSON and delegates to OnAcpUpdate.
func (n *KimiEventNormalizer) OnAcpUpdateJSON(raw json.RawMessage) []string {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	return n.OnAcpUpdate(obj)
}

// OnAcpUpdate normalizes one live ACP params.update object.
// Text/thought chunks are coalesced; tool events and FinishTurn flush them.
func (n *KimiEventNormalizer) OnAcpUpdate(update map[string]any) []string {
	if update == nil {
		return nil
	}
	var out []string
	kind := asString(update["sessionUpdate"])
	switch kind {
	case "agent_message_chunk":
		out = n.flushThought(out)
		n.assistantBuf.WriteString(textOf(update["content"]))
	case "agent_thought_chunk":
		out = n.flushAssistant(out)
		n.thoughtBuf.WriteString(textOf(update["content"]))
	case "tool_call":
		out = n.flushAssistant(out)
		out = n.flushThought(out)
		toolCallID := asString(update["toolCallId"])
		title := firstNonBlank(asString(update["title"]), "tool")
		out = append(out, n.toolUseLine(toolCallID, title))
	case "tool_call_update":
		toolCallID := asString(update["toolCallId"])
		text := toolContentText(update["content"])
		isErr := asString(update["status"]) == "failed"
		if strings.TrimSpace(text) != "" || isErr {
			if _, seen := n.toolResultsEmitted[toolCallID]; !seen {
				n.toolResultsEmitted[toolCallID] = struct{}{}
				out = append(out, n.toolResultLine(toolCallID, text, isErr))
			}
		}
	}
	return out
}

// FinishTurn flushes any buffered assistant text/thought and emits the turn-end result.
func (n *KimiEventNormalizer) FinishTurn() []string {
	var out []string
	out = n.flushAssistant(out)
	out = n.flushThought(out)
	out = append(out, n.resultLine())
	return out
}

// OnWireLine parses one persisted wire.jsonl line into zero or more envelope lines.
func (n *KimiEventNormalizer) OnWireLine(rawLine string) []string {
	if strings.TrimSpace(rawLine) == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rawLine), &obj); err != nil {
		return nil
	}
	return n.OnWireObject(obj)
}

// OnWireObject normalizes one decoded wire.jsonl JSON object.
func (n *KimiEventNormalizer) OnWireObject(line map[string]any) []string {
	if line == nil {
		return nil
	}
	if _, has := line["metadata"]; has {
		return nil
	}
	if _, has := line["config"]; has {
		return nil
	}
	if _, has := line["session"]; has {
		return nil
	}
	var out []string
	role := asString(line["role"])
	content := line["content"]
	switch role {
	case "user":
		text := plainText(content)
		if strings.TrimSpace(text) != "" {
			out = append(out, n.userLine(text))
		}
	case "assistant":
		out = n.emitAssistantBlocks(out, content)
	case "tool":
		toolCallID := asString(line["tool_call_id"])
		text := plainText(content)
		if strings.TrimSpace(text) != "" {
			out = append(out, n.toolResultLine(toolCallID, text, false))
		}
	}
	return out
}

func (n *KimiEventNormalizer) flushAssistant(out []string) []string {
	if n.assistantBuf.Len() > 0 {
		out = append(out, n.assistantTextLine(n.assistantBuf.String()))
		n.assistantBuf.Reset()
	}
	return out
}

func (n *KimiEventNormalizer) flushThought(out []string) []string {
	if n.thoughtBuf.Len() > 0 {
		out = append(out, n.thinkingLine(n.thoughtBuf.String()))
		n.thoughtBuf.Reset()
	}
	return out
}

func (n *KimiEventNormalizer) emitAssistantBlocks(out []string, content any) []string {
	if str, ok := content.(string); ok {
		if strings.TrimSpace(str) != "" {
			out = append(out, n.assistantTextLine(str))
		}
		return out
	}
	arr, ok := content.([]any)
	if !ok {
		return out
	}
	var textRun strings.Builder
	var thoughtRun strings.Builder
	for _, rawBlock := range arr {
		block, ok := rawBlock.(map[string]any)
		if !ok {
			continue
		}
		switch asString(block["type"]) {
		case "text":
			out = n.flushRun(out, &thoughtRun, true)
			textRun.WriteString(asString(block["text"]))
		case "thinking":
			out = n.flushRun(out, &textRun, false)
			thoughtRun.WriteString(firstNonBlank(asString(block["thinking"]), asString(block["text"])))
		case "tool_use", "tool_call":
			out = n.flushRun(out, &textRun, false)
			out = n.flushRun(out, &thoughtRun, true)
			toolCallID := firstNonBlank(asString(block["id"]), asString(block["toolCallId"]))
			name := firstNonBlank(asString(block["name"]), "tool")
			out = append(out, n.toolUseLine(toolCallID, name))
		}
	}
	out = n.flushRun(out, &textRun, false)
	out = n.flushRun(out, &thoughtRun, true)
	return out
}

func (n *KimiEventNormalizer) flushRun(out []string, run *strings.Builder, thinking bool) []string {
	if run.Len() == 0 {
		return out
	}
	if thinking {
		out = append(out, n.thinkingLine(run.String()))
	} else {
		out = append(out, n.assistantTextLine(run.String()))
	}
	run.Reset()
	return out
}

func (n *KimiEventNormalizer) assistantTextLine(text string) string {
	uuid := KimiChatUUIDForMessage(n.uuidScope(), "a", n.assistantIdx)
	n.assistantIdx++
	return n.encodeEnvelope("assistant", []any{
		struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: "text", Text: text},
	}, uuid)
}

func (n *KimiEventNormalizer) thinkingLine(text string) string {
	uuid := KimiChatUUIDForMessage(n.uuidScope(), "t", n.thoughtIdx)
	n.thoughtIdx++
	return n.encodeEnvelope("assistant", []any{
		struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking"`
		}{Type: "thinking", Thinking: text},
	}, uuid)
}

func (n *KimiEventNormalizer) userLine(text string) string {
	uuid := KimiChatUUIDForMessage(n.uuidScope(), "u", n.userIdx)
	n.userIdx++
	return n.encodeEnvelope("user", []any{
		struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: "text", Text: text},
	}, uuid)
}

func (n *KimiEventNormalizer) toolUseLine(toolCallID, name string) string {
	return n.encodeEnvelope("assistant", []any{
		struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		}{Type: "tool_use", ID: toolCallID, Name: name},
	}, KimiChatUUIDForToolCall(toolCallID))
}

func (n *KimiEventNormalizer) toolResultLine(toolCallID, text string, isErr bool) string {
	block := struct {
		Type    string `json:"type"`
		Content string `json:"content"`
		IsError bool   `json:"is_error,omitempty"`
	}{Type: "tool_result", Content: text, IsError: isErr}
	return n.encodeEnvelope("user", []any{block}, KimiChatUUIDForToolResult(toolCallID))
}

func (n *KimiEventNormalizer) resultLine() string {
	env := struct {
		Type        string `json:"type"`
		Subtype     string `json:"subtype"`
		SessionID   string `json:"sessionId,omitempty"`
		IsSidechain bool   `json:"isSidechain,omitempty"`
		AgentID     string `json:"agentId,omitempty"`
	}{
		Type:    "result",
		Subtype: "end_turn",
	}
	if n.sessionID != "" {
		env.SessionID = n.sessionID
	}
	if n.sidechainAgentID != "" {
		env.IsSidechain = true
		env.AgentID = n.sidechainAgentID
	}
	b, _ := json.Marshal(env)
	return string(b)
}

func (n *KimiEventNormalizer) encodeEnvelope(typ string, blocks []any, uuid string) string {
	type message struct {
		Content []any `json:"content"`
	}
	env := struct {
		Type        string  `json:"type"`
		Message     message `json:"message"`
		UUID        string  `json:"uuid"`
		SessionID   string  `json:"sessionId,omitempty"`
		IsSidechain bool    `json:"isSidechain,omitempty"`
		AgentID     string  `json:"agentId,omitempty"`
	}{
		Type:    typ,
		Message: message{Content: blocks},
		UUID:    uuid,
	}
	if n.sessionID != "" {
		env.SessionID = n.sessionID
	}
	if n.sidechainAgentID != "" {
		env.IsSidechain = true
		env.AgentID = n.sidechainAgentID
	}
	b, _ := json.Marshal(env)
	return string(b)
}

func (n *KimiEventNormalizer) uuidScope() string {
	if n.sidechainAgentID == "" {
		return n.sessionID
	}
	return n.sessionID + "/" + n.sidechainAgentID
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func textOf(contentBlock any) string {
	if contentBlock == nil {
		return ""
	}
	if s, ok := contentBlock.(string); ok {
		return s
	}
	if m, ok := contentBlock.(map[string]any); ok {
		return asString(m["text"])
	}
	return ""
}

func plainText(content any) string {
	if content == nil {
		return ""
	}
	if s, ok := content.(string); ok {
		return s
	}
	arr, ok := content.([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, rawBlock := range arr {
		if s, ok := rawBlock.(string); ok {
			sb.WriteString(s)
			continue
		}
		if m, ok := rawBlock.(map[string]any); ok && asString(m["type"]) == "text" {
			sb.WriteString(asString(m["text"]))
		}
	}
	return sb.String()
}

func toolContentText(content any) string {
	if content == nil {
		return ""
	}
	if s, ok := content.(string); ok {
		return s
	}
	if arr, ok := content.([]any); ok {
		var sb strings.Builder
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				if inner, has := m["content"]; has {
					sb.WriteString(textOf(inner))
				} else {
					sb.WriteString(textOf(m))
				}
			} else {
				sb.WriteString(textOf(item))
			}
		}
		return sb.String()
	}
	if m, ok := content.(map[string]any); ok {
		if inner, has := m["content"]; has {
			return textOf(inner)
		}
		return textOf(m)
	}
	return ""
}

func firstNonBlank(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
