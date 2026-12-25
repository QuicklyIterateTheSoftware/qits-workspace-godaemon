package codingagents

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// AgyStreamJsonChatProtocol adapts `agy --input-format stream-json --output-format stream-json`
// to the daemon's ChatProtocol seam, writing agy's NDJSON user input format and
// translating agy's init / step_update / result events into the Claude stream-json
// envelopes consumed by ChatSession and the frontend.
type AgyStreamJsonChatProtocol struct {
	proc        commands.ChatProcess
	commandID   string
	onSessionID func(sessionID string)

	stdinLock   sync.Mutex
	stdinClosed bool
	wirePtr     atomic.Pointer[commands.ChatWire]
}

var _ commands.ChatProtocol = (*AgyStreamJsonChatProtocol)(nil)

// NewAgyStreamJsonChatProtocol constructs an AgyStreamJsonChatProtocol.
func NewAgyStreamJsonChatProtocol(
	proc commands.ChatProcess,
	commandID string,
	onSessionID func(sessionID string),
) *AgyStreamJsonChatProtocol {
	return &AgyStreamJsonChatProtocol{
		proc:        proc,
		commandID:   commandID,
		onSessionID: onSessionID,
	}
}

// Start begins reading agy stream-json stdout lines in a goroutine, translating
// each event into Claude stream-json envelopes on wire, and calls onEnd once on EOF.
func (p *AgyStreamJsonChatProtocol) Start(wire commands.ChatWire, onEnd func()) {
	p.wirePtr.Store(&wire)
	go p.readLoop(wire, onEnd)
}

func (p *AgyStreamJsonChatProtocol) readLoop(wire commands.ChatWire, onEnd func()) {
	var once sync.Once
	finish := func() {
		if onEnd != nil {
			once.Do(onEnd)
		}
	}
	defer finish()

	stdout := p.proc.Stdout()
	if stdout == nil {
		return
	}
	defer func() { _ = stdout.Close() }()

	norm := NewAgyStreamNormalizer(func(sessionID string) {
		if p.onSessionID != nil {
			p.onSessionID(sessionID)
		}
	})

	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line != "" && wire != nil {
			for _, env := range norm.OnEventLine(line) {
				wire.Emit(env)
			}
		}
		if err != nil {
			if wire != nil {
				for _, env := range norm.Flush() {
					wire.Emit(env)
				}
			}
			return
		}
	}
}

