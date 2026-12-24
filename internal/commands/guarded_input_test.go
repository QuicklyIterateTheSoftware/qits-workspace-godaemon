package commands

import (
	"io"
	"testing"
	"time"
)

func TestDraftTrackerAndTerminalReportStripping(t *testing.T) {
	var dt DraftTracker
	if dt.HasDraft() {
		t.Fatal("fresh tracker must have no draft")
	}

	dt.ObservePersonInput([]byte("h"))
	if !dt.HasDraft() {
		t.Fatal("typed character should set draft")
	}
	dt.ObservePersonInput([]byte("\r"))
	if dt.HasDraft() {
		t.Fatal("Enter should clear draft")
	}

	// Text after last newline keeps draft set.
	dt.ObservePersonInput([]byte("done\rnext"))
	if !dt.HasDraft() {
		t.Fatal("text after last CR should set draft")
	}
	dt.ObservePersonInput([]byte("line\n"))
	if dt.HasDraft() {
		t.Fatal("LF should clear draft")
	}

	// A key in the kitty protocol is a key.
	dt.ObservePersonInput([]byte("\x1b[97;5u"))
	if !dt.HasDraft() {
		t.Fatal("a kitty key should set draft")
	}
	dt.ObservePersonInput([]byte("\r"))

	// Arrow keys conservatively set draft.
	dt.ObservePersonInput([]byte("\x1b[A"))
	if !dt.HasDraft() {
		t.Fatal("arrow key should set draft")
	}
	dt.ObservePersonInput([]byte("\r"))

	// Meta+Enter and backslash-Enter continuations do NOT clear draft.
	dt.ObservePersonInput([]byte("multi"))
	dt.ObservePersonInput([]byte("\x1b\r"))
	if !dt.HasDraft() {
		t.Fatal("Meta+Enter should keep draft")
	}
	dt.ObservePersonInput([]byte("\\"))
	dt.ObservePersonInput([]byte("\r"))
	if !dt.HasDraft() {
		t.Fatal("backslash-Enter across frames should keep draft")
	}
	dt.ObservePersonInput([]byte("\r"))
	if dt.HasDraft() {
		t.Fatal("plain Enter should clear draft")
	}

	// Focus, mouse (SGR/urxvt/X10), DA, DSR, OSC (BEL & ST), and empty bracketed paste are stripped.
	reports := []string{
		"\x1b[I",
		"\x1b[O",
		"\x1b[?1u",
		"\x1b[?2026;2$y",
		"\x1b[4;1$y",
		"\x1b[?997;1n",
		"\x1b[8;40;120t",
		"\x1bP>|xterm(390)\x1b\\",
		"\x1b[<35;40;12M",
		"\x1b[<64;40;12M\x1b[<64;40;12M",
		"\x1b[<0;10;5M\x1b[<0;10;5m",
		"\x1b[32;40;12M",
		"\x1b[M !!",
		"\x1b[?1;2c",
		"\x1b[>0;276;0c",
		"\x1b[24;80R",
		"\x1b[0n",
		"\x1b]10;rgb:ffff/ffff/ffff\x07",
		"\x1b]11;rgb:0000/0000/0000\x1b\\",
		"\x1b[200~\x1b[201~",
	}
	for _, r := range reports {
		dt.ObservePersonInput([]byte(r))
		if dt.HasDraft() {
			t.Fatalf("terminal report %q must not set draft", r)
		}
	}

	// Pasted content inside bracketed paste markers IS a draft.
	dt.ObservePersonInput([]byte("\x1b[200~hello\x1b[201~"))
	if !dt.HasDraft() {
		t.Fatal("pasted text must set draft")
	}
	// Terminal reports must not clear an active draft either.
	dt.ObservePersonInput([]byte("\x1b[O\x1b[<0;10;5M"))
	if !dt.HasDraft() {
		t.Fatal("terminal reports must not clear draft")
	}

	// Explicit MarkDraft / SetDraft.
	dt.SetDraft(false)
	if dt.HasDraft() {
		t.Fatal("SetDraft(false) should clear draft")
	}
	dt.SetDraft(true)
	if !dt.HasDraft() {
		t.Fatal("SetDraft(true) should set draft")
	}
}

// writePty is a terminal that only tells of what is written to it.
type writePty struct{ onWrite func(data []byte) }

