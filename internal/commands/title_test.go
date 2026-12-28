package commands

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTitleTrackerOSC0AndOSC2TerminatorsAndChunks(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "OSC 0 BEL with sparkle UTF-8 containing 0x9c",
			input: "noise\x1b]0;✳ Claude Code\x07more",
			want:  []string{"✳ Claude Code"},
		},
		{
			name:  "OSC 2 ST",
			input: "\x1b]2;◐ Working...\x1b\\\x1b]2;✳ Done\x1b\\",
			want:  []string{"◐ Working...", "✳ Done"},
		},
		{
			name:  "multiple titles mixed BEL and ST",
			input: "\x1b]0;◐ one\x07text\x1b]2;◑ two\x1b\\\x1b]0;✳ three\x07",
			want:  []string{"◐ one", "◑ two", "✳ three"},
		},
		{
			name:  "empty title",
			input: "\x1b]0;\x07",
			want:  []string{""},
		},
		{
			name:  "ignored OSC codes",
			input: "\x1b]1;icon\x07\x1b]7;file:///tmp\x07\x1b]8;;https://example.com\x1b\\\x1b]52;c;" + strings.Repeat("A", 4096) + "\x07\x1b]0;✳ Real\x07",
			want:  []string{"✳ Real"},
		},
		{
			name:  "aborted OSC followed by CSI and new OSC",
			input: "\x1b]0;aborted\x1b[32mgreen\x1b]0;✳ Valid\x07",
			want:  []string{"✳ Valid"},
		},
		{
			name:  "aborted OSC immediately followed by new OSC",
			input: "\x1b]0;partial\x1b]2;✳ Replacement\x1b\\",
			want:  []string{"✳ Replacement"},
		},
		{
			name:  "aborted by CAN and SUB",
			input: "\x1b]0;cancel\x18\x1b]2;sub\x1a\x1b]0;✳ Kept\x07",
			want:  []string{"✳ Kept"},
		},
		{
			name:  "long param overflow ignored",
			input: "\x1b]00000;nope\x07\x1b]20;nope\x07\x1b]0;✳ Ok\x07",
			want:  []string{"✳ Ok"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/whole", func(t *testing.T) {
			var tr titleTracker
			var got []string
			tr.Write([]byte(tc.input), func(title string) { got = append(got, title) })
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
		t.Run(tc.name+"/byte-by-byte", func(t *testing.T) {
			var tr titleTracker
			var got []string
			raw := []byte(tc.input)
			for i := range raw {
				tr.Write(raw[i:i+1], func(title string) { got = append(got, title) })
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTitleTrackerBoundsAndUTF8Truncation(t *testing.T) {
	// Verify '✳' UTF-8 encoding indeed contains 0x9c (regression guard against C1 ST bug).
	if !bytes.Contains([]byte("✳"), []byte{0x9c}) {
		t.Fatal("expected ✳ UTF-8 encoding to contain 0x9c")
	}

	// Build a payload whose 256-byte cut falls inside a 3-byte UTF-8 rune.
	prefix := "✳ " + strings.Repeat("a", maxTitleBytes-len("✳ ")-1)
	longTitle := prefix + "✳" + strings.Repeat("b", 100)

	var tr titleTracker
	var got []string
	tr.Write([]byte("\x1b]0;"+longTitle+"\x07"), func(title string) { got = append(got, title) })
	if len(got) != 1 {
		t.Fatalf("expected 1 title, got %d", len(got))
	}
	if len(got[0]) > maxTitleBytes {
		t.Fatalf("title exceeded maxTitleBytes: %d > %d", len(got[0]), maxTitleBytes)
	}
	if !utf8.ValidString(got[0]) {
		t.Fatalf("truncated title is not valid UTF-8: %x", got[0])
	}
	if !strings.HasPrefix(got[0], "✳ ") {
		t.Fatalf("expected idle prefix preserved, got %q", got[0])
	}
	if got[0] != prefix {
		t.Fatalf("expected cut cleanly before split rune: got len %d, want len %d", len(got[0]), len(prefix))
	}
}

func TestCommandRegistryTerminalTitleAndInterruptTitleSeq(t *testing.T) {
	reg := NewCommandRegistry(t.TempDir(), time.Second)
	t.Cleanup(reg.TerminateAll)

	if title, seq := reg.TerminalTitle("missing"); title != "" || seq != 0 {
		t.Fatalf("missing session: got (%q, %d), want (\"\", 0)", title, seq)
	}
	if seq := reg.InterruptTitleSeq("missing"); seq != 0 {
		t.Fatalf("missing session InterruptTitleSeq: got %d, want 0", seq)
	}

	// Put the PTY in raw mode (like a TUI) so Esc (0x1b) and Ctrl-C (0x03) are read as plain bytes.
	script := `stty raw -echo; printf '\033]0;◐ Thinking\007'; while dd bs=1 count=1 >/dev/null 2>&1; do printf '\033]0;✳ Idle\007'; done`
	if _, err := reg.Start(CommandSpec{ID: "cmd-title", Script: script}); err != nil {
		t.Fatal(err)
	}

	waitTitle := func(wantTitle string, minSeq uint64) uint64 {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			title, seq := reg.TerminalTitle("cmd-title")
			if title == wantTitle && seq >= minSeq {
				return seq
			}
			time.Sleep(10 * time.Millisecond)
		}
		title, seq := reg.TerminalTitle("cmd-title")
		t.Fatalf("timed out waiting for title %q (seq>=%d), got (%q, %d)", wantTitle, minSeq, title, seq)
		return 0
	}

	seq1 := waitTitle("◐ Thinking", 1)

	// Server Interrupt records pre-Esc titleSeq before writing Esc.
	if !reg.Interrupt("cmd-title") {
		t.Fatal("Interrupt returned false")
	}
	if got := reg.InterruptTitleSeq("cmd-title"); got != seq1 {
		t.Fatalf("InterruptTitleSeq after Interrupt = %d, want %d", got, seq1)
	}
	seq2 := waitTitle("✳ Idle", seq1+1)

	// Person Ctrl-C records pre-interrupt titleSeq before writing Ctrl-C.
	if !reg.PersonInput("cmd-title", []byte{0x03}) {
		t.Fatal("PersonInput returned false")
	}
	if got := reg.InterruptTitleSeq("cmd-title"); got != seq2 {
		t.Fatalf("InterruptTitleSeq after PersonInput Ctrl-C = %d, want %d", got, seq2)
	}
	waitTitle("✳ Idle", seq2+1)
}
