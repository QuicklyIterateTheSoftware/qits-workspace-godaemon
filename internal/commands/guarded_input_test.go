package commands

import "testing"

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
