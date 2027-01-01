package commands

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	promptLook         = 500 * time.Millisecond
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
	uses     uint64 // counts the viewers' resizes and keystrokes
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
			s.onTerminalFrame(sink, commandID, payload)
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
		led := s.leaderLocked(commandID) == sink
		delete(set, sink)
		if next := s.leaderLocked(commandID); led && next != nil {
			s.registry.Resize(commandID, next.cols, next.rows)
		}
		if len(set) == 0 {
			delete(s.attached, commandID)
		}
	}
	s.mu.Unlock()
}

// leaderLocked is the viewer whose size the terminal has: of those that told one, the last to
// resize or type, and one that is a terminal itself before a browser. A terminal has one size, so
// other viewers may see it cropped.
func (s *CommandSockets) leaderLocked(commandID string) *wsSink {
	var leader *wsSink
	for sink := range s.attached[commandID] {
		if sink.used > 0 && (leader == nil || sink.before(leader)) {
			leader = sink
		}
	}
	return leader
}

// before says whether this viewer's size counts rather than the other's.
func (s *wsSink) before(other *wsSink) bool {
	if s.terminal != other.terminal {
		return s.terminal
	}
	return s.used > other.used
}

func (s *CommandSockets) resize(sink *wsSink, commandID string, cols, rows int, terminal bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uses++
	sink.cols, sink.rows, sink.used, sink.terminal = cols, rows, s.uses, terminal
	if s.leaderLocked(commandID) == sink {
		s.registry.Resize(commandID, cols, rows)
	}
}

// typed gives the terminal the size of the viewer that types.
func (s *CommandSockets) typed(sink *wsSink, commandID, data string) {
	if StripTerminalReports(data) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sink.used == 0 {
		return
	}
	led := s.leaderLocked(commandID) == sink
	s.uses++
	sink.used = s.uses
	if !led && s.leaderLocked(commandID) == sink {
		s.registry.Resize(commandID, sink.cols, sink.rows)
	}
}

func (s *CommandSockets) onTerminalFrame(sink *wsSink, commandID string, payload []byte) {
	var frame struct {
		Type string `json:"type"`
		Data string `json:"data"`
		Cols *int   `json:"cols"`
		Rows *int   `json:"rows"`
		// "terminal" for the qits CLI; a browser says nothing.
		Viewer string `json:"viewer"`
		Block  *bool  `json:"block"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil {
		return
	}
	switch frame.Type {
	case "data":
		s.typed(sink, commandID, frame.Data)
		// PersonInput (not Input): a person's keystrokes drive the draft flag.
		s.registry.PersonInput(commandID, []byte(frame.Data))
	case "resize":
		cols, rows := 80, 24
		if frame.Cols != nil {
			cols = *frame.Cols
		}
		if frame.Rows != nil {
			rows = *frame.Rows
		}
		s.resize(sink, commandID, cols, rows, frame.Viewer == "terminal")
	case "watchPrompt":
		if !sink.watching { // only the reading loop comes here
			sink.watching = true
			go s.watchPrompt(sink, commandID)
		}
	case "freePrompt":
		s.registry.FreePrompt(commandID)
	case "blockNotifications":
		if frame.Block != nil {
			s.registry.BlockNotifications(commandID, *frame.Block)
		}
	default:
		// Unknown frame types are silently ignored for forward compatibility.
	}
}

// watchPrompt tells the viewer what blocks the prompt (qits-5324), whether a dialog is open there
// (qits-5436), whether the harness is still starting (qits-6146), and whether the person blocked the
// platform's messages (qits-5759): once now, then at each change. The frames are binary, so that no
// viewer takes them for output.
func (s *CommandSockets) watchPrompt(sink *wsSink, commandID string) {
	tick := time.NewTicker(promptLook)
	defer tick.Stop()
	type state struct {
		blocked                           string
		dialog, starting, held, canBeHeld bool
	}
	for told, first := (state{}), true; ; first = false {
		now := state{
			blocked:  s.registry.PromptBlock(commandID),
			dialog:   s.registry.DialogOpen(commandID),
			starting: s.registry.Starting(commandID),
		}
		now.held, now.canBeHeld = s.registry.NotificationsBlocked(commandID)
		if first || now != told {
			told = now
			says := map[string]any{
				"type":     "prompt",
				"blocked":  now.blocked,
				"dialog":   now.dialog,
				"starting": now.starting,
			}
			if now.canBeHeld {
				says["notificationsBlocked"] = now.held
			}
			frame, _ := json.Marshal(says)
			sink.push(wsFrame{websocket.MessageBinary, string(frame)})
		}
		select {
		case <-sink.done:
			return
		case <-tick.C:
		}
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
		registry.PersonChatSend(commandID, frame.Text)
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
	queue  chan wsFrame
	closed bool
	open   atomic.Bool

	cleanClose atomic.Bool
	done       chan struct{}

	cut string // under mu: the first bytes of a character whose rest is still to come

	// Under CommandSockets.mu: the viewer's size, and when it last used the terminal (0: no size yet).
	cols, rows int
	used       uint64
	terminal   bool // a terminal itself, not a browser

	watching bool // it asked what blocks the prompt
}

type wsFrame struct {
	kind websocket.MessageType
	data string
}

func newWSSink(conn *websocket.Conn) *wsSink {
	s := &wsSink{
		conn:  conn,
		queue: make(chan wsFrame, defaultWSQueueSize),
		done:  make(chan struct{}),
	}
	s.open.Store(true)
	go s.writeLoop()
	return s
}

func (s *wsSink) writeLoop() {
	defer close(s.done)
	for frame := range s.queue {
		ctx, cancel := context.WithTimeout(context.Background(), wsWriteTimeout)
		err := s.conn.Write(ctx, frame.kind, []byte(frame.data))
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
	// A read of the PTY may end inside a character, and a text frame has to be valid UTF-8: a
	// browser closes the socket on one that is not.
	data, s.cut = wholeCharacters(s.cut + data)
	if data != "" {
		s.pushLocked(wsFrame{websocket.MessageText, data})
	}
}

func (s *wsSink) push(frame wsFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.pushLocked(frame)
	}
}

func (s *wsSink) pushLocked(frame wsFrame) {
	select {
	case s.queue <- frame:
	default:
		// Slow client: drop sink rather than buffering unboundedly or stalling PTY.
		s.closed = true
		s.open.Store(false)
		close(s.queue)
	}
}

// wholeCharacters splits data before an unfinished last character. Bytes that are no UTF-8 at all
// become the replacement character, as a terminal would show them.
func wholeCharacters(data string) (whole, cut string) {
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRuneInString(data[i:]) {
				data, cut = data[:i], data[i:]
			}
			break
		}
	}
	return strings.ToValidUTF8(data, string(utf8.RuneError)), cut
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
