package codingagents

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestTypePersonTurnStopsWhenTheHarnessIsNoLongerIdle(t *testing.T) {
	reg := commands.NewCommandRegistry(t.TempDir(), 300*time.Millisecond)
	t.Cleanup(reg.TerminateAll)
	if _, err := reg.Start(commands.CommandSpec{ID: "t", Script: "exec cat"}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", TerminalChunkChars) + "rest"
	idleFor := func(n int) func(func() bool) bool {
		return func(write func() bool) bool { n--; return n >= 0 && write() }
	}
	never := func(func() bool) bool { t.Fatal("asked for the Enter"); return false }

	typed, sure, submitted := TypePersonTurn(reg, "t", PersonTurn{Text: long, IfIdle: idleFor(1), Submit: never})
	if submitted || !sure || typed != long[:TerminalChunkChars] || !reg.HasDraft("t") {
		t.Fatalf("%v, %d characters", submitted, len(typed))
	}
	// Half a turn is not submitted, but replaced; the harness gets busy before that is done.
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{Text: long, Typed: long, Untouched: false, IfIdle: idleFor(1), Submit: never})
	if submitted || sure || typed != long {
		t.Fatal("typed over the person's draft")
	}
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{Text: "y" + long, Typed: long, Untouched: true, IfIdle: idleFor(1), Submit: never})
	if submitted || !sure || typed != long[:4] {
		t.Fatalf("%d characters are left", len(typed))
	}
	// Gone before the first Backspace: what the person changed stays theirs.
	reg.MarkDraft("t", false)
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{Text: long, Typed: long, Untouched: false, IfIdle: idleFor(0), Submit: never})
	if submitted || sure || typed != long {
		t.Fatal("took a changed line as its own")
	}
	asked := false
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{Text: "whole", Typed: "whole", Untouched: true, IfIdle: idleFor(0),
		Submit: func(enter func() bool) bool { asked = true; return enter() }})
	if !submitted || !sure || !asked || typed != "whole" || reg.HasDraft("t") {
		t.Fatal("text that is there needs its Enter only")
	}
	if _, _, submitted = TypePersonTurn(reg, "gone", PersonTurn{Text: "a", IfIdle: idleFor(9), Submit: never}); submitted {
		t.Fatal("no terminal")
	}
}

func TestAServerTurnWaitsForAnother(t *testing.T) {
	reg := commands.NewCommandRegistry(t.TempDir(), 300*time.Millisecond)
	t.Cleanup(reg.TerminateAll)
	if _, err := reg.Start(commands.CommandSpec{ID: "t", Script: "exec cat"}); err != nil {
		t.Fatal(err)
	}
	c := NewCommandsAgentCommands(nil, reg, nil)
	end, _ := reg.HoldInputLine("t")
	if got := c.SendKeystrokesUnlessDraft("t", "/rename x"); got != commands.GuardedInputHeldForDraft {
		t.Fatal(got)
	}
	end()
	if got := c.SendKeystrokesUnlessDraft("t", "/rename x"); got != commands.GuardedInputWritten {
		t.Fatal(got)
	}
}

