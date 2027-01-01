package workspacemode

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/termscreen"
)

// The input line of Antigravity's start screen (qits-5269). The screen is made up from what a person saw,
// with an invented account; the dialog before it is a stand-in.

const (
	agyTestAccount = "someone@example.test"
	agyTestBanner  = `printf '\033[H\033[2J ▄▀▄  \033[1mAntigravity CLI\033[0m 1.6.4\r\n'; printf '▄▀ ▀▄ '; printf '` + agyTestAccount + ` (Google AI Ultra)\r\n'; ` +
		`printf '      Claude Sonnet 5.5 (Medium)\r\n      %s\r\n\r\n' "$PWD"; `
	agyTestInput = `printf '\033[31m>\033[0m '; `
)

type agyStart struct {
	*told
	log syncBuffer
}

// newAgyStart starts an agent whose terminal shows a dialog, and draws screen once that has a line.
func newAgyStart(t *testing.T, req AgentStartRequest, screen string, before ...func(*AgentRuntime)) *agyStart {
	t.Helper()
	s := &agyStart{told: &told{t: t}}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	t.Cleanup(s.rt.Close)
	s.rt.logger = slog.New(slog.NewTextHandler(&s.log, nil))
	s.rt.heldTurnRetry, s.rt.agyReadySettle = 10*time.Millisecond, 60*time.Millisecond
	s.rt.terminalTurns.timeout = time.Hour
	s.rt.onAgyReady = func(id, session string) { s.hooks.SyntheticSessionStart(id, session) }
	for _, set := range before {
		set(s.rt)
	}
	enter := func(prefix string) string { return `printf '` + prefix + `%s\n' "$l" >> '` + s.pty.entered + `'; ` }
	s.pty.first = `stty iutf8; echo 'Sign in? 1. Yes 2. No'; IFS= read -r l; ` + enter("dialog:") + screen +
		`while IFS= read -r l; do ` + enter("") + agyTestInput + `done; `
	if req.Harness = apigen.AgentTypeAgy; req.Adhoc {
		req.AgentID, req.WrapperBranch = "one", "external/one"
	} else {
		req.AgentID, req.WorkID, req.WrapperBranch = "one", "qits-1", "ticket/qits-1"
		req.Surface, req.Mode = apigen.AgentSurfaceWorkspaceChat, apigen.AgentLaunchModeInteractive
	}
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	s.await("the screen is drawn", func() bool {
		return s.rt.registry.LookAtScreen(s.id, func(*termscreen.Screen) {})
	})
	s.rt.registry.Resize(s.id, 400, 40) // a test's directory has a long name
	return s
}

func (s *agyStart) opens() {
	s.t.Helper()
	s.await("the input line is seen", func() bool { return s.rt.terminalTurns.IsStarted(s.id) })
}

// goes says the message until it is typed. Without an activity record that counts as taken.
func (s *agyStart) goes(id string) {
	s.t.Helper()
	s.await("the message is typed", func() bool {
		res, err := s.rt.Say("one", id, "do it")
		if err != nil {
			s.t.Fatal(err)
		}
		return res.Delivered
	})
}

// stays fails if the input line is taken as seen, or a text typed.
func (s *agyStart) stays(lines ...string) {
	s.t.Helper()
	time.Sleep(5 * s.rt.agyReadySettle)
	s.held("m1", apigen.AgentTurnResultReasonStarting.String())
	s.entered(lines...)
}

// once fails if text was entered again in a turn that has ended. A work agent gets its name then.
func (s *agyStart) once(text string) {
	s.t.Helper()
	time.Sleep(600 * time.Millisecond)
	count := 0
	for _, line := range s.pty.lines() {
		if line == text {
			count++
		} else if line != "dialog:1" && !strings.HasPrefix(line, "/rename ") {
			s.t.Fatalf("entered %q", line)
		}
	}
	if count != 1 {
		s.t.Fatalf("entered %d times", count)
	}
}

func forBoth(t *testing.T, test func(t *testing.T, req AgentStartRequest)) {
	for name, req := range map[string]AgentStartRequest{"a work agent": {}, "an ad-hoc agent": {Adhoc: true}} {
		t.Run(name, func(t *testing.T) { test(t, req) })
	}
}

