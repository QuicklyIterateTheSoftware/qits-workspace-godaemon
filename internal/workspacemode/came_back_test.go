package workspacemode

import (
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// backSession is a work agent in a real PTY. Its hooks and session file have what Claude Code 2.1.356 writes, and the
// tests put the prompt back into the input line as that does.
type backSession struct {
	*takenSession
	told *told
}

func newBackSession(t *testing.T) *backSession {
	t.Helper()
	rt, hooks, pty, id := workAgent(t, func(*AgentRuntime, AgentActivity) {})
	return asBackSession(t, rt, hooks, pty, id)
}

func asBackSession(t *testing.T, rt *AgentRuntime, hooks *HookWebhook, pty *ptyHarness, id string) *backSession {
	t.Helper()
	s := &backSession{&takenSession{personSession: &personSession{t: t, rt: rt, hooks: hooks, id: id}}, &told{t, rt, hooks, pty, id}}
	s.begins("startup", "session")
	return s
}

// newWorkedSession has had a turn.
func newWorkedSession(t *testing.T) *backSession {
	t.Helper()
	s := newBackSession(t)
	s.enters("p0", "hello")
	s.answered("p0")
	return s
}

func (s *backSession) interrupts() {
	s.t.Helper()
	if out, err := s.rt.Interrupt("one"); err != nil || out != InterruptOutcomeInterrupted {
		s.t.Fatalf("%v %v", out, err)
	}
}

func (s *backSession) comesBack(text string) { s.rt.registry.Input(s.id, []byte(text)) }

func (s *backSession) entered(lines ...string) { s.t.Helper(); s.told.entered(lines...) }

func (s *backSession) draft() bool { return s.rt.registry.HasDraft(s.id) }

// persons is a prompt of the person that begins a turn.
func (s *backSession) persons(id, text string) {
	s.t.Helper()
	s.types(text + "\r")
	s.enters(id, text)
}

func (s *backSession) noDraft() {
	s.t.Helper()
	s.told.await("no draft", func() bool { return !s.draft() })
}

func TestAPlatformTextThatCameBackIsErased(t *testing.T) {
	t.Run("a message", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "PLATFORM\none")
		s.interrupts()
		s.comesBack(`PLATFORM\none`)
		if s.draft() {
			t.Fatal("a draft")
		}
		s.say("m2", "two", isTyped, "")
		s.entered(`PLATFORM\none`, "two")
		if context, _ := s.submits("p2", "two"); context != tookIntro+"PLATFORM\none" {
			t.Fatalf("%q", context)
		}
		s.prompt("p2", "two")
		s.adds(tookIntro + "PLATFORM\none")
		s.answered("p2")
		s.gets("p3") // once
	})
	t.Run("longer than one piece", func(t *testing.T) {
		s := newWorkedSession(t)
		long := strings.Repeat("0123456789", 130)
		s.typed("m1", "p1", long)
		s.interrupts()
		s.comesBack(long[:500])
		s.comesBack(long[500:])
		s.say("m2", "two", isTyped, "")
		s.entered(long, "two")
	})
	t.Run("then a goal", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		s.interrupts()
		s.comesBack("one")
		if res, err := s.rt.SayGoal("one", "g1", "ship it"); err != nil || res.State != isTyped {
			t.Fatalf("%+v %v", res, err)
		}
		s.entered("one", "/goal ship it")
	})
	t.Run("then a rename", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		s.interrupts()
		s.comesBack("one")
		if got := s.rt.commands.SendKeystrokes(s.id, "/rename x"); got != commands.GuardedInputWritten {
			t.Fatal(got)
		}
		s.say("m2", "two", isTyped, "")
		s.entered("one", "/rename x", "two")
	})
	t.Run("then /compact, which comes back with a space", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		s.interrupts()
		s.comesBack("one")
		if res, err := s.rt.Turn("one", "/compact"); err != nil || !res.Delivered {
			t.Fatalf("%+v %v", res, err)
		}
		s.interrupts() // the hooks of the turn before say nothing of it
		s.comesBack("/compact ")
		if s.draft() {
			t.Fatal("a draft")
		}
		s.say("m2", "two", isTyped, "")
		s.entered("one", "/compact", "two")
	})
	t.Run("/compact at an idle prompt", func(t *testing.T) {
		s := newWorkedSession(t)
		s.rt.Turn("one", "/compact")
		s.interrupts()
		s.comesBack("/compact ")
		s.say("m2", "two", isTyped, "")
		s.entered("/compact", "two")
	})
	t.Run("typed, and its hook comes behind the Esc", func(t *testing.T) {
		s := newWorkedSession(t)
		s.say("m1", "one", isTyped, "")
		s.interrupts()
		s.comesBack("one")
		s.submits("p1", "one")
		s.say("m1", "one", isTaken, "")
		s.say("m2", "two", isTyped, "")
		s.entered("one", "two")
		if context, _ := s.submits("p2", "two"); context != tookIntro+"one" {
			t.Fatalf("%q", context)
		}
	})
	t.Run("only a hook behind the Esc tells of it", func(t *testing.T) {
		s := newWorkedSession(t)
		s.say("m1", "one", isTyped, "")
		s.rt.mu.Lock()
		s.rt.agents["one"].message.typedAt = time.Time{} // the call that types has not noted it yet
		s.rt.mu.Unlock()
		s.interrupts()
		s.submits("p1", "one")
		s.comesBack("one")
		s.say("m2", "two", isTyped, "")
		s.entered("one", "two")
	})
	t.Run("no hook tells of it", func(t *testing.T) {
		s := newWorkedSession(t)
		s.say("m1", "one", isTyped, "")
		s.interrupts()
		s.comesBack("one")
		s.say("m2", "two", isTyped, "")
		s.entered("one", "two")
	})
	t.Run("behind it one that no hook told of", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "PLATFORM one")
		s.say("m2", "two", isTyped, "") // into a subagent's view
		s.interrupts()
		s.comesBack("PLATFORM one")
		s.say("m3", "three", isTyped, "")
		s.entered("PLATFORM one", "two", "three")
	})
	t.Run("two that were sent as one", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "long work")
		for _, text := range []string{"PLATFORM one", "two"} {
			s.say("m"+text, text, isTyped, "")
			s.submits("p1", text)
		}
		s.answered("p1")
		s.interrupts()
		s.comesBack(`PLATFORM one\ntwo`)
		s.say("m3", "three", isTyped, "")
		s.entered("long work", "PLATFORM one", "two", "three")
	})
	t.Run("/compact that waited for the end of the turn", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "long work")
		s.rt.Turn("one", "/compact")
		s.answered("p1")
		s.interrupts()
		s.comesBack("/compact ")
		s.say("m2", "two", isTyped, "")
		s.entered("long work", "/compact", "two")
	})
	t.Run("in a frame", func(t *testing.T) {
		s := newWorkedSession(t)
		s.say("m1", "one", isTyped, "")
		s.enters("p1", "<pasted_content id=\"1\">\none\n</pasted_content>")
		s.interrupts()
		s.comesBack("one")
		s.say("m2", "two", isTyped, "")
		s.entered("one", "two")
	})
	t.Run("nothing follows", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		s.interrupts()
		s.comesBack("one")
		s.types("\r") // nothing was erased
		s.entered("one", "one")
	})
	t.Run("two interrupts", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		s.interrupts()
		s.comesBack("one")
		s.interrupts()
		s.say("m2", "two", isTyped, "")
		s.entered("one", "two")
	})
}

