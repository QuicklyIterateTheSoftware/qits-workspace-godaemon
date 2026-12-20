package commands

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	// TerminalPrefix is the WebSocket path prefix for terminal sessions.
	TerminalPrefix = "/terminal/commands/"
	// ChatPrefix is the WebSocket path prefix for chat sessions.
	ChatPrefix = "/chat/commands/"

	// TerminalGone matches Java's CommandSockets.TERMINAL_GONE verbatim.
	TerminalGone = "\r\n\x1b[33mThis command is no longer running.\x1b[0m\r\n"
	// ChatGone matches Java's CommandSockets.CHAT_GONE verbatim.
	ChatGone = `{"type":"session_closed"}`

	defaultWSQueueSize = 256
	wsWriteTimeout     = 10 * time.Second
)

// IsCommandSocket reports whether path addresses a terminal or chat command socket.
func IsCommandSocket(path string) bool {
	return strings.HasPrefix(path, TerminalPrefix) || strings.HasPrefix(path, ChatPrefix)
}

// CommandIDOf extracts the single-segment command id from a command socket path.
func CommandIDOf(path string) (string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(path, TerminalPrefix):
		rest = strings.TrimPrefix(path, TerminalPrefix)
	case strings.HasPrefix(path, ChatPrefix):
		rest = strings.TrimPrefix(path, ChatPrefix)
	default:
		return "", false
	}
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

// CommandSockets serves interactive terminal and chat WebSockets backed by a
// CommandRegistry:
//
//	WS /terminal/commands/{commandId}
//	WS /chat/commands/{commandId}
//
// Closing a client socket detaches without terminating the command. When a
// command ends (CommandsChanged), every attached socket receives all queued
// output followed by a clean 1000 close.
type CommandSockets struct {
	registry *CommandRegistry
	ended    func(commandID string) bool

	mu       sync.Mutex
	attached map[string]map[*wsSink]struct{}
}

// NewCommandSockets creates a CommandSockets handler. ended may be nil.
func NewCommandSockets(registry *CommandRegistry, ended func(commandID string) bool) *CommandSockets {
	return &CommandSockets{
		registry: registry,
		ended:    ended,
		attached: make(map[string]map[*wsSink]struct{}),
	}
}

// CommandsChanged closes (with code 1000, after draining queued output) every
// attached socket whose command has ended.
func (s *CommandSockets) CommandsChanged() {
	if s.ended == nil {
		return
	}
	var toClose []*wsSink
	s.mu.Lock()
	for id, sinks := range s.attached {
		if s.ended(id) {
			for sink := range sinks {
				toClose = append(toClose, sink)
			}
			delete(s.attached, id)
		}
	}
	s.mu.Unlock()
	for _, sink := range toClose {
		sink.closeCleanly()
	}
}

// AttachedCommands returns how many commands currently have at least one attached socket.
func (s *CommandSockets) AttachedCommands() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.attached)
}

// ServeHTTP dispatches /terminal/commands/{id} and /chat/commands/{id}.
func (s *CommandSockets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, ok := CommandIDOf(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, TerminalPrefix) {
		s.TerminalHandler(w, r, id)
		return
	}
	s.ChatHandler(w, r, id)
}

// TerminalHandler upgrades and serves WS /terminal/commands/{commandID}.
func (s *CommandSockets) TerminalHandler(w http.ResponseWriter, r *http.Request, commandID string) {
	s.serve(w, r, commandID, true)
}

// ChatHandler upgrades and serves WS /chat/commands/{commandID}.
func (s *CommandSockets) ChatHandler(w http.ResponseWriter, r *http.Request, commandID string) {
	s.serve(w, r, commandID, false)
}

func (s *CommandSockets) serve(w http.ResponseWriter, r *http.Request, commandID string, terminal bool) {
	if commandID == "" || strings.Contains(commandID, "/") {
		http.NotFound(w, r)
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		return
	}

	sink := newWSSink(conn)
	if !s.registry.Attach(commandID, sink) {
		gone := ChatGone
		if terminal {
			gone = TerminalGone
		}
		writeCtx, cancel := context.WithTimeout(r.Context(), wsWriteTimeout)
		_ = conn.Write(writeCtx, websocket.MessageText, []byte(gone))
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return
	}

	s.track(commandID, sink)
	// Close the attach-vs-exit race window: if the command ended between Attach
	// and track, CommandsChanged may already have run without seeing this sink.
	if s.ended != nil && s.ended(commandID) {
		s.release(commandID, sink)
		sink.closeCleanly()
		sink.wait()
		return
	}

	defer func() {
		s.release(commandID, sink)
		sink.closeNow()
		sink.wait()
	}()

	for {
		msgType, payload, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}
		if terminal {
			onTerminalFrame(s.registry, commandID, payload)
		} else {
			onChatFrame(s.registry, commandID, payload)
		}
	}
}

