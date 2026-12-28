package commands

import (
	"regexp"
	"strings"
	"sync"
	"time"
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
	// GuardedInputHeldForDialog indicates the text was not submitted because a dialog is open in the
	// terminal, or may open any moment. A part of it may be left in the input line (DraftTracker.Left).
	GuardedInputHeldForDialog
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
	case GuardedInputHeldForDialog:
		return "HELD_FOR_DIALOG"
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

// DraftTracker tracks whether the person at a terminal has left unsent text in its input line. It
// started as Java's CommandSession.personInput draft rule.
//
// Text that was typed and erased again is no draft (qits-4979). The tracker counts what is typed
// and what Backspace and Ctrl-C take away, and may count too much but never too little. A
// key whose effect on the line is not known, such as an arrow that recalls an older prompt, leaves a
// draft until Enter.
//
// DraftTracker is safe for concurrent use.
type DraftTracker struct {
	mu      sync.Mutex
	typed   int  // characters in the line
	unknown bool // the line may hold more than typed says
	shell   bool // a "!" may have set the harness to its shell mode, where a turn would be a command
	pasting bool
	before  byte   // the person's last byte, for an Enter that only breaks the line
	keys    uint64 // inputs
	other   uint64 // keys that do more than edit the line

	// What keys was at the last visible text, and at the last Enter, Esc or Ctrl-C: a dialog takes the
	// keys before those.
	text, closer uint64
	interrupts   uint64 // each Esc and Ctrl-C, also those of the daemon
	interrupted  time.Time
	emptyAt      uint64 // what keys was at the last of them that came without a draft
	left         string
}

// ObservePersonInput updates draft state from a chunk of bytes sent by the
// attached browser terminal. Server-injected bytes must NOT be passed here.
func (t *DraftTracker) ObservePersonInput(data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.observeLocked(data)
}

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// controlKeys are Backspace, Ctrl-C and Ctrl-U as the kitty protocol and xterm's modifyOtherKeys send
// them. Shift-Tab changes the harness's mode, and Page Up and Page Down scroll: none touches the line.
var controlKeys = strings.NewReplacer(
	"\x1b[99;5u", "\x03", "\x1b[117;5u", "\x15", "\x1b[127u", "\x7f",
	"\x1b[27;5;99~", "\x03", "\x1b[27;5;117~", "\x15",
	"\x1b[Z", "", "\x1b[5~", "", "\x1b[6~", "")

// observeLocked updates draft state assuming caller holds any external lock
// alongside t.mu (or calls via ObservePersonInput).
func (t *DraftTracker) observeLocked(data []byte) {
	text := string(data)
	if key := StripTerminalReports(text); key != "" {
		t.keys++
		if !t.pasting && !strings.Contains(text, pasteStart) {
			key = controlKeys.Replace(key)
			if isInterrupt(key) {
				t.interruptLocked()
			} else if strings.HasSuffix(key, "\r") || strings.HasSuffix(key, "\n") {
				t.closer = t.keys
			}
		}
	}
	for text != "" {
		if t.pasting { // no byte of a pasted text is a key
			pasted, rest, ended := strings.Cut(text, pasteEnd)
			if pasted != "" {
				t.unknown, t.text = true, t.keys
				t.before = pasted[len(pasted)-1]
			}
			t.pasting, text = !ended, rest
			continue
		}
		keyed, rest, pastes := strings.Cut(text, pasteStart)
		t.keyedLocked(controlKeys.Replace(StripTerminalReports(keyed)))
		t.pasting, text = pastes, rest
	}
}

func (t *DraftTracker) keyedLocked(text string) {
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == '\r' || c == '\n':
			t.other++
			// xterm.js sends one frame per keystroke, so the backslash or ESC before a
			// continuation Enter is usually the previous frame's last byte.
			// An Enter that sends nothing leaves the shell mode on.
			t.shell = t.shell && t.typed <= 1
			t.unknown = t.before == 0x1b || t.before == '\\' || t.shell
			t.typed = 0
		case c == 0x7f || c == 0x08:
			t.typed = max(0, t.typed-1)
		case c == 0x03:
			t.typed = 0
		case c == 0x15: // clears a part of the line at least, and never adds to it
			if t.shell {
				t.typed = min(t.typed, 1)
			}
		case c == '!': // typed says too much at times, so any may be the first of the line
			t.typed++
			t.shell, t.unknown, t.text = true, true, t.keys
			t.other++
		case c < 0x20: // Tab completes, ESC begins every special key
			t.other++
			t.unknown = true
			if c == 0x1b && i+1 < len(text) && text[i+1] != '\r' && text[i+1] != '\n' {
				t.before = text[len(text)-1]
				if end := strings.IndexAny(text[i:], "\r\n"); end >= 0 {
					i += end - 1
					t.before = text[i]
					continue
				}
				return
			}
		case c&0xc0 != 0x80: // not the rest of a character
			t.typed++
			if c != ' ' { // a space is also what marks an option
				t.text = t.keys
			}
		}
		t.before = c
	}
}

// isInterrupt: an Esc or a Ctrl-C. xterm.js sends a frame for each key, so an ESC with something behind
// it begins another key.
func isInterrupt(key string) bool {
	return strings.Trim(key, "\x1b") == "" || strings.Contains(key, "\x1b[27u") || strings.Contains(key, "\x03")
}

// Interrupt counts an Esc that the daemon sends.
func (t *DraftTracker) Interrupt() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.interruptLocked()
}

func (t *DraftTracker) interruptLocked() {
	t.interrupts++
	t.interrupted = time.Now()
	t.closer = t.keys
	if t.typed == 0 && !t.unknown {
		t.emptyAt = t.keys
	}
}

// OnlyInterrupted reports whether an Esc or a Ctrl-C was the last key, and came without a draft.
func (t *DraftTracker) OnlyInterrupted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.emptyAt == t.keys
}

// Interrupts counts each Esc and Ctrl-C so far.
func (t *DraftTracker) Interrupts() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.interrupts
}

// InterruptedAt is when the last of them came.
func (t *DraftTracker) InterruptedAt() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.interrupted
}

// LastKeys tells what Keys was at the last visible text, and at the last Enter, Esc or Ctrl-C.
func (t *DraftTracker) LastKeys() (text, closer uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.text, t.closer
}

// Left is the server's own text that is in the line without its Enter. It is no draft: the next server
// text erases it first.
func (t *DraftTracker) Left() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.left
}

// SetLeft sets what Left tells.
func (t *DraftTracker) SetLeft(text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.left = text
}

// HasDraft reports whether the person left something typed but unsubmitted.
func (t *DraftTracker) HasDraft() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.typed > 0 || t.unknown
}

// Keys counts the person's inputs so far.
func (t *DraftTracker) Keys() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.keys
}

// OtherKeys counts the person's keys that do more than edit the input line: such a key may have
// opened a menu.
func (t *DraftTracker) OtherKeys() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.other
}

// SetDraft explicitly sets the draft flag (for CommandRegistry.MarkDraft).
func (t *DraftTracker) SetDraft(hasDraft bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setDraftLocked(hasDraft)
}

// ClearDraft clears the draft flag, unless Keys is not keys any more.
func (t *DraftTracker) ClearDraft(keys uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.keys == keys {
		t.setDraftLocked(false)
	}
}

func (t *DraftTracker) setDraftLocked(hasDraft bool) {
	t.unknown = hasDraft
	if !hasDraft {
		t.typed, t.before, t.shell = 0, 0, false
	}
}
