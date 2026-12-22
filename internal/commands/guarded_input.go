package commands

import (
	"regexp"
	"strings"
	"sync"
)

// GuardedInput reports what became of keystrokes the server offered a terminal.
type GuardedInput int

const (
	// GuardedInputWritten indicates the bytes were written to the terminal.
	GuardedInputWritten GuardedInput = iota
	// GuardedInputHeldForDraft indicates nothing was written because the person's
	// browser terminal left an unsent draft in the input line.
	GuardedInputHeldForDraft
	// GuardedInputNotRunning indicates nothing was written because the command is
	// not a running terminal session.
	GuardedInputNotRunning
	// GuardedInputLineBusy indicates nothing was written because other typed text had the
	// input line all the time that the caller could wait. The terminal runs.
	GuardedInputLineBusy
)

// String returns the exact Java enum name.
func (g GuardedInput) String() string {
	switch g {
	case GuardedInputWritten:
		return "WRITTEN"
	case GuardedInputHeldForDraft:
		return "HELD_FOR_DRAFT"
	case GuardedInputNotRunning:
		return "NOT_RUNNING"
	case GuardedInputLineBusy:
		return "LINE_BUSY"
	default:
		return "UNKNOWN"
	}
}

// TerminalReportPattern matches control sequences a terminal emulator emits on
// its own rather than the person typing:
//   - focus in/out:            ESC [ I, ESC [ O
//   - SGR mouse reports:       ESC [ < b ; x ; y M|m
//   - urxvt mouse reports:     ESC [ b ; x ; y M
//   - X10 mouse reports:       ESC [ M <3 bytes>
//   - primary/secondary DA:    ESC [ ? ... c, ESC [ > ... c
//   - DSR/CPR cursor reports:  ESC [ ... R, ESC [ ... n
//   - kitty keyboard state:    ESC [ ? ... u (a key has no "?")
//   - mode reports:            ESC [ ? ... $ y, ESC [ ? 997 ; ... n
//   - window size:             ESC [ ... t
//   - version, capabilities:   ESC P ... ESC \
//   - OSC responses:           ESC ] ... (BEL | ESC \)
//   - bracketed paste markers: ESC [ 200 ~, ESC [ 201 ~ (markers only; pasted text stays!)
//
// Java's CommandSession.TERMINAL_REPORTS covered focus and SGR/urxvt/X10 mouse
// reports; DA/OSC/DSR/bracketed-paste marker stripping prevents those
// terminal-generated replies from spuriously pinning the draft flag too.
var TerminalReportPattern = regexp.MustCompile(
	`\x1b\[[IO]` +
		`|\x1b\[<\d+;\d+;\d+[Mm]` +
		`|\x1b\[\d+;\d+;\d+M` +
		`|\x1b\[M[\s\S]{3}` +
		`|\x1b\[\?[0-9;]*(?:[cun]|\$y)` +
		`|\x1b\[[0-9;]*\$y` +
		`|\x1b\[[0-9;]+t` +
		`|\x1bP[^\x1b]*\x1b\\` +
		`|\x1b\[>[0-9;]*c` +
		`|\x1b\[[0-9;]*[Rn]` +
		`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)` +
		`|\x1b\[20[01]~`,
)

// StripTerminalReports removes terminal-generated report sequences from text,
// leaving human keystrokes (and pasted text content) intact.
func StripTerminalReports(text string) string {
	return TerminalReportPattern.ReplaceAllString(text, "")
}

// DraftTracker tracks whether a browser terminal user has typed unsent text in
// a terminal's input line. Port of Java's CommandSession.personInput draft rule.
//
// DraftTracker is safe for concurrent use.
type DraftTracker struct {
	mu             sync.Mutex
	draft          bool
	lastPersonChar byte
	keys           uint64
}

// ObservePersonInput updates draft state from a chunk of bytes sent by the
// attached browser terminal. Server-injected bytes must NOT be passed here.
func (t *DraftTracker) ObservePersonInput(data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.observeLocked(data)
}

// observeLocked updates draft state assuming caller holds any external lock
// alongside t.mu (or calls via ObservePersonInput).
func (t *DraftTracker) observeLocked(data []byte) {
	text := StripTerminalReports(string(data))
	if text == "" {
		return
	}
	t.keys++
	last := strings.LastIndexByte(text, '\r')
	if nl := strings.LastIndexByte(text, '\n'); nl > last {
		last = nl
	}
	if last < len(text)-1 {
		t.draft = true
	} else {
		// xterm.js sends one frame per keystroke, so the backslash or ESC
		// before a continuation Enter is usually the previous frame's last byte.
		var before byte
		if last > 0 {
			before = text[last-1]
		} else {
			before = t.lastPersonChar
		}
		t.draft = before == '\x1b' || before == '\\'
	}
	t.lastPersonChar = text[len(text)-1]
}

// HasDraft reports whether the person left something typed but unsubmitted.
func (t *DraftTracker) HasDraft() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.draft
}

// Keys counts the person's inputs so far.
func (t *DraftTracker) Keys() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.keys
}

// SetDraft explicitly sets the draft flag (for CommandRegistry.MarkDraft).
func (t *DraftTracker) SetDraft(hasDraft bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.draft = hasDraft
	if !hasDraft {
		t.lastPersonChar = 0
	}
}
