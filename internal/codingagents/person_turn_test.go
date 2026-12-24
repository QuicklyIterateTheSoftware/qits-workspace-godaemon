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
