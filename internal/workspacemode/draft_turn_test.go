package workspacemode

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// Un-ID'd turns (such as /compact) must not type behind a person's draft (qits-5790).

func assertTurn503(t *testing.T, res AgentTurnResult, err error, launches int) {
	t.Helper()
	var refused *AgentWorktreeError
	if !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable || res.Delivered || launches != 1 {
		t.Fatalf("got %+v %v after %d launches, want 503 undelivered without relaunch", res, err, launches)
	}
}

func TestTurnWithoutIDRefusedBesideDraftAcrossHarnesses(t *testing.T) {
	for name, tc := range harnessStarts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStartDialog(t, AgentStartRequest{Harness: tc.harness})
			s.types("1\r")
			s.entered("dialog:1")
			s.hook(tc.event, tc.body)

			// Typed draft: Turn("/compact") returns 503, types nothing, leaves HasDraft true.
			s.types("half written")
			if !s.rt.registry.HasDraft(s.id) {
				t.Fatal("expected HasDraft true after typing")
			}
			res, err := s.rt.Turn("one", "/compact")
			assertTurn503(t, res, err, s.pty.launches)
			if !s.rt.registry.HasDraft(s.id) || s.rt.registry.Left(s.id) != "" {
				t.Fatalf("draft=%v left=%q", s.rt.registry.HasDraft(s.id), s.rt.registry.Left(s.id))
			}
			s.entered("dialog:1")

			// Person submits their draft intact; then /compact types and sends cleanly.
			s.types("\r")
			s.entered("dialog:1", "half written")
			if s.rt.registry.HasDraft(s.id) {
				t.Fatal("expected HasDraft false after Enter")
			}
			res, err = s.rt.Turn("one", "/compact")
			if err != nil || !res.Delivered || res.Restarted || res.Held {
				t.Fatalf("after draft cleared: %+v %v", res, err)
			}
			s.entered("dialog:1", "half written", "/compact")
		})
	}
}

func TestTurnWithoutIDRefusedAfterEscRecallsDraft(t *testing.T) {
	s := newTold(t)
	s.prompt("PLATFORM one")

	// Person presses Esc, recalling text into the input line (HasDraft true).
	s.types("\x1b")
	s.types("PLATFORM one")
	if !s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected HasDraft true after Esc")
	}

	res, err := s.rt.Turn("one", "/compact")
	assertTurn503(t, res, err, s.pty.launches)
	if !s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected HasDraft to remain true")
	}
	s.say("m1", "next message", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDraft.String())
	s.entered("")

	// Person submits the recalled draft; /compact was not appended to it.
	s.types("\r")
	s.entered("PLATFORM one")
	if s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected HasDraft false after Enter")
	}

	res, err = s.rt.Turn("one", "/compact")
	if err != nil || !res.Delivered || res.Restarted || res.Held {
		t.Fatalf("after draft submitted: %+v %v", res, err)
	}
	s.entered("PLATFORM one", "/compact")
}

func TestPersonKeystrokeDuringCompactSubmitPauseBecomesDraft(t *testing.T) {
	s := newTold(t)

	type turnOut struct {
		res AgentTurnResult
		err error
	}
	done := make(chan turnOut, 1)
	go func() {
		res, err := s.rt.Turn("one", "/compact")
		done <- turnOut{res, err}
	}()
	s.halfway("/compact")

	personDone := make(chan struct{})
	go func() {
		s.types("my prompt")
		close(personDone)
	}()

	out := <-done
	if out.err != nil || !out.res.Delivered || out.res.Restarted {
		t.Fatalf("turn failed: %+v %v", out.res, out.err)
	}
	<-personDone

	s.entered("/compact")
	if !s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected person keystroke to remain as an unsent draft")
	}

	// A follow-up /compact is refused while that draft stands.
	res, err := s.rt.Turn("one", "/compact")
	assertTurn503(t, res, err, s.pty.launches)
	s.entered("/compact")

	// Submitting the person's draft sends it cleanly on its own line.
	s.types("\r")
	s.entered("/compact", "my prompt")
}

func TestConcurrentMarkDraftBeforeEnterAbortsTurnWith503(t *testing.T) {
	s := newTold(t)

	type turnOut struct {
		res AgentTurnResult
		err error
	}
	done := make(chan turnOut, 1)
	go func() {
		res, err := s.rt.Turn("one", "/compact")
		done <- turnOut{res, err}
	}()
	s.halfway("/compact")
	s.rt.registry.MarkDraft(s.id, true)

	out := <-done
	assertTurn503(t, out.res, out.err, s.pty.launches)
	s.entered("")
	if !s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected HasDraft true")
	}
}

func TestHeldTurnInTerminalTurnGateWaitsWhileDraftStands(t *testing.T) {
	s := newTold(t)
	gate := NewTerminalTurnGate(s.pty.SendKeystrokes, time.Hour, nil)
	defer gate.Close()
	gate.retry = 20 * time.Millisecond

	s.types("person draft")
	if !s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected HasDraft true")
	}
	if gate.Type(s.id, "opening turn") != commands.GuardedInputWritten {
		t.Fatal("held turn not accepted")
	}
	gate.Started(s.id)
	time.Sleep(100 * time.Millisecond)
	s.entered("")
	if !s.rt.registry.HasDraft(s.id) {
		t.Fatal("expected HasDraft to remain true while held turn waits")
	}

	// Clearing the draft lets the held opening turn flush cleanly.
	s.types("\r")
	s.entered("person draft", "opening turn")
}