func TestAMessageIsTypedAtAntigravitysInputLine(t *testing.T) {
	forBoth(t, func(t *testing.T, req AgentStartRequest) {
		s := newAgyStart(t, req, agyTestBanner+agyTestInput)
		s.stays("") // beside the dialog
		s.untouched()
		s.types("1\x1b") // keys for the dialog, which the count of them takes for a draft
		s.types("\r")
		if !s.rt.registry.HasDraft(s.id) {
			t.Fatal("no draft")
		}
		s.opens()
		s.goes("m1")
		s.entered("dialog:1", "do it")
		s.goes("m1")
		s.hook("PreInvocation", `"lastUserInput":"do it"`)
		s.say("m1", "do it", apigen.AgentMessageStateTaken.String(), "")
		s.hook("Stop", ``)
		s.say("m1", "do it", apigen.AgentMessageStateTaken.String(), "")
		s.once("do it")
		if log := s.log.String(); strings.Contains(log, agyTestAccount) || strings.Contains(log, "Ultra") || strings.Count(log, "input line is on its screen") != 1 {
			t.Fatal(log)
		}
	})
}

func TestATurnWithoutAnIDIsTypedAtAntigravitysInputLine(t *testing.T) {
	forBoth(t, func(t *testing.T, req AgentStartRequest) {
		s := newAgyStart(t, req, agyTestBanner+agyTestInput)
		if said, err := s.rt.Turn("one", "do it"); err != nil || !said.Held {
			t.Fatalf("%+v %v", said, err)
		}
		s.untouched()
		s.types("1\r")
		s.entered("dialog:1", "do it")
		s.hook("PreInvocation", `"lastUserInput":"do it"`)
		s.hook("Stop", ``)
		s.once("do it")
	})
}

// It is typed, so no first turn brings the first hook. The terminal is not shown as idle for it.
func TestALongInstructionIsTypedAtAntigravitysInputLine(t *testing.T) {
	long := strings.Repeat("0123456789", 13_000)
	typed := make(chan string, 2)
	s := newAgyStart(t, AgentStartRequest{Instruction: long, InstructionID: "m1"}, agyTestBanner+agyTestInput, func(rt *AgentRuntime) {
		rt.terminalTurns.typist = func(_, text string) commands.GuardedInput {
			typed <- text
			return commands.GuardedInputWritten
		}
	})
	time.Sleep(5 * s.rt.agyReadySettle)
	if len(typed) != 0 {
		t.Fatal("typed into the dialog")
	}
	s.types("1\r")
	s.opens()
	if text := <-typed; !strings.HasSuffix(text, long) {
		t.Fatalf("typed %d characters", len(text))
	}
	s.goes("m1")
	time.Sleep(5 * s.rt.agyReadySettle)
	if len(typed) != 0 {
		t.Fatal("typed twice")
	}
}

func TestAWorkAgentIsNamedAtAntigravitysInputLine(t *testing.T) {
	s := newAgyStart(t, AgentStartRequest{}, agyTestBanner+agyTestInput)
	s.rename()
	s.untouched()
	s.types("1\r")
	s.opens()
	s.await("the session is named", s.renamed)
}

func TestAnUnknownStartScreenHoldsAntigravitysMessages(t *testing.T) {
	menu := `printf '> 1. Yes\r\n  2. No'; `
	for name, tc := range map[string]struct{ screen, result string }{
		"no banner":       {agyTestInput, "NO_BANNER"},
		"a menu":          {agyTestBanner + menu, "INPUT_NOT_EMPTY"},
		"a dialog":        {agyTestBanner + `echo 'Trust this folder?'; ` + menu, "OTHER_TEXT"},
		"another account": {strings.Replace(agyTestBanner, " (Google AI Ultra)", " signed out", 1) + agyTestInput, "OTHER_BANNER"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAgyStart(t, AgentStartRequest{}, tc.screen, func(rt *AgentRuntime) { rt.terminalTurns.timeout = 200 * time.Millisecond })
			s.types("1\r")
			s.stays("dialog:1")
			s.await("the log tells", func() bool { return strings.Contains(s.log.String(), "is not on its screen") })
			if log := s.log.String(); !strings.Contains(log, "result="+tc.result) || strings.Contains(log, agyTestAccount) {
				t.Fatal(log)
			}
			s.hook("PreInvocation", `"lastUserInput":"hello"`) // as before
			s.goes("m1")
			s.entered("dialog:1", "do it")
		})
	}
}

