package acp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const acpProtocolVersion = 1

var errACPClosed = errors.New("chat closed")

type pendingCall struct {
	ch       chan callOutcome
	onResult func(json.RawMessage)
}

type callOutcome struct {
	result json.RawMessage
	err    error
}

// AcpChatProtocol drives a `kimi acp` process over plain stdin/stdout pipes
// speaking JSON-RPC 2.0 line-by-line: initialize -> session/new (or
// session/resume) with scoped MCP servers, session/prompt per user turn,
// session/cancel on interrupt/teardown, and inbound session/update notifications
// normalized by KimiEventNormalizer. Incoming session/request_permission
// requests are auto-approved.
//
// Implements both commands.ChatProtocol and commands.ChatInterrupter.
type AcpChatProtocol struct {
	proc       commands.ChatProcess
	config     AcpSessionConfig
	normalizer *KimiEventNormalizer

	stdinMu     sync.Mutex
	stdinClosed bool

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int64]*pendingCall

	tasksMu sync.Mutex
	tasks   []func()
	taskCh  chan struct{}

	wirePtr   atomic.Pointer[commands.ChatWire]
	sessionMu sync.RWMutex
	sessionID string
	closed    atomic.Bool
}

var (
	_ commands.ChatProtocol    = (*AcpChatProtocol)(nil)
	_ commands.ChatInterrupter = (*AcpChatProtocol)(nil)
)

// NewAcpChatProtocol creates an AcpChatProtocol bound to proc and config.
func NewAcpChatProtocol(proc commands.ChatProcess, config AcpSessionConfig) *AcpChatProtocol {
	return &AcpChatProtocol{
		proc:       proc,
		config:     config,
		normalizer: NewKimiEventNormalizer(""),
		pending:    make(map[int64]*pendingCall),
		taskCh:     make(chan struct{}, 1),
	}
}

// Start launches the reader and sender goroutines and queues the ACP handshake
// as the first sender task so any seed prompt queued right after runs strictly
// after the session is established.
func (p *AcpChatProtocol) Start(wire commands.ChatWire, onEnd func()) {
	p.wirePtr.Store(&wire)
	go p.readLoop(onEnd)
	go p.senderLoop()
	p.enqueue(p.handshake)
}

// SendUser immediately echoes a synthetic {"type":"user","text":...} event onto
// the wire and queues a session/prompt call on the sender goroutine.
func (p *AcpChatProtocol) SendUser(text string) {
	p.emit(userEcho(text))
	p.enqueue(func() { p.prompt(text) })
}

// Rename is unsupported on Kimi ACP and always returns false.
func (p *AcpChatProtocol) Rename(_ string) bool {
	return false
}

// Interrupt sends a session/cancel notification for the active session.
func (p *AcpChatProtocol) Interrupt() bool {
	sid := p.getSessionID()
	if sid == "" || p.closed.Load() {
		return false
	}
	return p.writeQuietly(p.notification("session/cancel", map[string]any{"sessionId": sid}))
}

// Close sends session/cancel if a session is active, closes stdin, wakes the
// sender, and fails any pending requests. Idempotent.
func (p *AcpChatProtocol) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	if sid := p.getSessionID(); sid != "" {
		p.writeQuietly(p.notification("session/cancel", map[string]any{"sessionId": sid}))
	}
	p.signalSender()

	p.stdinMu.Lock()
	var err error
	if !p.stdinClosed {
		p.stdinClosed = true
		if stdin := p.proc.Stdin(); stdin != nil {
			err = stdin.Close()
		}
	}
	p.stdinMu.Unlock()

	p.failAllPending(errACPClosed)
	return err
}

func (p *AcpChatProtocol) getSessionID() string {
	p.sessionMu.RLock()
	defer p.sessionMu.RUnlock()
	return p.sessionID
}

func (p *AcpChatProtocol) setSessionID(id string) {
	p.sessionMu.Lock()
	p.sessionID = id
	p.sessionMu.Unlock()
}