func TestTheOpeningPromptThatCameBackIsErased(t *testing.T) {
	const whole = "Read the guide.\n\nPLATFORM\tbrief"
	for name, tc := range map[string]struct{ id, instruction string }{
		"a message":     {"m1", "PLATFORM\tbrief"},
		"without an id": {"", whole},
	} {
		t.Run(name, func(t *testing.T) {
			rt, hooks, pty := ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
			started, err := rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", EntityID: "qits-1", WrapperBranch: "ticket/qits-1",
				Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive, Instruction: tc.instruction, InstructionID: tc.id})
			if err != nil {
				t.Fatal(err)
			}
			rt.registry.AwaitOutput(started.CommandID, 0, 5*time.Second)
			s := asBackSession(t, rt, hooks, pty, started.CommandID)
			s.enters("p1", whole)
			s.interrupts()
			s.comesBack(strings.NewReplacer("\n", "", "\t", " ").Replace(whole)) // the lines of the fake end at a newline
			if s.draft() {
				t.Fatal("a draft")
			}
			s.say("m2", "two", isTyped, "")
			s.entered("two")
			if context, _ := s.submits("p2", "two"); context != tookIntro+whole {
				t.Fatalf("%q", context)
			}
		})
	}
	t.Run("the person typed first", func(t *testing.T) {
		rt, hooks, pty := ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
		started, err := rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", EntityID: "qits-1", WrapperBranch: "ticket/qits-1",
			Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive, Instruction: "brief", InstructionID: "m1"})
		if err != nil {
			t.Fatal(err)
		}
		rt.registry.AwaitOutput(started.CommandID, 0, 5*time.Second)
		s := asBackSession(t, rt, hooks, pty, started.CommandID)
		s.persons("p1", "brief, but first this")
		s.interrupts()
		s.say("m2", "two", isHeld, aDraft)
	})
}

