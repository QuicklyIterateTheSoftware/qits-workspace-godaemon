package workspacemode

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// The dialogs that a harness shows before its input prompt, such as a sign-in (qits-5269).

// harnessStarts are the harnesses, and the first hook of each once a person is past its dialogs.
var harnessStarts = map[string]struct {
	harness     apigen.AgentType
	event, body string
}{
	"Claude Code":          {apigen.AgentTypeClaude, "SessionStart", `"source":"startup"`},
	"Claude Code, resumed": {apigen.AgentTypeClaude, "SessionStart", `"source":"resume"`},
	"Kimi":                 {apigen.AgentTypeKimi, "SessionStart", `"source":"startup"`},
	"Antigravity":          {apigen.AgentTypeAgy, "PreInvocation", `"lastUserInput":"hello"`},
}

// newStartDialog is a work agent whose terminal shows a dialog. The text is a stand-in: no real
// harness's screen is recorded here, and the daemon does not read it. What the dialog gets is entered
// as "dialog:<line>".
func newStartDialog(t *testing.T, req AgentStartRequest) *told {
	t.Helper()
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	s.pty.first = `echo 'Sign in? 1. Yes 2. No'; IFS= read -r l; printf 'dialog:%s\n' "$l" >> '` + s.pty.entered + `'; `
	req.AgentID, req.WorkID, req.WrapperBranch = "one", "qits-1", "ticket/qits-1"
	req.Surface, req.Mode = apigen.AgentSurfaceWorkspaceChat, apigen.AgentLaunchModeInteractive
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	return s
}

// untouched fails if the daemon typed anything, with or without its Enter.
func (s *told) untouched() {
	s.t.Helper()
	if lines, left := s.pty.lines(), s.rt.registry.Left(s.id); !slices.Equal(lines, []string{""}) || left != "" {
		s.t.Fatalf("typed into the dialog: %q, and %q without its Enter", lines, left)
	}
}

func TestAMessageWaitsForTheEndOfAStartDialog(t *testing.T) {
	for name, tc := range harnessStarts {
		t.Run(name, func(t *testing.T) {
			s := newStartDialog(t, AgentStartRequest{Harness: tc.harness})
			starting := apigen.AgentTurnResultReasonStarting.String()
			s.held("m1", starting)
			s.rt.terminalTurns.timeout = time.Nanosecond // the time for a start is over
			s.held("m1", starting)
			if tc.harness == apigen.AgentTypeAgy && !s.hooks.SyntheticSessionStart(s.id, "") {
				t.Fatal("no synthetic start")
			}
			s.hooks.ReportCurrent()
			s.held("m1", starting)
			if typed := s.rt.commands.SendKeystrokesUnlessDraft(s.id, "/rename x"); typed != commands.GuardedInputHeldForDialog {
				t.Fatalf("a rename: %s", typed)
			}
			said, err := s.rt.Turn("one", "no id")
			var refused *AgentWorktreeError
			if !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable || said.Delivered || s.pty.launches != 1 {
				t.Fatalf("%+v %v after %d launches", said, err, s.pty.launches)
			}
			s.untouched()

			s.types("1\r") // the person answers, and the harness goes on to its prompt
			s.entered("dialog:1")
			s.held("m1", starting)
			s.hook(tc.event, tc.body)
			for range 2 {
				if res, err := s.rt.Say("one", "m1", "do it"); err != nil || !res.Delivered || res.Restarted {
					t.Fatalf("%+v %v", res, err)
				}
			}
			s.entered("dialog:1", "do it")
		})
	}
}

func TestATurnWithoutAnIDWaitsForTheEndOfAStartDialog(t *testing.T) {
	for name, tc := range harnessStarts {
		t.Run(name, func(t *testing.T) {
			s := newStartDialog(t, AgentStartRequest{Harness: tc.harness})
			s.rt.terminalTurns.timeout = time.Hour
			said, err := s.rt.Turn("one", "do it")
			if err != nil || !said.Delivered || !said.Held {
				t.Fatalf("%+v %v", said, err)
			}
			s.rt.terminalTurns.timedOut(s.id, s.rt.terminalTurns.held[s.id])
			s.untouched()
			s.types("1\r")
			s.entered("dialog:1")
			s.hook(tc.event, tc.body)
			s.entered("dialog:1", "do it")
			if said, err := s.rt.Turn("one", "and that"); err != nil || !said.Delivered || said.Held {
				t.Fatalf("%+v %v", said, err)
			}
			s.entered("dialog:1", "do it", "and that")
		})
	}
}

func TestAHeldTurnIsNotTypedWhenTheStartTakesLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var typed []string
		gate := NewTerminalTurnGate(func(_, text string) commands.GuardedInput {
			typed = append(typed, text)
			return commands.GuardedInputWritten
		}, 0, nil)
		defer gate.Close()
		gate.Type("c", "one")
		gate.Type("c", "two")
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if len(typed) != 0 || gate.IsStarted("c") || !gate.Holds("c") {
			t.Fatalf("typed %q, started %v", typed, gate.IsStarted("c"))
		}
		gate.Started("c")
		synctest.Wait()
		if !slices.Equal(typed, []string{"one", "two"}) || gate.Holds("c") {
			t.Fatalf("typed %q", typed)
		}
	})
}

// An instruction that is too long for the command line is typed, so it waits as well.
func TestALongInstructionIsHeldUntilTheHarnessStarts(t *testing.T) {
	long := strings.Repeat("0123456789", 13_000)
	typed := make(chan string, 2)
	s := newStartDialog(t, AgentStartRequest{Instruction: long, InstructionID: "m1"})
	s.rt.terminalTurns.typist = func(_, text string) commands.GuardedInput {
		typed <- text
		return commands.GuardedInputWritten
	}
	s.say("m1", long, apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonStarting.String())
	s.untouched()
	s.hook("SessionStart", `"source":"startup"`)
	if text := <-typed; !strings.HasSuffix(text, long) {
		t.Fatalf("typed %d characters", len(text))
	}
	s.say("m1", long, apigen.AgentMessageStateTyped.String(), "")
	s.prompt(codingagents.TurnOneLine(long))
	s.say("m1", long, apigen.AgentMessageStateTaken.String(), "")
	if len(typed) != 0 {
		t.Fatal("typed twice")
	}
}

// An ad-hoc agent has a person at its terminal, and types its held turns by itself.
func TestAnAdhocAgentsStartDialog(t *testing.T) {
	for name, tc := range harnessStarts {
		t.Run(name, func(t *testing.T) {
			s := newPersonSession(t)
			cmd, _ := s.rt.store.Find(s.id)
			cmd.AgentType = tc.harness.String()
			s.rt.store.Put(cmd)
			s.rt.terminalTurns.timeout = time.Nanosecond
			s.turn("notice", true)
			if tc.harness == apigen.AgentTypeAgy {
				s.hooks.SyntheticSessionStart(s.id, "")
			}
			s.rt.typeHeld(s.rt.agents["one"])
			if s.queue() != 1 {
				t.Fatal("typed into the dialog")
			}
			s.says("m1", apigen.AgentTurnResultReasonStarting.String())
			s.hook(tc.event, tc.body)
			if tc.event != "SessionStart" {
				s.idles()
			}
			s.submitted("notice")
		})
	}
}