func (p writePty) Read([]byte) (int, error) { return 0, io.EOF }
func (p writePty) Write(data []byte) (int, error) {
	p.onWrite(data)
	return len(data), nil
}
func (writePty) Close() error      { return nil }
func (writePty) SlavePath() string { return "" }
func (writePty) Resize(int, int)   {}

// The terminal echoes a key as soon as it has it, and who sees the echo may ask for the draft at
// once (qits-4835).
func TestADraftIsKnownBeforeTheTerminalHasIt(t *testing.T) {
	var s *CommandSession
	var drafts []bool
	pty := writePty{onWrite: func([]byte) { drafts = append(drafts, s.HasDraft()) }}
	s = newCommandSession("c", nil, pty, time.Second, nil, nil, nil, nil, nil)
	if err := s.PersonInput([]byte("half")); err != nil {
		t.Fatal(err)
	}
	if err := s.PersonInput([]byte(" done\r")); err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 2 || !drafts[0] || drafts[1] {
		t.Fatalf("draft at each write = %v, want [true false]", drafts)
	}
}

// Text that was typed and erased again is no draft; a key that may have changed the line leaves one
// until Enter (qits-4979).
func TestADraftIsWhatIsLeftInTheLine(t *testing.T) {
	for _, c := range []struct {
		keys  []string
		draft bool
		other uint64
	}{
		{[]string{"a", "b", "\x7f", "\x7f"}, false, 0},
		{[]string{"ab", "\x7f"}, true, 0},
		{[]string{"\x7f"}, false, 0},
		{[]string{"\x7f", "a"}, true, 0},
		{[]string{"é", "\x7f"}, false, 0},
		{[]string{"\xc3", "\xa9", "\x7f"}, false, 0},
		{[]string{"half a line", "\x15"}, true, 0}, // a part of a long line may be left
		{[]string{"!", "\x03"}, true, 1},           // still the shell mode
		{[]string{"!ls", "\x7f\x7f\x7f"}, true, 1},
		{[]string{"a", "\x15", "!", "\x7f\x7f"}, true, 1},
		{[]string{"!", "\r"}, true, 2},
		{[]string{"!ls", "\x15", "\r"}, true, 2},
		{[]string{"!", "\r", "ls\r"}, false, 3},
		{[]string{"!ls\r"}, false, 2},
		{[]string{"half a line", "\x03"}, false, 0},
		{[]string{"half a line", "\x1b[99;5u"}, false, 0},
		{[]string{"\x1b[Z", "\x1b[5~", "\x1b[6~"}, false, 0},
		{[]string{"\x1b[<64;10;5M", "\x1b[I"}, false, 0},
		{[]string{"\x1b[A"}, true, 1},
		{[]string{"\x1b[A", "\x7f", "\x03"}, true, 1}, // the line may hold an older prompt
		{[]string{"\x1b[A", "\r"}, false, 2},
		{[]string{"\x1b[A\r"}, false, 2},
		{[]string{"\t"}, true, 1},
		{[]string{"/model\r"}, false, 1},
		{[]string{"a\x1b", "\r"}, true, 2},
		{[]string{"\x1b[200~a\n\x1b[201~"}, true, 0}, // its line break is no Enter
		{[]string{"\x1b[200~a", "b\r", "\x1b[201~", "\x7f\x7f\x7f"}, true, 0},
		{[]string{"\x1b[200~a\r\x1b[201~", "\r"}, false, 1},
	} {
		var dt DraftTracker
		for _, k := range c.keys {
			dt.ObservePersonInput([]byte(k))
		}
		if dt.HasDraft() != c.draft || dt.OtherKeys() != c.other {
			t.Errorf("%q: draft %v, %d other keys; want %v, %d", c.keys, dt.HasDraft(), dt.OtherKeys(), c.draft, c.other)
		}
	}
}

func TestWhatCountsAsAnInterrupt(t *testing.T) {
	for _, c := range []struct {
		frame string
		want  uint64
	}{
		{"\x1b", 1}, {"\x03", 1}, {"\x1b[27u", 1}, {"\x1b[99;5u", 1}, {"\x1b\x1b", 1},
		{"\x1b[A", 0}, {"\x1bd", 0}, {"\x1b\r", 0}, {"a", 0}, {"\r", 0}, {"\x1b[I", 0}, {"\x1b[200~\x03\x1b[201~", 0},
	} {
		var dt DraftTracker
		dt.ObservePersonInput([]byte(c.frame))
		if dt.Interrupts() != c.want {
			t.Errorf("%q: %d, want %d", c.frame, dt.Interrupts(), c.want)
		}
	}
}