func (s *CommandSockets) track(commandID string, sink *wsSink) {
	s.mu.Lock()
	set, ok := s.attached[commandID]
	if !ok {
		set = make(map[*wsSink]struct{})
		s.attached[commandID] = set
	}
	set[sink] = struct{}{}
	s.mu.Unlock()
}

func (s *CommandSockets) release(commandID string, sink *wsSink) {
	s.registry.Detach(commandID, sink)
	s.mu.Lock()
	if set, ok := s.attached[commandID]; ok {
		delete(set, sink)
		if len(set) == 0 {
			delete(s.attached, commandID)
		}
	}
	s.mu.Unlock()
}

func onTerminalFrame(registry *CommandRegistry, commandID string, payload []byte) {
	var frame struct {
		Type string `json:"type"`
		Data string `json:"data"`
		Cols *int   `json:"cols"`
		Rows *int   `json:"rows"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil {
		return
	}
	switch frame.Type {
	case "data":
		// PersonInput (not Input): browser keystrokes drive the draft flag.
		registry.PersonInput(commandID, []byte(frame.Data))
	case "resize":
		cols, rows := 80, 24
		if frame.Cols != nil {
			cols = *frame.Cols
		}
		if frame.Rows != nil {
			rows = *frame.Rows
		}
		registry.Resize(commandID, cols, rows)
	default:
		// Unknown frame types are silently ignored for forward compatibility.
	}
}

func onChatFrame(registry *CommandRegistry, commandID string, payload []byte) {
	var frame struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil {
		return
	}
	switch frame.Type {
	case "user":
		registry.ChatSend(commandID, frame.Text)
	case "interrupt", "cancel":
		registry.ChatInterrupt(commandID)
	default:
		// Unknown frame types are silently ignored for forward compatibility.
	}
}

// wsSink adapts a coder/websocket Conn to CommandOutputSink with a dedicated
// writer goroutine so Write never blocks the PTY/chat reader loop and
// closeCleanly drains every queued frame before sending close code 1000.
type wsSink struct {
	conn *websocket.Conn

	mu     sync.Mutex
	queue  chan string
	closed bool
	open   atomic.Bool

	cleanClose atomic.Bool
	done       chan struct{}
}

func newWSSink(conn *websocket.Conn) *wsSink {
	s := &wsSink{
		conn:  conn,
		queue: make(chan string, defaultWSQueueSize),
		done:  make(chan struct{}),
	}
	s.open.Store(true)
	go s.writeLoop()
	return s
}

func (s *wsSink) writeLoop() {
	defer close(s.done)
	for data := range s.queue {
		ctx, cancel := context.WithTimeout(context.Background(), wsWriteTimeout)
		err := s.conn.Write(ctx, websocket.MessageText, []byte(data))
		cancel()
		if err != nil {
			s.open.Store(false)
			// Drain remaining queued frames without writing.
			return
		}
	}
	if s.cleanClose.Load() {
		_ = s.conn.Close(websocket.StatusNormalClosure, "")
	} else {
		_ = s.conn.CloseNow()
	}
}

func (s *wsSink) Write(data string) {
	if !s.open.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.queue <- data:
	default:
		// Slow client: drop sink rather than buffering unboundedly or stalling PTY.
		s.closed = true
		s.open.Store(false)
		close(s.queue)
	}
}

func (s *wsSink) IsOpen() bool {
	return s.open.Load()
}

// closeCleanly drains all previously queued frames and closes the socket with code 1000.
func (s *wsSink) closeCleanly() {
	s.cleanClose.Store(true)
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.open.Store(false)
		close(s.queue)
	}
	s.mu.Unlock()
}

func (s *wsSink) closeNow() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.open.Store(false)
		close(s.queue)
	}
	s.mu.Unlock()
}

func (s *wsSink) wait() {
	<-s.done
}
