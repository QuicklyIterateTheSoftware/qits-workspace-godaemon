package codingagents

import (
	"bytes"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// PersonTurn is one server turn for a terminal that a person works in (qits-4756). It is submitted
// only if the harness stays idle at its prompt from the first character to the Enter.
type PersonTurn struct {
	Text string
	// Typed is what an earlier attempt left in the input line. Untouched: the person has typed
	// nothing since, so it is still there as it was.
	Typed     string
	Untouched bool
	// IfIdle calls write, for one piece of text, only if the harness is idle and stays so meanwhile.
	IfIdle func(write func() bool) bool
	// Submit asks once more, and calls enter only if the harness is still idle.
	Submit func(enter func() bool) bool
	// UnlessDialog, when set, erases what an aborted attempt left in the input line by calling write
	// for each piece of Backspaces unless a dialog is open or may open meanwhile (qits-5667).
	UnlessDialog func(write func() bool) bool
}

// TypePersonTurn types turn and presses Enter. The caller has the input line (HoldInputLine). When
// the harness is no longer idle it stops and presses nothing more: a key could answer a dialog. The
// text then stays in the input line, marked as a draft, and typed says what is there — unless
// UnlessDialog is set and can erase it safely. The next attempt submits what is left as it is, or
// replaces it when the person may have changed it. sure is false when they may have, and this
// attempt wrote nothing over it.
func TypePersonTurn(registry *commands.CommandRegistry, commandID string, turn PersonTurn) (typed string, sure, submitted bool) {
	typed, sure = turn.Typed, turn.Untouched
	if typed != "" && turn.Untouched {
		registry.MarkDraft(commandID, false) // the draft is this turn's own
	}
	if registry.HasDraft(commandID) {
		return typed, sure, false
	}
	defer func() {
		if typed != "" && !submitted {
			registry.MarkDraft(commandID, true)
		}
	}()

	erase := func() {
		if turn.UnlessDialog == nil || !sure {
			return
		}
		for typed != "" {
			keys, rest := EraseEnd(typed)
			if !turn.UnlessDialog(func() bool { return registry.Input(commandID, keys) }) {
				return
			}
			typed = rest
			if typed != "" {
				time.Sleep(TerminalChunkPause)
			}
		}
	}

	if typed != TurnOneLine(turn.Text) || !turn.Untouched {
		for typed != "" { // Backspace does nothing in a line that is empty already
			keys, rest := EraseEnd(typed)
			if !turn.IfIdle(func() bool { return registry.Input(commandID, keys) }) {
				erase()
				return typed, sure, false
			}
			typed, sure = rest, true
			time.Sleep(TerminalChunkPause)
		}
		for _, chunk := range TurnChunks(turn.Text) {
			mark := registry.OutputMark(commandID)
			if !turn.IfIdle(func() bool { return registry.Input(commandID, chunk) }) {
				erase()
				return typed, sure, false
			}
			typed, sure = typed+string(chunk), true
			if len(chunk) > 0 && !registry.AwaitOutput(commandID, mark, ConsumeTimeout) {
				return typed, sure, false // the harness does not read
			}
			time.Sleep(TerminalChunkPause)
		}
		time.Sleep(SubmitPause)
	}
	if turn.Submit(func() bool { return registry.Input(commandID, TurnEnter()) }) {
		return typed, sure, true
	}
	erase()
	return typed, sure, false
}

// EraseEnd returns the Backspaces for the end of typed, at most one piece, and what they leave.
func EraseEnd(typed string) (keys []byte, rest string) {
	count := min(utf8.RuneCountInString(typed), TerminalChunkChars)
	for range count {
		_, size := utf8.DecodeLastRuneInString(typed)
		typed = typed[:len(typed)-size]
	}
	return bytes.Repeat([]byte{0x7f}, count), typed
}
