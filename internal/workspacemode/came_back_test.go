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