func (p *AcpChatProtocol) enqueue(fn func()) {
	p.tasksMu.Lock()
	p.tasks = append(p.tasks, fn)
	p.tasksMu.Unlock()
	p.signalSender()
}

func (p *AcpChatProtocol) signalSender() {
	select {
	case p.taskCh <- struct{}{}:
	default:
	}
}

func (p *AcpChatProtocol) popTask() func() {
	p.tasksMu.Lock()
	defer p.tasksMu.Unlock()
	if len(p.tasks) == 0 {
		return nil
	}
	fn := p.tasks[0]
	p.tasks[0] = nil
	p.tasks = p.tasks[1:]
	return fn
}

func (p *AcpChatProtocol) senderLoop() {
	for {
		if task := p.popTask(); task != nil {
			if p.closed.Load() {
				return
			}
			task()
			continue
		}
		if p.closed.Load() {
			return
		}
		<-p.taskCh
	}
}

func (p *AcpChatProtocol) handshake() {
	if _, err := p.call("initialize", p.initializeParams(), nil); err != nil {
		return
	}
	method := "session/new"
	params := p.newSessionParams()
	if p.config.ResumeSessionID != "" {
		method = "session/resume"
		params["sessionId"] = p.config.ResumeSessionID
	}
	_, _ = p.call(method, params, func(raw json.RawMessage) {
		var result struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &result)
		id := firstNonBlank(result.SessionID, p.config.ResumeSessionID)
		if strings.TrimSpace(id) != "" {
			p.setSessionID(id)
			p.normalizer.SetSessionID(id)
			if p.config.OnSessionID != nil {
				func() {
					defer func() { _ = recover() }()
					p.config.OnSessionID(id)
				}()
			}
		}
	})
}

func (p *AcpChatProtocol) prompt(text string) {
	sid := p.getSessionID()
	if sid == "" {
		p.emit(errorEnvelope("Kimi chat session was not established; your message was not delivered."))
		return
	}
	params := map[string]any{
		"sessionId": sid,
		"prompt": []any{
			map[string]any{"type": "text", "text": text},
		},
	}
	_, _ = p.call("session/prompt", params, func(_ json.RawMessage) {
		p.emitAll(p.normalizer.FinishTurn())
	})
}

func (p *AcpChatProtocol) call(method string, params map[string]any, onResult func(json.RawMessage)) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	pc := &pendingCall{
		ch:       make(chan callOutcome, 1),
		onResult: onResult,
	}
	p.pendingMu.Lock()
	p.pending[id] = pc
	p.pendingMu.Unlock()

	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := p.writeMessage(msg); err != nil {
		p.pendingMu.Lock()
		delete(p.pending, id)
		p.pendingMu.Unlock()
		return nil, err
	}
	out := <-pc.ch
	return out.result, out.err
}

func (p *AcpChatProtocol) readLoop(onEnd func()) {
	var once sync.Once
	finish := func() {
		p.failAllPending(errors.New("ACP stream closed"))
		p.closed.Store(true)
		p.signalSender()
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

	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(line) != "" {
			p.dispatch(line)
		}
		if err != nil {
			return
		}
	}
}

func (p *AcpChatProtocol) dispatch(line string) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return
	}
	if msg.Method != "" {
		p.onIncoming(msg.ID, msg.Method, msg.Params)
	} else if len(bytes.TrimSpace(msg.ID)) > 0 {
		p.onResponse(msg.ID, msg.Result, msg.Error)
	}
}

func (p *AcpChatProtocol) onIncoming(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "session/update":
		var wrapper struct {
			Update json.RawMessage `json:"update"`
		}
		if err := json.Unmarshal(params, &wrapper); err == nil && len(wrapper.Update) > 0 {
			p.emitAll(p.normalizer.OnAcpUpdateJSON(wrapper.Update))
		}
	case "session/request_permission":
		p.respondPermission(id, params)
	default:
		if len(bytes.TrimSpace(id)) > 0 {
			p.writeQuietly(p.errorResponse(id, -32601, "Method not supported: "+method))
		}
	}
}