func TestAPersonsPromptThatCameBackIsADraft(t *testing.T) {
	for name, tc := range map[string]struct {
		line   string
		course func(*backSession)
	}{
		"their own": {"mine", func(s *backSession) { s.persons("p1", "mine"); s.interrupts() }},
		"a platform text with their words": {"one, and hurry", func(s *backSession) {
			s.typed("m1", "p1", "one")
			s.interrupts()
			s.comesBack("one")
			s.types(", and hurry\r")
			s.enters("p2", "one, and hurry")
			s.interrupts()
		}},
		"sent just before the Esc": {"mine", func(s *backSession) {
			s.types("mine\r")
			s.interrupts()
			s.submits("p1", "mine")
		}},
		"a command of theirs": {"/foo bar", func(s *backSession) { s.persons("p1", "/foo bar"); s.interrupts() }},
		"a command, and the answer before it is written late": {"/foo bar", func(s *backSession) {
			s.types("/foo bar\r")
			s.submits("p1", "/foo bar") // the file has it in other words
			s.interrupts()
			s.answer()
		}},
		"behind a message that no hook told of": {"mine", func(s *backSession) {
			s.persons("p1", "mine")
			s.say("m1", "a message into a subagent's view", isTyped, "")
			s.interrupts()
		}},
		"sent as one with a message": {"mine\\nand the platform's", func(s *backSession) {
			s.persons("p1", "long work")
			s.types("mine\r")
			s.submits("p1", "mine")
			s.say("m1", "and the platform's", isTyped, "")
			s.submits("p1", "and the platform's")
			s.queues("enqueue", "mine")
			s.queues("enqueue", "and the platform's")
			s.answered("p1")
			s.queues("dequeue", "")
			s.queues("dequeue", "")
			s.prompt("p1b", "mine")
			s.prompt("p1b", "and the platform's")
			s.interrupts()
		}},
		"queued, and no hook told that it began": {"mine", func(s *backSession) {
			s.persons("p1", "long work")
			s.types("mine\r")
			s.submits("p1", "mine")
			s.queues("enqueue", "mine")
			s.answered("p1")
			s.queues("dequeue", "")
			s.prompt("p1b", "mine")
			s.interrupts()
		}},
		"queued, and the Stop before it comes behind the Esc": {"mine", func(s *backSession) {
			s.persons("p1", "long work")
			s.types("mine\r")
			s.submits("p1", "mine")
			s.interrupts()
			s.stops("p1")
		}},
		"after a /compact that was not typed": {"mine", func(s *backSession) {
			s.persons("p1", "mine")
			s.types("x")
			if res, err := s.rt.Turn("one", "/compact"); err == nil {
				s.t.Fatalf("%+v", res)
			}
			s.types("\x7f")
			s.interrupts()
		}},
		"queued behind a queued one": {"mine", func(s *backSession) {
			s.persons("p1", "long work")
			s.types("first\r")
			s.submits("p1", "first")
			s.answered("p1")
			s.prompt("p1b", "first")
			s.types("mine\r")
			s.submits("p1b", "mine")
			s.answered("p1b")
			s.prompt("p1c", "mine")
			s.interrupts()
		}},
		"beside a subagent's call": {"mine", func(s *backSession) {
			s.persons("p1", "mine")
			s.hook("PreToolUse", `"agent_id":"a","tool_name":"mcp__x__y"`)
			s.interrupts()
			s.hook("PostToolBatch", `"agent_id":"a"`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newWorkedSession(t)
			tc.course(s)
			s.comesBack(tc.line)
			lines := s.told.pty.lines()
			for range 2 {
				s.say("m9", "nine", isHeld, aDraft)
				time.Sleep(400 * time.Millisecond) // the looks into the session file
			}
			if res, err := s.rt.Turn("one", "/compact"); err == nil {
				t.Fatalf("%+v", res)
			}
			if got := s.told.pty.lines(); !slices.Equal(got, lines) {
				t.Fatalf("entered %q, was %q", got, lines)
			}
			s.types("\r")
			s.say("m9", "nine", isTyped, "")
			if lines[0] == "" {
				lines = nil
			}
			s.entered(append(lines, tc.line, "nine")...)
		})
	}
}

// Another turn that Claude Code starts by itself changes nothing of the person's text.
func TestAPersonsTextStaysADraftDuringAnotherTurn(t *testing.T) {
	for _, text := range []string{"mine", "/foo bar"} {
		s := newWorkedSession(t)
		s.persons("p1", text)
		s.interrupts()
		s.comesBack(text)
		notice := "<task-notification>mine is done</task-notification>"
		s.enters("p2", notice)
		s.say("m2", "two", isHeld, aDraft)
		s.hook("PreToolUse", `"tool_name":"AskUserQuestion"`)
		s.interrupts() // of that call
		time.Sleep(50 * time.Millisecond)
		s.enters("p3", notice)
		s.interrupts()
		s.interrupted("p3")
		time.Sleep(400 * time.Millisecond)
		s.say("m2", "two", isHeld, aDraft)
		s.answered("p2")
		s.say("m2", "two", isHeld, aDraft)
		s.types("\r")
		s.say("m2", "two", isTyped, "")
		s.entered(text, text, "two")
	}
}

func TestAPromptThatStaysLeavesNoDraft(t *testing.T) {
	for name, tc := range map[string]struct {
		text   string
		before func(*backSession)
		after  func(*backSession)
	}{
		"the answer had begun":        {"mine", func(s *backSession) { s.answer() }, func(s *backSession) { s.interrupted("p1") }},
		"the file is late":            {"mine", func(*backSession) {}, func(s *backSession) { time.Sleep(400 * time.Millisecond); s.interrupted("p1") }},
		"a command of theirs":         {"/foo bar", func(s *backSession) { s.answer(); time.Sleep(takenBackSettle) }, func(s *backSession) { s.interrupted("p1") }},
		"the turn ends by itself":     {"mine", func(*backSession) {}, func(s *backSession) { s.stops("p1") }},
		"a turn of Claude Code's own": {"<task-notification>done</task-notification>", func(s *backSession) { s.answer() }, func(s *backSession) { s.interrupted("p1") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newWorkedSession(t)
			file := tc.text
			if strings.HasPrefix(file, "/") {
				file = "<command-name>/foo</command-name>\n<command-args>bar</command-args>"
			}
			s.types(tc.text + "\r")
			s.submits("p1", tc.text)
			s.prompt("p1", file)
			tc.before(s)
			s.interrupts()
			if !s.draft() {
				t.Fatal("no draft right after the Esc")
			}
			tc.after(s)
			s.told.await("the message is typed", func() bool { res, _ := s.rt.Say("one", "m2", "two"); return res.State == isTyped })
			s.entered(tc.text, "two")
		})
	}
	t.Run("no message follows", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "mine")
		s.answer()
		s.interrupted("p1")
		s.interrupts()
		s.noDraft()
	})
	t.Run("behind it a message that no hook told of", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "mine")
		s.answer()
		s.say("m1", "a message into a subagent's view", isTyped, "")
		s.interrupts()
		s.interrupted("p1")
		s.noDraft()
	})
	t.Run("sent as one with a message, and answered", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "long work")
		s.types("mine\r")
		s.submits("p1", "mine")
		s.say("m1", "one", isTyped, "")
		s.submits("p1", "one")
		s.answered("p1")
		s.prompt("p1b", "mine")
		s.prompt("p1b", "one")
		s.answer()
		s.interrupts()
		s.interrupted("p1b")
		s.noDraft()
	})
	t.Run("the person typed meanwhile", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "mine")
		s.interrupts()
		s.types("more")
		s.interrupted("p1")
		s.stops("p1")
		s.say("m2", "two", isHeld, aDraft)
	})
	t.Run("the person typed between two interrupts", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "mine")
		s.interrupts()
		time.Sleep(400 * time.Millisecond) // the look into the session file
		s.types("more")
		s.interrupted("p1")
		s.interrupts()
		time.Sleep(400 * time.Millisecond)
		s.say("m2", "two", isHeld, aDraft)
	})
	t.Run("a message of the platform", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		s.answer()
		s.interrupts()
		s.interrupted("p1")
		s.say("m2", "two", isTyped, "")
		s.entered("one", "two")
		if context, _ := s.submits("p2", "two"); context != "" {
			t.Fatal(context)
		}
	})
}

func TestAnInterruptThatChangesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		course func(*backSession)
		draft  bool
	}{
		"an idle prompt": {func(s *backSession) { s.persons("p1", "mine"); s.answered("p1") }, false},
		"a dialog": {func(s *backSession) {
			s.persons("p1", "mine")
			s.hook("PermissionRequest", `"agent_id":"a"`)
		}, false},
		"a call that may ask":     {func(s *backSession) { s.persons("p1", "mine"); s.hook("PreToolUse", `"tool_name":"AskUserQuestion"`) }, false},
		"a goal":                  {func(s *backSession) { s.persons("p1", "/goal win") }, false},
		"a draft":                 {func(s *backSession) { s.typed("m1", "p1", "one"); s.types("half") }, true},
		"before the first prompt": {func(s *backSession) {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newWorkedSession(t)
			tc.course(s)
			for range 2 {
				s.interrupts()
				if left := s.rt.registry.Left(s.id); left != "" || s.draft() != tc.draft {
					t.Fatalf("left %q, draft %v", left, s.draft())
				}
			}
			if tc.draft {
				s.say("m2", "two", isHeld, aDraft)
				s.types(" done\r")
				s.entered("one", "half done")
			}
		})
	}
	t.Run("a goal of the platform", func(t *testing.T) {
		s := newWorkedSession(t)
		s.rt.SayGoal("one", "g1", "ship it")
		s.enters("p1", "/goal ship it")
		s.submits("p1", "Goal set: ship that") // in the middle of the turn
		s.interrupts()
		if s.draft() || s.rt.registry.Left(s.id) != "" {
			t.Fatal("changed")
		}
	})
	t.Run("another harness", func(t *testing.T) {
		s := newWorkedSession(t)
		s.persons("p1", "mine")
		s.rt.mu.Lock()
		cmd, _ := s.rt.store.Find(s.id)
		cmd.AgentType = apigen.AgentTypeKimi.String()
		s.rt.store.Put(cmd)
		s.rt.mu.Unlock()
		s.interrupts()
		if s.draft() || s.rt.registry.Left(s.id) != "" {
			t.Fatal("changed")
		}
	})
}

// A leftover of the platform that was longer than what came back is still erased whole.
func TestAnInterruptKeepsTheLongerLeftover(t *testing.T) {
	s := newWorkedSession(t)
	s.typed("m1", "p1", "one")
	s.rt.registry.SetLeft(s.id, "a longer half of a text")
	s.interrupts()
	s.comesBack("a longer half of a text")
	s.say("m2", "two", isTyped, "")
	s.entered("one", "two")
}