func TestTypePersonTurnUnlessDialogErasesOnAbort(t *testing.T) {
	reg := commands.NewCommandRegistry(t.TempDir(), 300*time.Millisecond)
	t.Cleanup(reg.TerminateAll)
	var out strings.Builder
	if _, err := reg.Start(commands.CommandSpec{
		ID:     "t",
		Script: "stty raw -echo; exec cat",
		OnChunk: func(b []byte) {
			out.Write(b)
		},
	}); err != nil {
		t.Fatal(err)
	}
	idleFor := func(n int) func(func() bool) bool {
		return func(write func() bool) bool { n--; return n >= 0 && write() }
	}
	allow := func(n int) func(func() bool) bool {
		return func(write func() bool) bool { n--; return n >= 0 && write() }
	}
	noSubmit := func(func() bool) bool { return false }

	// Submit failure: erases typed multi-byte UTF-8 text and leaves HasDraft false.
	typed, sure, submitted := TypePersonTurn(reg, "t", PersonTurn{
		Text:         "/rename größe",
		IfIdle:       idleFor(9),
		Submit:       noSubmit,
		UnlessDialog: allow(9),
	})
	if submitted || !sure || typed != "" || reg.HasDraft("t") {
		t.Fatalf("submit abort: typed=%q sure=%v submitted=%v draft=%v", typed, sure, submitted, reg.HasDraft("t"))
	}

	// IfIdle failure mid-typing across chunks: erases what was typed and clears draft.
	long := strings.Repeat("a", TerminalChunkChars) + "tail"
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{
		Text:         long,
		IfIdle:       idleFor(1),
		Submit:       noSubmit,
		UnlessDialog: allow(9),
	})
	if submitted || !sure || typed != "" || reg.HasDraft("t") {
		t.Fatalf("IfIdle abort: typed=%d sure=%v submitted=%v draft=%v", len(typed), sure, submitted, reg.HasDraft("t"))
	}

	// UnlessDialog returns false (dialog open): writes nothing and keeps draft.
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{
		Text:         "/rename kept",
		IfIdle:       idleFor(9),
		Submit:       noSubmit,
		UnlessDialog: allow(0),
	})
	if submitted || !sure || typed != "/rename kept" || !reg.HasDraft("t") {
		t.Fatalf("dialog open: typed=%q sure=%v submitted=%v draft=%v", typed, sure, submitted, reg.HasDraft("t"))
	}

	// Early HasDraft return: does not call UnlessDialog and leaves draft alone.
	called := false
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{
		Text:         "/rename kept",
		Typed:        "/rename kept",
		Untouched:    false,
		IfIdle:       idleFor(9),
		Submit:       noSubmit,
		UnlessDialog: func(write func() bool) bool { called = true; return write() },
	})
	if called || submitted || sure || typed != "/rename kept" || !reg.HasDraft("t") {
		t.Fatalf("early draft: called=%v typed=%q sure=%v submitted=%v draft=%v", called, typed, sure, submitted, reg.HasDraft("t"))
	}

	// UnlessDialog turns false between chunks: stops mid-erase and keeps remaining text as draft.
	reg.MarkDraft("t", false)
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{
		Text:         long,
		IfIdle:       idleFor(9),
		Submit:       noSubmit,
		UnlessDialog: allow(1),
	})
	if submitted || !sure || typed != long[:4] || !reg.HasDraft("t") {
		t.Fatalf("mid-erase stop: typed=%q sure=%v submitted=%v draft=%v", typed, sure, submitted, reg.HasDraft("t"))
	}

	// Untouched=false with IfIdle failing on first Backspace (sure=false): UnlessDialog is not called.
	reg.MarkDraft("t", false)
	called = false
	typed, sure, submitted = TypePersonTurn(reg, "t", PersonTurn{
		Text:         "/rename new",
		Typed:        "/rename old",
		Untouched:    false,
		IfIdle:       idleFor(0),
		Submit:       noSubmit,
		UnlessDialog: func(write func() bool) bool { called = true; return write() },
	})
	if called || submitted || sure || typed != "/rename old" || !reg.HasDraft("t") {
		t.Fatalf("unsure abort: called=%v typed=%q sure=%v submitted=%v draft=%v", called, typed, sure, submitted, reg.HasDraft("t"))
	}

	// Verify EraseEnd handles multi-byte UTF-8 runes.
	keys, rest := EraseEnd("/rename größe")
	if len(keys) != 13 || rest != "" {
		t.Fatalf("EraseEnd: len=%d rest=%q", len(keys), rest)
	}
	keys, rest = EraseEnd(long)
	if len(keys) != TerminalChunkChars || rest != long[:4] {
		t.Fatalf("EraseEnd long: len=%d rest=%q", len(keys), rest)
	}
}
