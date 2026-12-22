package codingagents

import (
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// SubmitPause waits after the turn text before typing carriage return.
	SubmitPause = 300 * time.Millisecond

	// ConsumeTimeout bounds waiting for PTY output after each chunk write.
	ConsumeTimeout = 5 * time.Second

	// TerminalChunkChars caps a single PTY write below Claude Code's 800-char paste threshold.
	TerminalChunkChars = 512

	// TerminalChunkPause spaces consecutive chunks apart.
	TerminalChunkPause = 30 * time.Millisecond

	// TypingWait is how long a text waits while another one has the input line. With the typing it has
	// to stay below the 30 s after which qits-workspaces gives up on the call and sends the text again.
	TypingWait = 20 * time.Second

	// DefaultTerminalTurnTimeout is how long TerminalTurnGate waits for SessionStart.
	DefaultTerminalTurnTimeout = 60 * time.Second
)

var (
	turnNewlineRegex = regexp.MustCompile("\r\n|\r|\n")
	turnControlRegex = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x9f]`)
)

// TurnOneLine flattens a turn to one line: tabs -> spaces, other control chars removed,
// newlines -> literal "\n".
func TurnOneLine(text string) string {
	plain := turnControlRegex.ReplaceAllString(strings.ReplaceAll(text, "\t", " "), "")
	return turnNewlineRegex.ReplaceAllString(plain, `\n`)
}

// TurnEnter returns the carriage return byte that submits a PTY turn.
func TurnEnter() []byte {
	return []byte{'\r'}
}

// TurnText returns TurnOneLine encoded as UTF-8 bytes without Enter.
func TurnText(text string) []byte {
	return []byte(TurnOneLine(text))
}

// TurnChunks splits TurnOneLine into UTF-8 slices of at most TerminalChunkChars
// runes without splitting multi-byte UTF-8 characters. Empty text yields one empty slice.
func TurnChunks(text string) [][]byte {
	line := TurnOneLine(text)
	if line == "" {
		return [][]byte{{}}
	}
	var chunks [][]byte
	start := 0
	for start < len(line) {
		end := start
		count := 0
		for end < len(line) && count < TerminalChunkChars {
			_, size := utf8.DecodeRuneInString(line[end:])
			end += size
			count++
		}
		chunks = append(chunks, []byte(line[start:end]))
		start = end
	}
	return chunks
}

// TurnTypist writes one turn into a command's PTY, returning false if not running.
type TurnTypist func(commandID, text string) bool

type heldTurns struct {
	turns    []string
	fallback *time.Timer
}

// TerminalTurnGate buffers turns typed into an interactive harness until its
// first SessionStart hook arrives (or timeout elapses), then flushes them in order.
type TerminalTurnGate struct {
	typist  TurnTypist
	timeout time.Duration

	mu      sync.Mutex
	started map[string]struct{}
	held    map[string]*heldTurns
	closed  bool
}

// NewTerminalTurnGate creates a TerminalTurnGate. timeout <= 0 uses DefaultTerminalTurnTimeout.
func NewTerminalTurnGate(typist TurnTypist, timeout time.Duration) *TerminalTurnGate {
	if timeout <= 0 {
		timeout = DefaultTerminalTurnTimeout
	}
	return &TerminalTurnGate{
		typist:  typist,
		timeout: timeout,
		started: make(map[string]struct{}),
		held:    make(map[string]*heldTurns),
	}
}

// Type writes text immediately if commandID has already started, otherwise buffers it.
func (g *TerminalTurnGate) Type(commandID, text string) bool {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	if _, ok := g.started[commandID]; ok {
		typist := g.typist
		g.mu.Unlock()
		return typist(commandID, text)
	}
	h, ok := g.held[commandID]
	if !ok {
		h = &heldTurns{}
		g.held[commandID] = h
		h.fallback = time.AfterFunc(g.timeout, func() {
			g.timedOut(commandID)
		})
	}
	h.turns = append(h.turns, text)
	g.mu.Unlock()
	return true
}

// Started marks commandID ready (from its SessionStart hook) and flushes held
// turns in order on a background goroutine.
func (g *TerminalTurnGate) Started(commandID string) {
	if commandID == "" {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	if _, ok := g.started[commandID]; ok {
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	go g.flush(commandID)
}

// Forget removes commandID and cancels any pending timeout.
func (g *TerminalTurnGate) Forget(commandID string) {
	if commandID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.started, commandID)
	if h, ok := g.held[commandID]; ok {
		if h.fallback != nil {
			h.fallback.Stop()
		}
		delete(g.held, commandID)
	}
}

// IsStarted reports whether commandID has started (or timed out).
func (g *TerminalTurnGate) IsStarted(commandID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.started[commandID]
	return ok
}

// Close stops all pending fallback timers. Idempotent.
func (g *TerminalTurnGate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	for id, h := range g.held {
		if h.fallback != nil {
			h.fallback.Stop()
		}
		delete(g.held, id)
	}
}

func (g *TerminalTurnGate) timedOut(commandID string) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	if _, ok := g.held[commandID]; !ok {
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	g.flush(commandID)
}

func (g *TerminalTurnGate) flush(commandID string) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.started[commandID] = struct{}{}
	h, ok := g.held[commandID]
	if ok {
		if h.fallback != nil {
			h.fallback.Stop()
		}
		delete(g.held, commandID)
	}
	typist := g.typist
	g.mu.Unlock()

	if !ok || typist == nil {
		return
	}
	for _, text := range h.turns {
		if !typist(commandID, text) {
			return
		}
	}
}