func TestTheEscGoesAlone(t *testing.T) {
	t.Run("1.5 seconds behind the last one", func(t *testing.T) {
		for name, first := range map[string]func(*backSession){
			"the daemon's":        (*backSession).interrupts,
			"the person's":        func(s *backSession) { s.types("\x1b") },
			"the person's Ctrl-C": func(s *backSession) { s.types("\x1b[99;5u") },
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newWorkedSession(t)
				s.persons("p1", "mine")
				began := time.Now()
				first(s)
				done := make(chan struct{})
				for range 3 { // at the same time: the last one waits longer than for the line
					go func() { s.rt.Interrupt("one"); done <- struct{}{} }()
				}
				last := s.rt.registry.InterruptedAt(s.id)
				for want := uint64(2); want <= 4; want++ {
					s.told.await("the next Esc", func() bool { return s.rt.registry.Interrupts(s.id) >= want })
					at := s.rt.registry.InterruptedAt(s.id)
					if gap := at.Sub(last); gap < 1500*time.Millisecond || time.Since(began) > 10*time.Second {
						t.Fatalf("%s apart", gap)
					}
					last = at
				}
				for range 3 {
					<-done
				}
			})
		}
	})
	t.Run("no text right behind it", func(t *testing.T) {
		s := newWorkedSession(t)
		s.typed("m1", "p1", "one")
		done := make(chan struct{})
		go func() { s.rt.Interrupt("one"); close(done) }()
		s.told.await("the Esc", func() bool { return s.rt.registry.Interrupts(s.id) == 1 })
		at := s.rt.registry.InterruptedAt(s.id)
		if end, free := s.rt.registry.BeginTyping(s.id); free {
			end()
			t.Fatal("the line is free")
		}
		keyed := make(chan time.Time, 1)
		go func() { s.types("x"); keyed <- time.Now() }()
		end, _ := s.rt.registry.WaitTyping(s.id, 5*time.Second)
		if gap := time.Since(at); gap < 300*time.Millisecond {
			t.Fatalf("free after %s", gap)
		}
		end()
		if gap := (<-keyed).Sub(at); gap < 300*time.Millisecond {
			t.Fatalf("a key after %s", gap)
		}
		<-done
	})
	t.Run("not into a text", func(t *testing.T) {
		s := newWorkedSession(t)
		said := make(chan AgentTurnResult, 1)
		go func() { res, _ := s.rt.Say("one", "m1", "do it"); said <- res }()
		s.told.halfway("do it")
		s.interrupts()
		if res := <-said; res.State != isTyped {
			t.Fatalf("%+v", res)
		}
		raw, _ := os.ReadFile(s.told.pty.entered)
		if string(raw) != "do it\n" {
			t.Fatalf("%q", raw)
		}
	})
	t.Run("a line that stays taken does not stop it", func(t *testing.T) {
		s := newWorkedSession(t)
		end, _ := s.rt.registry.BeginTyping(s.id)
		defer end()
		began := time.Now()
		s.interrupts()
		if took := time.Since(began); took < 2900*time.Millisecond || took > 5*time.Second {
			t.Fatal(took)
		}
	})
}

func TestTheLogOfAnInterrupt(t *testing.T) {
	s := newWorkedSession(t)
	s.rt.logger = slog.New(slog.NewTextHandler(&s.log, nil))
	s.typed("m1", "p1", "platformword")
	s.interrupts()
	s.persons("p2", "personword")
	s.interrupts()
	log := s.log.String()
	for _, want := range []string{"the next text erases it", "counts as the person's draft"} {
		if strings.Count(log, want) != 1 || !strings.Contains(log, "agentId=one commandId="+s.id) || strings.Contains(log, "level=WARN") {
			t.Fatal(log)
		}
	}
	if strings.Contains(log, "platformword") || strings.Contains(log, "personword") {
		t.Fatal(log)
	}
}