// SendUser writes an agy stream-json user turn to stdin and echoes a synthetic
// {"type":"user","text":...} envelope onto the wire.
func (p *AgyStreamJsonChatProtocol) SendUser(text string) {
	msg := struct {
		Event   string `json:"event"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}{
		Event: "user",
	}
	msg.Message.Role = "user"
	msg.Message.Content = text

	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}

	p.stdinLock.Lock()
	writeErr := p.writeLineLocked(raw)
	p.stdinLock.Unlock()
	if writeErr != nil {
		return
	}

	wp := p.wirePtr.Load()
	if wp == nil || *wp == nil {
		return
	}
	echo, err := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{Type: "user", Text: text})
	if err != nil {
		return
	}
	(*wp).Emit(string(echo))
}

// Rename returns false: in stream-json mode agy (1.6.4) answers a /rename with an error that ends the
// session, and has no event for it.
func (p *AgyStreamJsonChatProtocol) Rename(string) bool {
	return false
}

func (p *AgyStreamJsonChatProtocol) writeLineLocked(raw []byte) error {
	if p.stdinClosed {
		return io.ErrClosedPipe
	}
	stdin := p.proc.Stdin()
	if stdin == nil {
		return io.ErrClosedPipe
	}
	buf := make([]byte, len(raw)+1)
	copy(buf, raw)
	buf[len(raw)] = '\n'
	_, err := stdin.Write(buf)
	return err
}

// Close closes the process stdin pipe.
func (p *AgyStreamJsonChatProtocol) Close() error {
	p.stdinLock.Lock()
	defer p.stdinLock.Unlock()
	if p.stdinClosed {
		return nil
	}
	p.stdinClosed = true
	if stdin := p.proc.Stdin(); stdin != nil {
		return stdin.Close()
	}
	return nil
}

// AgyStreamNormalizer translates live `agy --output-format stream-json` NDJSON
// lines into the Claude stream-json envelope format expected by ChatSession and
// the frontend. Stateful and single-threaded per live session.
type AgyStreamNormalizer struct {
	sessionID        string
	sessionReported  bool
	onSessionID      func(sessionID string)
	activeStepIndex  int
	hasActiveStep    bool
	textBuf          strings.Builder
	thinkingBuf      strings.Builder
	emittedTextTurn  bool
	toolUseEmitted   map[int]bool
	toolResultEmit   map[int]bool
	resultCounter    int
}

// NewAgyStreamNormalizer constructs an AgyStreamNormalizer.
func NewAgyStreamNormalizer(onSessionID func(sessionID string)) *AgyStreamNormalizer {
	return &AgyStreamNormalizer{
		onSessionID:    onSessionID,
		toolUseEmitted: make(map[int]bool),
		toolResultEmit: make(map[int]bool),
	}
}

type agyStreamEnvelope struct {
	Event          string           `json:"event"`
	Type           string           `json:"type"`
	ConversationID string           `json:"conversation_id"`
	Init           *agyStreamInit   `json:"init"`
	StepUpdate     *agyStepUpdate   `json:"step_update"`
	Result         *agyStreamResult `json:"result"`
}

type agyStreamInit struct {
	Cwd   string   `json:"cwd"`
	Tools []string `json:"tools"`
}

type agyStepUpdate struct {
	ConversationID  string       `json:"conversation_id"`
	StepIndex       int          `json:"step_index"`
	State           string       `json:"state"`
	StepType        string       `json:"step_type"`
	TextDelta       string       `json:"text_delta"`
	ThinkingDelta   string       `json:"thinking_delta"`
	ToolName        string       `json:"tool_name"`
	ToolInfo        *agyToolInfo `json:"tool_info"`
	DurationSeconds float64      `json:"duration_seconds"`
}

type agyToolInfo struct {
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters"`
	Output     string         `json:"output"`
	Error      string         `json:"error"`
}

type agyStreamResult struct {
	ConversationID  string  `json:"conversation_id"`
	Status          string  `json:"status"`
	Response        string  `json:"response"`
	Error           string  `json:"error"`
	DurationSeconds float64 `json:"duration_seconds"`
	NumTurns        int     `json:"num_turns"`
}

// OnEventLine translates one agy stream-json NDJSON line into zero or more
// Claude stream-json envelope lines.
func (n *AgyStreamNormalizer) OnEventLine(rawLine string) []string {
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		return nil
	}
	var env agyStreamEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return nil
	}
	if env.Event == "" {
		// Pass through lines that already speak Claude stream-json.
		if env.Type != "" {
			return []string{trimmed}
		}
		return nil
	}

	switch env.Event {
	case "init":
		n.recordSessionID(env.ConversationID)
		return []string{n.encodeSystemInit(env.Init)}
	case "step_update":
		if env.StepUpdate == nil {
			return nil
		}
		if env.StepUpdate.ConversationID != "" {
			n.recordSessionID(env.StepUpdate.ConversationID)
		} else {
			n.recordSessionID(env.ConversationID)
		}
		return n.onStepUpdate(env.StepUpdate)
	case "result":
		if env.Result == nil {
			return nil
		}
		if env.Result.ConversationID != "" {
			n.recordSessionID(env.Result.ConversationID)
		} else {
			n.recordSessionID(env.ConversationID)
		}
		return n.onResult(env.Result)
	default:
		return nil
	}
}

// Flush drains any buffered assistant text or thinking at stream EOF.
func (n *AgyStreamNormalizer) Flush() []string {
	return n.flushBuffered(nil)
}

func (n *AgyStreamNormalizer) recordSessionID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	n.sessionID = id
	if !n.sessionReported {
		n.sessionReported = true
		if n.onSessionID != nil {
			n.onSessionID(id)
		}
	}
}

