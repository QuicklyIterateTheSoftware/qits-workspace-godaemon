package codingagents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// typingTerminal is a terminal whose program writes each entered line to a file.
func typingTerminal(t *testing.T) (*CommandsAgentCommands, *commands.CommandRegistry, func() string) {
	t.Helper()
	dir := t.TempDir()
	reg := commands.NewCommandRegistry(dir, 300*time.Millisecond)
	t.Cleanup(reg.TerminateAll)
	entered := filepath.Join(dir, "entered")
	if _, err := reg.Start(commands.CommandSpec{ID: "t", Script: `echo READY; while IFS= read -r l; do printf '%s\n' "$l" >> entered; done`}); err != nil {
		t.Fatal(err)
	}
	reg.AwaitOutput("t", 0, 5*time.Second)
	return NewCommandsAgentCommands(nil, reg, nil), reg, func() string {
		raw, _ := os.ReadFile(entered)
		return string(raw)
	}
}

func TestATextThatCannotGetTheInputLineIsNotTyped(t *testing.T) {
	c, reg, entered := typingTerminal(t)
	c.typingWait = 50 * time.Millisecond
	end, _ := reg.BeginTyping("t")
	if got := c.SendKeystrokes("t", "message"); got != commands.GuardedInputLineBusy {
		t.Fatal(got)
	}
	reg.Input("t", TurnEnter())
	end()
	c.typingWait = TypingWait
	if got := c.SendKeystrokes("t", "again"); got != commands.GuardedInputWritten {
		t.Fatal(got)
	}
	for range 200 {
		if strings.HasSuffix(entered(), "again\n") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := entered(); got != "\nagain\n" {
		t.Fatalf("entered %q", got)
	}
}

func TestARenameKeepsTheInputLineAfterItsEnter(t *testing.T) {
	c, reg, entered := typingTerminal(t)
	done := make(chan commands.GuardedInput)
	go func() { done <- c.SendKeystrokesUnlessDraft("t", "/rename x") }()
	for range 500 {
		if entered() != "" {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if entered() != "/rename x\n" {
		t.Fatalf("entered %q", entered())
	}
	if _, ok := reg.BeginTyping("t"); ok {
		t.Fatal("the line is free right after the Enter")
	}
	if got := <-done; got != commands.GuardedInputWritten {
		t.Fatal(got)
	}
	end, ok := reg.BeginTyping("t")
	if !ok {
		t.Fatal("the line was not given back")
	}
	end()
}

func TestRemoteControlKeepsTheInputLineAfterItsEnter(t *testing.T) {
	c, reg, entered := typingTerminal(t)
	done := make(chan commands.GuardedInput)
	go func() { done <- c.SendKeystrokesUnlessDraft("t", RemoteControlCommand) }()
	for range 500 {
		if entered() != "" {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if entered() != RemoteControlCommand+"\n" {
		t.Fatalf("entered %q", entered())
	}
	if _, ok := reg.BeginTyping("t"); ok {
		t.Fatal("the line is free right after the Enter")
	}
	if got := <-done; got != commands.GuardedInputWritten {
		t.Fatal(got)
	}
	end, ok := reg.BeginTyping("t")
	if !ok {
		t.Fatal("the line was not given back")
	}
	end()
}