// restarts stops the agent's current terminal process and starts a new one for the same agent.
func (s *backSession) restarts(session string) {
	s.t.Helper()
	oldID := s.id
	s.rt.registry.Terminate(oldID)
	s.told.await("old process stopped", func() bool {
		s.rt.mu.Lock()
		defer s.rt.mu.Unlock()
		return s.rt.runningLocked(s.rt.agents["one"]) == nil
	})
	started, err := s.rt.Start(AgentStartRequest{
		AgentID:       "one",
		WorkID:        "qits-1",
		EntityID:      "qits-1",
		WrapperBranch: "ticket/qits-1",
		Surface:       apigen.AgentSurfaceWorkspaceChat,
		Mode:          apigen.AgentLaunchModeInteractive,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	if started.CommandID == oldID {
		s.t.Fatalf("restarted with same commandID %q", oldID)
	}
	s.rt.registry.AwaitOutput(started.CommandID, 0, 5*time.Second)
	s.id, s.told.id = started.CommandID, started.CommandID
	s.begins("startup", session)
	s.told.await("new process started", func() bool { return s.rt.terminalTurns.IsStarted(s.id) })
}

// Defect 1: prompts queued behind a turn that ended via Esc (or began without a hook) must still be tracked
// so interrupting them does not join texts or cut/send a person's text.
func TestQueuedPromptInHooklessTurnAfterEsc(t *testing.T) {
	t.Run("person queued in a turn that began without a hook", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long tool work")
		s.hook("PreToolUse", `"tool_name":"Bash"`)
		s.say("m1", "PLATFORM one", isTyped, "")
		s.submits("p1", "PLATFORM one")
		// Esc #1 interrupts Bash tool (no Stop(p1)); Claude Code starts m1 hooklessly under p1b.
		s.interrupts()
		s.prompt("p1b", "PLATFORM one")
		// Person queues their prompt during p1b's hookless turn.
		s.types("PERSON mine\r")
		s.submits("p1b", "PERSON mine")
		s.queues("enqueue", "PERSON mine")
		// m1 finishes with Stop(p1b); person's prompt begins hooklessly under p2b.
		s.answered("p1b")
		s.queues("dequeue", "")
		s.prompt("p2b", "PERSON mine")
		// Esc #2 interrupts person's prompt before its first answer.
		s.interrupts()
		s.comesBack("PERSON mine")
		if !s.draft() {
			t.Fatalf("draft %v left %q", s.draft(), s.rt.registry.Left(s.id))
		}
		s.say("m2", "PLATFORM two", isHeld, aDraft)
		time.Sleep(400 * time.Millisecond)
		s.say("m2", "PLATFORM two", isHeld, aDraft)
		s.types("\r")
		s.say("m2", "PLATFORM two", isTyped, "")
		s.entered("long tool work", "PLATFORM one", "PERSON mine", "PERSON mine", "PLATFORM two")
	})

	t.Run("platform queued in a turn that began without a hook", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long tool work")
		s.hook("PreToolUse", `"tool_name":"Bash"`)
		s.say("m1", "PLATFORM one", isTyped, "")
		s.submits("p1", "PLATFORM one")
		s.interrupts()
		s.prompt("p1b", "PLATFORM one")
		s.say("m2", "PLATFORM two", isTyped, "")
		s.submits("p1b", "PLATFORM two")
		s.answered("p1b")
		s.prompt("p2b", "PLATFORM two")
		s.interrupts()
		s.comesBack("PLATFORM two")
		if s.draft() {
			t.Fatal("platform prompt marked as draft")
		}
		if s.rt.registry.Left(s.id) == "" {
			t.Fatal("Left not set for interrupted platform prompt")
		}
		s.say("m3", "PLATFORM three", isTyped, "")
		s.entered("long tool work", "PLATFORM one", "PLATFORM two", "PLATFORM three")
		if context, _ := s.submits("p3", "PLATFORM three"); context != tookIntro+"PLATFORM two" {
			t.Fatalf("context %q", context)
		}
	})

	t.Run("person and platform both queued in hookless turn, never cut or sent", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long tool work")
		s.hook("PreToolUse", `"tool_name":"Bash"`)
		s.say("m1", "PLATFORM one", isTyped, "")
		s.submits("p1", "PLATFORM one")
		// Esc #1 interrupts Bash; m1 starts hooklessly under p1b and streams partial answer.
		s.interrupts()
		s.prompt("p1b", "PLATFORM one")
		s.answer()
		// Both person and platform queue during p1b.
		s.types("PERSON mine\r")
		s.submits("p1b", "PERSON mine")
		s.queues("enqueue", "PERSON mine")
		s.say("m2", "PLATFORM two", isTyped, "")
		s.submits("p1b", "PLATFORM two")
		s.queues("enqueue", "PLATFORM two")
		// Esc #2 interrupts m1 (no Stop(p1b)); queued pair starts hooklessly under p2b.
		s.interrupts()
		s.interrupted("p1b")
		s.queues("dequeue", "")
		s.queues("dequeue", "")
		s.prompt("p2b", "PERSON mine")
		s.prompt("p2b", "PLATFORM two")
		// Esc #3 interrupts the queued pair before its first answer.
		s.interrupts()
		s.comesBack(`PERSON mine\nPLATFORM two`)
		if !s.draft() {
			t.Fatal("queued person+platform pair not marked as draft")
		}
		if left := s.rt.registry.Left(s.id); left != "" {
			t.Fatalf("Left set to %q for person+platform pair", left)
		}
		s.say("m3", "PLATFORM three", isHeld, aDraft)
		time.Sleep(400 * time.Millisecond)
		s.say("m3", "PLATFORM three", isHeld, aDraft)
		// Person presses Enter themselves; neither cut nor joined.
		s.types("\r")
		s.say("m3", "PLATFORM three", isTyped, "")
		s.entered("long tool work", "PLATFORM one", "PERSON mine", "PLATFORM two", `PERSON mine\nPLATFORM two`, "PLATFORM three")
	})

	t.Run("person queued behind tool call interrupted by first Esc", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long tool work")
		s.hook("PreToolUse", `"tool_name":"Bash"`)
		s.types("PERSON mine\r")
		s.submits("p1", "PERSON mine")
		s.queues("enqueue", "PERSON mine")
		// Esc #1 interrupts tool call (person.idle=true, person.closed=T_esc1 > p.at, no Stop(p1)).
		s.interrupts()
		s.queues("dequeue", "")
		s.prompt("p1b", "PERSON mine")
		// Esc #2 interrupts PERSON mine before its first answer.
		s.interrupts()
		s.comesBack("PERSON mine")
		if !s.draft() {
			t.Fatal("queued person prompt not marked as draft on second Esc")
		}
		s.say("m2", "PLATFORM two", isHeld, aDraft)
		time.Sleep(400 * time.Millisecond)
		s.say("m2", "PLATFORM two", isHeld, aDraft)
		s.types("\r")
		s.say("m2", "PLATFORM two", isTyped, "")
		s.entered("long tool work", "PERSON mine", "PERSON mine", "PLATFORM two")
	})

	t.Run("queued prompt finished with Stop leaves no draft on idle Esc", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long tool work")
		s.hook("PreToolUse", `"tool_name":"Bash"`)
		s.types("PERSON mine\r")
		s.submits("p1", "PERSON mine")
		s.interrupts()
		s.prompt("p1b", "PERSON mine")
		s.answered("p1b") // Stop with p1b != p1
		s.interrupts()
		if s.draft() || s.rt.registry.Left(s.id) != "" {
			t.Fatalf("idle Esc marked draft=%v left=%q", s.draft(), s.rt.registry.Left(s.id))
		}
	})

	t.Run("queued prompt confirmed answered on Esc leaves no draft on next idle Esc", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long tool work")
		s.hook("PreToolUse", `"tool_name":"Bash"`)
		s.types("PERSON mine\r")
		s.submits("p1", "PERSON mine")
		s.interrupts()
		s.prompt("p1b", "PERSON mine")
		s.answer()
		s.interrupts()
		s.interrupted("p1b")
		s.noDraft()
		// A later idle Esc must not re-mark p as a draft.
		s.interrupts()
		if s.draft() || s.rt.registry.Left(s.id) != "" {
			t.Fatalf("second idle Esc re-marked draft=%v left=%q", s.draft(), s.rt.registry.Left(s.id))
		}
	})
}