func (p *AcpChatProtocol) onResponse(rawID, result, errRaw json.RawMessage) {
	var id int64
	if err := json.Unmarshal(rawID, &id); err != nil {
		return
	}
	p.pendingMu.Lock()
	pc := p.pending[id]
	delete(p.pending, id)
	p.pendingMu.Unlock()
	if pc == nil {
		return
	}
	if len(bytes.TrimSpace(errRaw)) > 0 && string(bytes.TrimSpace(errRaw)) != "null" {
		pc.ch <- callOutcome{err: fmt.Errorf("ACP error: %s", string(errRaw))}
		return
	}
	if pc.onResult != nil {
		func() {
			defer func() { _ = recover() }()
			pc.onResult(result)
		}()
	}
	pc.ch <- callOutcome{result: result}
}

func (p *AcpChatProtocol) respondPermission(id, params json.RawMessage) {
	var body struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &body)

	var optionID string
	for _, opt := range body.Options {
		if strings.HasPrefix(opt.Kind, "allow") {
			optionID = opt.OptionID
			break
		}
	}
	if optionID == "" && len(body.Options) > 0 {
		optionID = body.Options[0].OptionID
	}

	outcome := map[string]any{"outcome": "cancelled"}
	if optionID != "" {
		outcome = map[string]any{
			"outcome":  "selected",
			"optionId": optionID,
		}
	}
	p.writeQuietly(p.resultResponse(id, map[string]any{"outcome": outcome}))
}

func (p *AcpChatProtocol) initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": acpProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
	}
}

func (p *AcpChatProtocol) newSessionParams() map[string]any {
	servers := make([]map[string]any, 0, len(p.config.McpServers))
	for _, server := range p.config.McpServers {
		node := map[string]any{
			"type": "http",
			"name": server.Name,
			"url":  server.URL,
		}
		if len(server.EnabledTools) > 0 {
			node["enabledTools"] = slices.Clone(server.EnabledTools)
		}
		if len(server.Headers) > 0 {
			node["headers"] = sortedHeadersJSON(server.Headers)
		}
		servers = append(servers, node)
	}
	return map[string]any{
		"cwd":        p.config.Cwd,
		"mcpServers": servers,
	}
}

// sortedHeadersJSON encodes headers with keys sorted alphabetically for deterministic wire output.
func sortedHeadersJSON(headers map[string]string) json.RawMessage {
	keys := slices.Sorted(maps.Keys(headers))
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		vb, _ := json.Marshal(headers[k])
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return json.RawMessage(buf.Bytes())
}

func (p *AcpChatProtocol) notification(method string, params map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
}

func (p *AcpChatProtocol) resultResponse(id json.RawMessage, result map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	}
}

func (p *AcpChatProtocol) errorResponse(id json.RawMessage, code int, message string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
}

func (p *AcpChatProtocol) writeMessage(msg map[string]any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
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
	_, err = stdin.Write(buf)
	return err
}

func (p *AcpChatProtocol) writeQuietly(msg map[string]any) bool {
	return p.writeMessage(msg) == nil
}

func (p *AcpChatProtocol) failAllPending(cause error) {
	p.pendingMu.Lock()
	calls := make([]*pendingCall, 0, len(p.pending))
	for id, pc := range p.pending {
		calls = append(calls, pc)
		delete(p.pending, id)
	}
	p.pendingMu.Unlock()
	for _, pc := range calls {
		pc.ch <- callOutcome{err: cause}
	}
}

func (p *AcpChatProtocol) emitAll(lines []string) {
	for _, line := range lines {
		p.emit(line)
	}
}

func (p *AcpChatProtocol) emit(line string) {
	wp := p.wirePtr.Load()
	if wp != nil && *wp != nil {
		(*wp).Emit(line)
	}
}

func userEcho(text string) string {
	b, _ := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{Type: "user", Text: text})
	return string(b)
}

func errorEnvelope(message string) string {
	b, _ := json.Marshal(struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		IsError bool   `json:"is_error"`
		Result  string `json:"result"`
	}{
		Type:    "result",
		Subtype: "error",
		IsError: true,
		Result:  message,
	})
	return string(b)
}