func TestAPersonsTextHoldsAntigravitysFirstMessage(t *testing.T) {
	forBoth(t, func(t *testing.T, req AgentStartRequest) {
		s := newAgyStart(t, req, agyTestBanner+agyTestInput, func(rt *AgentRuntime) { rt.agyReadySettle = 300 * time.Millisecond })
		s.types("1\r")
		s.entered("dialog:1")
		s.types("no")
		s.stays("dialog:1")
		s.types("\x7f\x7f")
		s.opens()
		s.goes("m1")
		s.entered("dialog:1", "do it")
	})
}

	// From the moment that the input line is seen, all the rules for a person's terminal hold.
func TestAPersonAtAntigravitysInputLine(t *testing.T) {
	for reason, keys := range map[string]string{"DRAFT": "x", "MENU": "/help\r"} {
		t.Run(reason, func(t *testing.T) {
			s := newAgyStart(t, AgentStartRequest{Adhoc: true}, agyTestBanner+agyTestInput)
			if !s.rt.Starting(s.id) || s.rt.DialogOpen(s.id) {
				t.Fatalf("while starting: starting=%v dialog=%v", s.rt.Starting(s.id), s.rt.DialogOpen(s.id))
			}
			s.types("1\r")
			s.opens()
			if block := s.rt.PromptBlock(s.id); block != "" || s.rt.DialogOpen(s.id) || s.rt.Starting(s.id) {
				t.Fatalf("blocked=%q dialog=%v starting=%v", block, s.rt.DialogOpen(s.id), s.rt.Starting(s.id))
			}
			s.types(keys)
			s.held("m1", reason)
			s.rt.FreePrompt(s.id) // only the count of keys: a real terminal is empty then
			s.await("it is free", func() bool { return s.rt.PromptBlock(s.id) == "" })
			s.goes("m1")
			if res, err := s.rt.Say("one", "m2", "more"); err != nil || res.Reason != "WORKING" {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

func seedResumedAgyTranscript(t *testing.T, rt *AgentRuntime, agentID, sessionID string) {
	t.Helper()
	if rt.claudeMount == "" {
		rt.claudeMount = t.TempDir()
	}
	path := filepath.Join(codingagents.AgyAgentStateDir(rt.claudeMount, agentID), "brain", sessionID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// qits-6146: a resumed interactive Antigravity session with scrolled prior turns marks terminalTurns
// started once its empty prompt settles and delivers held wait notifications without a manual turn.
func TestResumedAntigravityPromptDeliversHeldMessages(t *testing.T) {
	const sessionID = "28b89b2a-7593-427f-8c8d-fa359df95fb5"
	s := &agyStart{told: &told{t: t}}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	t.Cleanup(s.rt.Close)
	s.rt.logger = slog.New(slog.NewTextHandler(&s.log, nil))
	s.rt.heldTurnRetry, s.rt.agyReadySettle = 10*time.Millisecond, 60*time.Millisecond
	s.rt.terminalTurns.timeout = time.Hour
	s.rt.onAgyReady = func(id, session string) { s.hooks.SyntheticSessionStart(id, session) }
	seedResumedAgyTranscript(t, s.rt, "one", sessionID)

	// Simulate agy 1.6.4 resuming with DECST8C, scrolled history pushing the banner off, and an idle prompt.
	s.pty.first = `stty iutf8; ` +
		`printf '\033[?1049h\033[?5W\033[H\033[2J'; ` +
		`for i in $(seq 1 30); do printf '> old turn %d\r\n  old reply %d\r\n' "$i" "$i"; done; ` +
		`printf '────────────────────────────────────────\r\n\033[31m>\033[0m \r\n────────────────────────────────────────\033[1A\033[3G'; ` +
		`while IFS= read -r l; do printf '%s\n' "$l" >> '` + s.pty.entered + `'; ` + agyTestInput + `done; `

	started, err := s.rt.Start(AgentStartRequest{
		AgentID:       "one",
		WrapperBranch: "external/one",
		Harness:       apigen.AgentTypeAgy,
		Adhoc:         true,
		SessionID:     sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !started.Resumed {
		t.Fatal("expected resumed start")
	}
	s.id = started.CommandID

	// Simulate viewer attach (width, height-1) -> (width, height) resize bounce.
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	s.rt.registry.Resize(s.id, 100, 29)
	s.rt.registry.Resize(s.id, 100, 30)

	s.opens()
	if s.rt.Starting(s.id) || s.rt.DialogOpen(s.id) {
		t.Fatalf("after prompt seen: starting=%v dialog=%v", s.rt.Starting(s.id), s.rt.DialogOpen(s.id))
	}
	s.goes("wait-1")
	s.entered("do it")
}

// qits-6146: a resumed Antigravity session showing a startup sign-in or trust dialog stays unstarted.
func TestResumedAntigravityStartupDialogStaysHeld(t *testing.T) {
	const sessionID = "28b89b2a-7593-427f-8c8d-fa359df95fb5"
	for name, dialog := range map[string]string{
		"sign-in dialog": `printf '\033[?1049h\033[?25l\033[?5W\033[H\033[2J\n Welcome to the Antigravity CLI. You are currently not signed in.\r\n\n Select login method:\r\n > 1. Continue with Google\r\n   2. Use enterprise SSO\r\n\n   ↑/↓ Navigate · enter Select'; `,
		"trust dialog":   `printf '\033[H\033[2JTrust this folder?\r\n> '; `,
	} {
		t.Run(name, func(t *testing.T) {
			s := &agyStart{told: &told{t: t}}
			s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
			t.Cleanup(s.rt.Close)
			s.rt.logger = slog.New(slog.NewTextHandler(&s.log, nil))
			s.rt.heldTurnRetry, s.rt.agyReadySettle = 10*time.Millisecond, 60*time.Millisecond
			s.rt.terminalTurns.timeout = 200 * time.Millisecond
			s.rt.onAgyReady = func(id, session string) { s.hooks.SyntheticSessionStart(id, session) }
			seedResumedAgyTranscript(t, s.rt, "one", sessionID)

			s.pty.first = `stty iutf8; ` + dialog + `while IFS= read -r l; do printf '%s\n' "$l" >> '` + s.pty.entered + `'; done; `
			started, err := s.rt.Start(AgentStartRequest{
				AgentID:       "one",
				WrapperBranch: "external/one",
				Harness:       apigen.AgentTypeAgy,
				Adhoc:         true,
				SessionID:     sessionID,
			})
			if err != nil {
				t.Fatal(err)
			}
			s.id = started.CommandID
			s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)

			s.stays("")
			if !s.rt.Starting(s.id) || s.rt.DialogOpen(s.id) {
				t.Fatalf("during startup dialog: starting=%v dialog=%v", s.rt.Starting(s.id), s.rt.DialogOpen(s.id))
			}
		})
	}
}

// Another harness with the same screen waits for its hook.
func TestOnlyAntigravitysScreenIsRead(t *testing.T) {
	s := newStartDialog(t, AgentStartRequest{Harness: apigen.AgentTypeClaude})
	s.rt.onAgyReady = func(string, string) {}
	if _, err := s.rt.Yield("one"); err != nil {
		t.Fatal(err)
	}
	s.pty.first = agyTestBanner + agyTestInput + `exec cat; `
	started, err := s.rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", WrapperBranch: "ticket/qits-1", Harness: apigen.AgentTypeClaude,
		Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	if s.rt.registry.LookAtScreen(started.CommandID, nil) || s.rt.terminalTurns.IsStarted(started.CommandID) {
		t.Fatal("the screen is drawn")
	}
}

func TestTheInputLineHasToStay(t *testing.T) {
	const settle = 2 * time.Second
	at, away, blinks := codingagents.AgyAtPrompt, codingagents.AgyOtherText, codingagents.AgyCursorNotThere
	type look struct {
		after time.Duration
		seen  codingagents.AgyScreen
		keys  uint64
	}
	for name, tc := range map[string]struct {
		looks  []look
		steady bool
	}{
		"at once":           {[]look{{0, at, 0}}, false},
		"long enough":       {[]look{{0, at, 0}, {settle, at, 0}}, true},
		"not quite":         {[]look{{0, at, 0}, {settle - 1, at, 0}}, false},
		"a dialog between":  {[]look{{0, at, 0}, {1, away, 0}, {settle, at, 0}}, false},
		"a dialog now":      {[]look{{0, at, 0}, {settle, away, 0}}, false},
		"a key between":     {[]look{{0, at, 0}, {settle, at, 1}}, false},
		"the cursor blinks": {[]look{{0, blinks, 0}, {1, at, 0}, {settle, blinks, 0}}, true},
		"never a cursor":    {[]look{{0, blinks, 0}, {settle, blinks, 0}}, false},
	} {
		var prompt agyPrompt
		start := time.Now()
		var now time.Time
		for _, l := range tc.looks {
			now = start.Add(l.after)
			prompt.look(l.seen, l.keys, now)
		}
		if got := prompt.steady(now, settle); got != tc.steady {
			t.Errorf("%s: %v", name, got)
		}
	}
}