// Defect 2: a queued person prompt whose turn runs after a background <task-notification> must clear its
// draft mark once its Stop arrives, while still protecting the draft if the queued prompt actually came back.
func TestQueuedPromptDraftClearsAfterBackgroundNotificationAndStop(t *testing.T) {
	for _, first := range []string{"person", "platform"} {
		t.Run("clears after notification and Stop, first "+first, func(t *testing.T) {
			t.Parallel()
			s := newWorkedSession(t)
			if first == "person" {
				s.persons("p1", "PERSON-1. first")
			} else {
				s.typed("m1", "p1", "PLATFORM-1. first")
			}
			s.types("PERSON-2. queued\r")
			s.submits("p1", "PERSON-2. queued")
			s.queues("enqueue", "PERSON-2. queued")
			// Esc interrupts p1; daemon marks draft for queued PERSON-2.
			s.interrupts()
			if !s.draft() {
				t.Fatal("expected draft right after Esc")
			}
			// Wait past escape's own 300ms lookCameBackLocked so only turnStoppedLocked can clear it later.
			time.Sleep(450 * time.Millisecond)
			if !s.draft() {
				t.Fatal("draft cleared before queued prompt ran")
			}
			// Background task notification runs first, overwriting agent.prompt.
			s.enters("p_notif", "<task-notification>background task finished</task-notification>")
			s.answered("p_notif")
			// Now queued PERSON-2 dequeues and runs under a new promptId p2_actual.
			s.queues("dequeue", "")
			s.prompt("p2_actual", "PERSON-2. queued")
			s.answered("p2_actual")
			// Draft mark must clear promptly without any Say or Enter.
			s.noDraft()
			s.say("m9", "PLATFORM-9. next", isTyped, "")
		})
	}

	t.Run("clears even when transcript flush lags Stop", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "PERSON-1. first")
		s.types("PERSON-2. queued\r")
		s.submits("p1", "PERSON-2. queued")
		s.queues("enqueue", "PERSON-2. queued")
		s.interrupts()
		time.Sleep(450 * time.Millisecond)
		s.enters("p_notif", "<task-notification>done</task-notification>")
		s.answered("p_notif")
		// Stop arrives before the session file has the dequeued entry and answer flushed.
		s.stops("p2_actual")
		time.Sleep(80 * time.Millisecond)
		s.queues("dequeue", "")
		s.prompt("p2_actual", "PERSON-2. queued")
		s.answer()
		// Settle retry after takenBackSettle clears the draft mark.
		s.noDraft()
		s.say("m9", "PLATFORM-9. next", isTyped, "")
	})

	t.Run("keeps draft when notification contains queued prompt text while prompt came back", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "long work")
		s.types("mine\r")
		s.submits("p1", "mine")
		s.queues("enqueue", "mine")
		s.answered("p1")
		s.queues("dequeue", "")
		s.prompt("p1b", "mine")
		// Esc interrupts mine before its first answer; mine really comes back into the input line.
		s.interrupts()
		s.comesBack("mine")
		// A later <task-notification> happens to contain "mine" and finishes with Stop.
		s.enters("p_notif", "<task-notification>mine is done</task-notification>")
		s.answered("p_notif")
		time.Sleep(450 * time.Millisecond)
		if !s.draft() {
			t.Fatal("draft falsely cleared by unrelated task-notification")
		}
		s.say("m9", "PLATFORM-9. next", isHeld, aDraft)
		s.types("\r")
		s.say("m9", "PLATFORM-9. next", isTyped, "")
		s.entered("long work", "mine", "mine", "PLATFORM-9. next")
	})
}