func (n *AgyStreamNormalizer) onStepUpdate(u *agyStepUpdate) []string {
	var out []string
	if n.hasActiveStep && u.StepIndex != n.activeStepIndex {
		out = n.flushBuffered(out)
		n.hasActiveStep = false
	}

	switch u.StepType {
	case "agent_response":
		n.activeStepIndex = u.StepIndex
		n.hasActiveStep = true
		if u.ThinkingDelta != "" {
			n.thinkingBuf.WriteString(u.ThinkingDelta)
		}
		if u.TextDelta != "" {
			n.textBuf.WriteString(u.TextDelta)
		}
		if strings.EqualFold(u.State, "DONE") {
			out = n.flushBuffered(out)
			n.hasActiveStep = false
		}
	case "tool":
		out = n.flushBuffered(out)
		n.hasActiveStep = false
		callID := fmt.Sprintf("agy-step-%d", u.StepIndex)
		name := strings.TrimSpace(u.ToolName)
		var params map[string]any
		if u.ToolInfo != nil {
			if name == "" {
				name = strings.TrimSpace(u.ToolInfo.Name)
			}
			params = u.ToolInfo.Parameters
		}
		if name == "" {
			name = "tool"
		}
		if !n.toolUseEmitted[u.StepIndex] {
			n.toolUseEmitted[u.StepIndex] = true
			out = append(out, agyEncodeToolUse(n.sessionID, "", u.StepIndex, callID, name, params))
		}
		if strings.EqualFold(u.State, "DONE") && !n.toolResultEmit[u.StepIndex] {
			n.toolResultEmit[u.StepIndex] = true
			output := ""
			isErr := false
			if u.ToolInfo != nil {
				output = u.ToolInfo.Output
				if strings.TrimSpace(u.ToolInfo.Error) != "" {
					isErr = true
					if output == "" {
						output = u.ToolInfo.Error
					}
				}
			}
			out = append(out, agyEncodeToolResult(n.sessionID, "", u.StepIndex, callID, output, isErr))
		}
	case "user_input":
		// Live user turns are echoed immediately by SendUser.
		out = n.flushBuffered(out)
		n.hasActiveStep = false
		n.emittedTextTurn = false
	}
	return out
}

func (n *AgyStreamNormalizer) onResult(r *agyStreamResult) []string {
	var out []string
	out = n.flushBuffered(out)
	n.hasActiveStep = false
	n.resultCounter++

	isErr := strings.EqualFold(r.Status, "ERROR") || strings.TrimSpace(r.Error) != ""
	if !isErr && !n.emittedTextTurn && strings.TrimSpace(r.Response) != "" {
		out = append(out, agyEncodeAssistantText(n.sessionID, "", -n.resultCounter, r.Response))
	}
	n.emittedTextTurn = false

	subtype := "success"
	resultText := r.Response
	if isErr {
		subtype = "error"
		if strings.TrimSpace(r.Error) != "" {
			resultText = r.Error
		}
	}
	payload := struct {
		Type       string `json:"type"`
		Subtype    string `json:"subtype"`
		IsError    bool   `json:"is_error"`
		Result     string `json:"result,omitempty"`
		SessionID  string `json:"session_id,omitempty"`
		NumTurns   int    `json:"num_turns,omitempty"`
		DurationMS int64  `json:"duration_ms,omitempty"`
	}{
		Type:       "result",
		Subtype:    subtype,
		IsError:    isErr,
		Result:     resultText,
		SessionID:  n.sessionID,
		NumTurns:   r.NumTurns,
		DurationMS: int64(r.DurationSeconds * 1000),
	}
	b, _ := json.Marshal(payload)
	out = append(out, string(b))
	return out
}

func (n *AgyStreamNormalizer) flushBuffered(out []string) []string {
	if n.thinkingBuf.Len() > 0 {
		out = append(out, agyEncodeAssistantThinking(n.sessionID, "", n.activeStepIndex, n.thinkingBuf.String()))
		n.thinkingBuf.Reset()
	}
	if n.textBuf.Len() > 0 {
		out = append(out, agyEncodeAssistantText(n.sessionID, "", n.activeStepIndex, n.textBuf.String()))
		n.textBuf.Reset()
		n.emittedTextTurn = true
	}
	return out
}

func (n *AgyStreamNormalizer) encodeSystemInit(init *agyStreamInit) string {
	payload := struct {
		Type      string   `json:"type"`
		Subtype   string   `json:"subtype"`
		SessionID string   `json:"session_id,omitempty"`
		Cwd       string   `json:"cwd,omitempty"`
		Tools     []string `json:"tools,omitempty"`
	}{
		Type:      "system",
		Subtype:   "init",
		SessionID: n.sessionID,
	}
	if init != nil {
		payload.Cwd = init.Cwd
		payload.Tools = init.Tools
	}
	b, _ := json.Marshal(payload)
	return string(b)
}