// Defect 3 (AC #4): a UserPromptSubmit hook arriving a second after Esc must still mark the interrupted
// prompt so texts are not joined, while a platform message typed after Esc is not falsely marked.
func TestALateHookOneSecondAfterEscDoesNotJoinTexts(t *testing.T) {
	t.Run("person hook arriving 1s after Esc marks draft and prevents joining", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.types("PERSON-1. late hook text\r")
		s.interrupts()
		s.comesBack("PERSON-1. late hook text")
		time.Sleep(time.Second)
		s.submits("p1", "PERSON-1. late hook text")
		if !s.draft() {
			t.Fatal("late hook 1s after Esc did not mark draft")
		}
		s.say("m2", "PLATFORM-2. next", isHeld, aDraft)
		time.Sleep(400 * time.Millisecond)
		s.say("m2", "PLATFORM-2. next", isHeld, aDraft)
		s.types("\r")
		s.say("m2", "PLATFORM-2. next", isTyped, "")
		s.entered("PERSON-1. late hook text", "PERSON-1. late hook text", "PLATFORM-2. next")
	})

	t.Run("late hook for an already-answered prompt clears its draft after settle", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.types("PERSON-1. answered before late hook\r")
		s.interrupts()
		time.Sleep(time.Second)
		s.submits("p1", "PERSON-1. answered before late hook")
		if !s.draft() {
			t.Fatal("expected draft right after late hook")
		}
		s.prompt("p1", "PERSON-1. answered before late hook")
		s.answer()
		s.interrupted("p1")
		s.noDraft()
		s.say("m2", "PLATFORM-2. next", isTyped, "")
	})

	t.Run("platform message typed after Esc within lateHook window is not falsely marked", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "done work")
		s.answered("p1")
		s.interrupts()
		time.Sleep(500 * time.Millisecond)
		s.say("m2", "PLATFORM-2. after esc", isTyped, "")
		s.submits("p2", "PLATFORM-2. after esc")
		if s.draft() {
			t.Fatal("post-Esc platform message falsely marked as draft")
		}
		if left := s.rt.registry.Left(s.id); left != "" {
			t.Fatalf("post-Esc platform message falsely set Left=%q", left)
		}
	})

	t.Run("task-notification starting after Esc within lateHook window is not falsely marked", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.typed("m1", "p1", "PLATFORM-1. interrupted")
		s.interrupts()
		time.Sleep(500 * time.Millisecond)
		s.enters("p_notif", "<task-notification>background job finished</task-notification>")
		if s.draft() {
			t.Fatal("post-Esc task-notification falsely marked as draft")
		}
	})
}

// AC #6: deterministic tests for the three unguarded rules in came_back.go.
func TestUnguardedCameBackRules(t *testing.T) {
	t.Run("isPlatforms ignores agent.message from earlier process", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		// Leave "one" in agent.message for cmd1 (typed, not yet in agent.taken).
		s.say("m1", "one", isTyped, "")
		s.restarts("session2")
		// Person submits the same text "one" in cmd2 and is interrupted.
		s.persons("p2", "one")
		s.interrupts()
		s.comesBack("one")
		if !s.draft() {
			t.Fatal("cmd2 person prompt matching cmd1 agent.message was not marked as draft")
		}
		if left := s.rt.registry.Left(s.id); left != "" {
			t.Fatalf("cmd2 Left=%q, want empty", left)
		}
		s.say("m2", "two", isHeld, aDraft)
	})

	t.Run("isPlatforms ignores agent.taken from earlier process", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		// Put "one" into agent.taken for cmd1, and replace agent.message with "other".
		s.typed("m1", "p1", "one")
		s.answered("p1")
		s.say("m2", "other", isTyped, "")
		s.restarts("session2")
		// Person submits the same text "one" in cmd2 and is interrupted.
		s.persons("p2", "one")
		s.interrupts()
		s.comesBack("one")
		if !s.draft() {
			t.Fatal("cmd2 person prompt matching cmd1 agent.taken was not marked as draft")
		}
		if left := s.rt.registry.Left(s.id); left != "" {
			t.Fatalf("cmd2 Left=%q, want empty", left)
		}
		s.say("m3", "three", isHeld, aDraft)
	})

	t.Run("notePromptLocked ignores last prompt from earlier process", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		// Leave a queued prompt with promptID "p1" in cmd1.
		s.persons("p1", "long work")
		s.types("queued in cmd1\r")
		s.submits("p1", "queued in cmd1")
		s.restarts("session2")
		// Submit "mine" in cmd2 reusing promptID "p1", finish it cleanly, then interrupt at idle prompt.
		s.persons("p1", "mine")
		s.answered("p1")
		s.interrupts()
		if s.draft() || s.rt.registry.Left(s.id) != "" {
			t.Fatalf("cmd2 inherited queued state from cmd1: draft=%v left=%q", s.draft(), s.rt.registry.Left(s.id))
		}
	})

	t.Run("notePromptLocked does not suppress Goal set matching earlier process promptID", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		s.persons("p1", "in cmd1")
		s.restarts("session2")
		// A "Goal set:" prompt in cmd2 whose promptID happens to match cmd1's last prompt must not be suppressed.
		s.persons("p1", "Goal set: ship it")
		s.interrupts()
		if !s.draft() {
			t.Fatal("Goal set prompt in cmd2 was suppressed by cmd1's promptID")
		}
	})

	t.Run("lookCameBackLocked second look starts at Esc offset", func(t *testing.T) {
		t.Parallel()
		s := newWorkedSession(t)
		// Slash command recorded in XML form so fate.Found == false.
		s.types("/foo bar\r")
		s.submits("p1", "/foo bar")
		s.prompt("p1", "<command-name>/foo</command-name>\n<command-args>bar</command-args>")
		// An assistant entry written AFTER p.offset and BEFORE Esc must NOT clear the draft mark.
		s.answer()
		time.Sleep(takenBackSettle + 50*time.Millisecond)
		s.interrupts()
		s.comesBack("/foo bar")
		// Write nothing after Esc; wait for escape's lookCameBackLocked goroutine.
		time.Sleep(450 * time.Millisecond)
		if !s.draft() {
			t.Fatal("draft cleared by answer written before Esc")
		}
		s.say("m2", "two", isHeld, aDraft)
	})
}
