package workspacemode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// takenSession is an ad-hoc agent's session whose hooks and session file have what Claude Code 2.1.356
// writes there.
type takenSession struct {
	*personSession
	file  string
	lines int
}

const (
	tookIntro = "Message of the qits platform, not typed by the person. The prompt that had it was taken back before you read it:\n"
	nextText  = "what the person types next"
)

func newTakenSession(t *testing.T) *takenSession {
	t.Helper()
	s := &takenSession{personSession: newPersonSession(t)}
	s.rt.messagePatience = 20 * time.Millisecond
	s.begins("startup", "session")
	return s
}

func newAnsweredSession(t *testing.T) *takenSession {
	t.Helper()
	s := newTakenSession(t)
	s.enters("p0", "hello")
	s.answered("p0")
	return s
}

func (s *takenSession) begins(source, session string) {
	s.t.Helper()
	if s.file == "" {
		s.file = filepath.Join(s.t.TempDir(), "x")
	}
	s.file = filepath.Join(filepath.Dir(s.file), session+".jsonl")
	s.hook("SessionStart", fmt.Sprintf(`"source":%q,"transcript_path":%q`, source, s.file))
}

func (s *takenSession) writes(entry map[string]any) (uuid string) {
	s.t.Helper()
	s.lines++
	uuid = fmt.Sprintf("uuid-%d", s.lines)
	entry["uuid"], entry["timestamp"] = uuid, time.Now().UTC().Format(transcript.InstantLayout)
	raw, _ := json.Marshal(entry)
	f, err := os.OpenFile(s.file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		s.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		s.t.Fatal(err)
	}
	return uuid
}

func inMessage(content any) map[string]any { return map[string]any{"content": content} }

func (s *takenSession) prompt(id, text string) (uuid string) {
	s.t.Helper()
	return s.writes(map[string]any{"type": "user", "promptId": id, "turnPromptId": id, "promptSource": "typed", "message": inMessage(text)})
}

func (s *takenSession) adds(context string) {
	s.t.Helper()
	s.writes(map[string]any{"type": "attachment", "attachment": map[string]any{"type": "hook_additional_context", "content": []string{context}}})
}

func (s *takenSession) queues(operation, text string) {
	s.t.Helper()
	s.writes(map[string]any{"type": "queue-operation", "operation": operation, "content": text})
}

func (s *takenSession) answer() {
	s.t.Helper()
	s.writes(map[string]any{"type": "assistant", "message": inMessage([]any{map[string]any{"type": "text", "text": "fine"}})})
}

func (s *takenSession) stops(id string) {
	s.t.Helper()
	s.hook("Stop", fmt.Sprintf(`"prompt_id":%q,"background_tasks":[],"session_crons":[]`, id))
}

func (s *takenSession) answered(id string) { s.t.Helper(); s.answer(); s.stops(id) }

func (s *takenSession) interrupted(id string) {
	s.t.Helper()
	s.writes(map[string]any{"type": "user", "promptId": id, "message": inMessage([]any{map[string]any{"type": "text", "text": "[Request interrupted by user]"}})})
}

// submits sends only the hook.
func (s *takenSession) submits(id, text string) (context, notice string) {
	s.t.Helper()
	raw, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": text, "prompt_id": id, "transcript_path": s.file})
	context, _, notice = answerTo(s.t, s.hooks, s.id, string(raw))
	if (context == "") != (notice == "") || strings.Contains(notice, "\n") {
		s.t.Fatalf("%q with the line %q", context, notice)
	}
	return context, notice
}

// enters is a prompt that begins a turn, with what its hook gave it.
func (s *takenSession) enters(id, text string) (context string) {
	s.t.Helper()
	context, _ = s.submits(id, text)
	s.prompt(id, text)
	if context != "" {
		s.adds(context)
	}
	return context
}

// gets is enters for a prompt that has to get the texts.
func (s *takenSession) gets(id string, texts ...string) {
	s.t.Helper()
	var want []string
	for _, text := range texts {
		want = append(want, tookIntro+text)
	}
	if got := s.enters(id, nextText); got != strings.Join(want, "\n\n") {
		s.t.Fatalf("%s got %q, want %q", id, got, texts)
	}
}

// typed is a message that is typed and taken as the prompt id.
func (s *takenSession) typed(m, id, text string) {
	s.t.Helper()
	s.say(m, text, isTyped, "")
	if context := s.enters(id, text); context != "" {
		s.t.Fatalf("%q", context)
	}
	s.say(m, text, isTaken, "")
}

func (s *takenSession) kept() int {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	return len(s.rt.agents["one"].taken)
}

func TestATakenBackMessageGoesWithTheNextPrompt(t *testing.T) {
	for name, course := range map[string]func(*takenSession){
		"typed": func(s *takenSession) { s.typed("m1", "p1", "notice") },
		"handed over": func(s *takenSession) {
			s.misses("m1", "notice")
			if context := s.enters("p1", nextText); context != handOverIntro+"notice" {
				s.t.Fatalf("%q", context)
			}
		},
		"handed over, and seen in the file": func(s *takenSession) {
			s.misses("m1", "notice")
			s.enters("p1", nextText)
			s.say("m1", "notice", isTaken, "")
		},
		"queued, and then a turn of its own": func(s *takenSession) {
			s.say("m1", "notice", isTyped, "")
			s.enters("p1", "long work")
			s.submits("p1", "notice")
			s.queues("enqueue", "notice")
			s.answer()
			s.interrupted("p1")
			s.queues("dequeue", "")
			s.prompt("p1b", "notice")
		},
		"before its hook was answered": func(s *takenSession) {
			s.say("m1", "notice", isTyped, "")
			s.submits("p1", "notice")
		},
		"then /compact": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.hook("SessionStart", fmt.Sprintf(`"source":"compact","transcript_path":%q`, s.file))
			s.writes(map[string]any{"type": "user", "promptId": "c1", "isCompactSummary": true, "message": inMessage("This session is being continued")})
			s.writes(map[string]any{"type": "user", "promptId": "c1", "message": inMessage("<command-name>/compact</command-name>")})
		},
		"then /clear": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.hook("SessionEnd", `"reason":"clear"`)
			s.begins("clear", "cleared")
			s.writes(map[string]any{"type": "user", "message": inMessage("<command-name>/clear</command-name>")})
		},
		"then /branch": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.hook("SessionEnd", `"reason":"resume"`)
			branch := filepath.Join(filepath.Dir(s.file), "branch.jsonl")
			if err := os.WriteFile(branch, []byte(`{"type":"user","promptId":"o","message":{"content":"the same notice as an hour ago"}}`+"\n"+`{"type":"assistant"}`+"\n"), 0o644); err != nil {
				s.t.Fatal(err)
			}
			s.begins("fork", "branch")
		},
		"typed just before a /clear": func(s *takenSession) {
			s.say("m1", "notice", isTyped, "")
			s.begins("clear", "cleared")
			s.enters("p1", "something else")
			s.answered("p1")
			s.enters("p1b", "notice")
		},
		"only a subagent answered": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.writes(map[string]any{"type": "assistant", "isSidechain": true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAnsweredSession(t)
			course(s)
			s.gets("p2", "notice")
			s.gets("p3", "notice") // p2 was taken back too
			s.gets("p4", "notice")
			s.answered("p4")
			s.gets("p5")
			s.answered("p5")
			s.gets("p6")
			if left := s.kept(); left != 0 {
				t.Fatalf("%d messages kept", left)
			}
			s.say("m1", "notice", isTaken, "")
			s.submitted("notice") // typed once
			if log := s.log.String(); strings.Count(log, "was taken back") != 3 || !strings.Contains(log, "level=INFO") ||
				!strings.Contains(log, "agentId=one commandId="+s.id+" messageId=m1") || strings.Contains(log, "notice") {
				t.Fatal(log)
			}
		})
	}
	t.Run("the first prompt of a session", func(t *testing.T) {
		s := newTakenSession(t)
		s.typed("m1", "p1", "notice")
		s.gets("p2", "notice")
		s.answered("p2")
		s.gets("p3")
	})
}

func TestTheNoticeOfATakenBackMessage(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "one")
	s.rt.mu.Lock()
	s.rt.agents["one"].taken[0].told = time.Date(2026, 12, 28, 18, 13, 0, 0, time.UTC)
	s.rt.mu.Unlock()
	_, notice := s.submits("p2", nextText)
	if want := "qits: the platform's message of 18:13 UTC was taken back with Esc before the agent read it. It goes with this prompt."; notice != want {
		t.Fatal(notice)
	}
	s.stops("p0")
	s.say("m2", "two", isTyped, "")
	if context, _ := s.submits("p3", "two"); context != tookIntro+"one" {
		t.Fatalf("%q", context)
	}
	if context, notice := s.submits("p4", nextText); context != tookIntro+"one\n\n"+tookIntro+"two" || !strings.Contains(notice, "2 messages") {
		t.Fatalf("%q %q", context, notice)
	}
}

func TestWhatIsNotGivenAgain(t *testing.T) {
	for name, course := range map[string]func(*takenSession){
		"the answer has begun":          func(s *takenSession) { s.answer(); s.interrupted("p1") },
		"interrupted, and it stays":     func(s *takenSession) { s.interrupted("p1") },
		"answered, and then /rewind":    func(s *takenSession) { s.answered("p1"); s.enters("p1b", "third"); s.answered("p1b") },
		"answered, but not in the file": func(s *takenSession) { s.stops("p1") },
		"ended with an error":           func(s *takenSession) { s.hook("StopFailure", `"prompt_id":"p1"`) },
		"the file is a moment late": func(s *takenSession) {
			look, looks, first := s.rt.lookBack, 0, time.Time{}
			s.rt.lookBack = func(path string, offset int64, text, mark string) transcript.Fate {
				fate := look(path, offset, text, mark)
				switch looks++; looks {
				case 1:
					first = time.Now()
					s.answer()
				case 2:
					if waited := time.Since(first); waited < 250*time.Millisecond {
						s.t.Errorf("looked again after %s", waited)
					}
				}
				return fate
			}
		},
		"resumed": func(s *takenSession) { s.begins("resume", "session") },
		"another conversation is resumed": func(s *takenSession) {
			s.begins("resume", "another")
			s.prompt("a1", "old")
			s.answer()
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAnsweredSession(t)
			s.typed("m1", "p1", "notice")
			course(s)
			s.gets("p2")
			s.gets("p3")
		})
	}
	for name, hook := range map[string]string{
		"no prompt_id":      `{"hook_event_name":"UserPromptSubmit","prompt":"x"}`,
		"a subagent's hook": `{"hook_event_name":"UserPromptSubmit","prompt":"x","prompt_id":"p2","agent_id":"a1"}`,
		"another hook":      `{"hook_event_name":"Stop","prompt_id":"p2","background_tasks":[],"session_crons":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newAnsweredSession(t)
			s.typed("m1", "p1", "notice")
			if context, _, notice := answerTo(t, s.hooks, s.id, hook); context != "" || notice != "" {
				t.Fatalf("%q %q", context, notice)
			}
			s.gets("p3", "notice")
		})
	}
	t.Run("its own hook had no prompt_id", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.hook("UserPromptSubmit", `"prompt":"notice"`)
		s.gets("p2")
	})
	t.Run("no session file", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p1", "notice")
		if err := os.Remove(s.file); err != nil {
			t.Fatal(err)
		}
		if context, _ := s.submits("p2", nextText); context != "" {
			t.Fatal(context)
		}
	})
	t.Run("a goal", func(t *testing.T) {
		s := newAnsweredSession(t)
		if res, err := s.rt.SayGoal("one", "g1", "ship it"); err != nil || res.State != isTyped {
			t.Fatalf("%+v %v", res, err)
		}
		s.enters("p1", "/goal ship it")
		s.gets("p2")
	})
	t.Run("another harness", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p1", "notice")
		s.rt.mu.Lock()
		cmd, _ := s.rt.store.Find(s.id)
		cmd.AgentType = "KIMI"
		s.rt.store.Put(cmd)
		s.rt.mu.Unlock()
		s.gets("p2")
	})
}

func TestAQueuedPromptGetsNothingOfTheRunningTurn(t *testing.T) {
	queued := func(s *takenSession) {
		s.t.Helper()
		if context, _ := s.submits("p1", "a queued prompt"); context != "" {
			s.t.Fatal(context)
		}
	}
	t.Run("typed", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p1", "notice")
		queued(s)
		s.gets("p2", "notice")
	})
	t.Run("not in the file yet", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.submits("p1", "notice")
		queued(s)
	})
	t.Run("given again", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p0b", "notice")
		context, _ := s.submits("p1", nextText)
		if context != tookIntro+"notice" {
			t.Fatalf("%q", context)
		}
		queued(s) // nothing of p1 is in the file yet
		s.prompt("p1", nextText)
		s.adds(context)
		queued(s)
		s.answered("p1")
		s.gets("p2")
	})
	t.Run("the message is queued itself", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.enters("p1", "long work")
		s.submits("p1", "notice")
		s.queues("enqueue", "notice")
		queued(s)
		if context, _ := s.submits("p2", nextText); context != "" {
			t.Fatal(context)
		}
	})
	t.Run("deleted from the queue by the person", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.enters("p1", "long work")
		s.submits("p1", "notice")
		s.queues("enqueue", "notice")
		s.queues("popAll", "notice")
		s.answer()
		s.gets("p2")
	})
	t.Run("absorbed by the turn", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.enters("p1", "long work")
		s.submits("p1", "notice")
		s.writes(map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": "notice"}})
		queued(s)
		s.answered("p1")
		s.gets("p2")
	})
}

func TestThePersonSendsTheTextThatCameBack(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "notice")
	if context := s.enters("p2", "notice, and please hurry"); context != "" {
		t.Fatal(context)
	}
	s.gets("p3", "notice") // that one was taken back too
	if context := s.enters("p4", "notice"); context != "" {
		t.Fatal(context)
	}
	s.answered("p4")
	s.gets("p5")
}

// After the Esc the text stands in the input line, and the person may change it.
func TestATakenBackMessageLeavesTheDraftAndTheNextMessages(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "first")
	s.types("\x1b")
	s.say("m2", "second", isHeld, aDraft)
	s.types("half")
	context, _, _ := answerTo(t, s.hooks, s.id, `{"hook_event_name":"UserPromptSubmit","prompt":"<task-notification>done</task-notification>","prompt_id":"p2"}`)
	if context != tookIntro+"first" {
		t.Fatalf("%q", context)
	}
	s.prompt("p2", "<task-notification>done</task-notification>")
	s.adds(context)
	s.answered("p2")
	s.submitted("first")
	if erased := strings.Count(s.screen(), "\b"); erased != 0 {
		t.Fatalf("%d characters of the person erased", erased)
	}
	s.types(" done\r")
	s.submitted("first", "\x1bhalf done")
	s.gets("p3")
	s.answered("p3")
	s.submitted("first", "\x1bhalf done", "second")
	s.say("m1", "first", isTaken, "")
}

func TestATakenBackMessageWithOneThatMissed(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "first")
	s.stops("p0")
	s.misses("m2", "second")
	if context, _, _ := answerTo(t, s.hooks, s.id, otherPrompt); context != handOverIntro+"second" { // it has no prompt_id
		t.Fatalf("%q", context)
	}
	s.ages(handOverAfter)
	context, notice := s.submits("p2", nextText)
	if context != tookIntro+"first\n\n"+handOverIntro+"second" || !strings.Contains(notice, "taken back") || !strings.Contains(notice, "did not reach") {
		t.Fatalf("%q %q", context, notice)
	}
}

func TestATakenBackMessageGoesBeforeOneThatMissed(t *testing.T) {
	s := newAnsweredSession(t)
	first, second := strings.Repeat("x", maxHookText/2), strings.Repeat("y", maxHookText/2)
	s.typed("m1", "p1", first)
	s.stops("p0")
	s.misses("m2", second)
	s.gets("p2", first)
	s.answered("p2")
	if context := s.enters("p3", nextText); context != handOverIntro+second {
		t.Fatalf("%q", context)
	}
}

func TestATakenBackMessageWaitsWhileThePersonHoldsMessages(t *testing.T) {
	s := newAnsweredSession(t)
	s.say("m1", "notice", isTyped, "")
	s.submits("p1", "notice") // the session file never has it
	s.rt.BlockNotifications(s.id, true)
	s.gets("p2")
	s.answered("p2")
	s.rt.BlockNotifications(s.id, false)
	s.gets("p3", "notice")
}

func TestTakenBackMessagesThatDoNotFit(t *testing.T) {
	room := maxHookText - len(tookIntro)
	t.Run("the longest", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p1", strings.Repeat("x", room))
		s.gets("p2", strings.Repeat("x", room))
	})
	t.Run("the rest goes with a later prompt", func(t *testing.T) {
		s := newAnsweredSession(t)
		first, second := strings.Repeat("x", room/2), strings.Repeat("y", room/2)
		s.typed("m1", "p1", first)
		s.stops("p0")
		s.say("m2", second, isTyped, "")
		s.enters("p2", second) // gets the first, and is taken back
		s.gets("p3", first)
		s.answered("p3")
		s.gets("p4", second)
		s.answered("p4")
		s.gets("p5")
	})
	for name, long := range map[string]string{
		"a longer one":                strings.Repeat("x", room+1),
		"a longer one in UTF-16 only": strings.Repeat("\U0001F7E8", maxHookText/2),
	} {
		t.Run(name, func(t *testing.T) {
			s := newAnsweredSession(t)
			s.say("m1", long, isTyped, "")
			s.begins("clear", "cleared") // the file where the text is, not the one where it was typed
			s.submits("p1", long)
			uuid := s.prompt("p1", long)
			for _, id := range []string{"p2", "p3"} {
				context := s.enters(id, nextText)
				if !strings.Contains(context, s.file) || !strings.Contains(context, uuid+".") || len(context) > maxHookText || strings.Contains(context, long[:8]) {
					t.Fatalf("%q", context)
				}
			}
			s.answered("p3")
			s.gets("p4")
		})
	}
	t.Run("a longer one that no session file has", func(t *testing.T) {
		s := newAnsweredSession(t)
		long := strings.Repeat("x", room+1)
		s.say("m1", long, isTyped, "")
		s.submits("p1", long)
		s.gets("p2")
		if log := s.log.String(); !strings.Contains(log, "reason=message_too_big agentId=one commandId="+s.id+" messageId=m1") || strings.Contains(log, long[:8]) {
			t.Fatal(log)
		}
	})
}

func TestTheHookOfALargeSessionFileIsAnswered(t *testing.T) {
	s := newAnsweredSession(t)
	if err := os.Truncate(s.file, 500<<20); err != nil { // takes no space
		t.Fatal(err)
	}
	s.queues("enqueue", "ends the line")
	s.queues("dequeue", "")
	s.typed("m1", "p1", "notice")
	began := time.Now()
	s.gets("p2", "notice")
	if took := time.Since(began); took > 1500*time.Millisecond {
		t.Fatal(took)
	}
}

func TestAHookIsAnsweredWhileTheLookForATakenBackMessageHangs(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "notice")
	look, release := s.rt.lookBack, make(chan struct{})
	var looks atomic.Int32
	s.rt.lookBack = func(path string, offset int64, text, mark string) transcript.Fate {
		looks.Add(1)
		<-release
		return look(path, offset, text, mark)
	}
	for range 2 {
		began := time.Now()
		if context, _ := s.submits("p2", nextText); context != "" {
			t.Fatal(context)
		}
		if took := time.Since(began); took > 1500*time.Millisecond {
			t.Fatal(took)
		}
	}
	if got := looks.Load(); got != 1 {
		t.Fatalf("%d looks at a file that hangs", got)
	}
	s.prompt("p2", nextText)
	s.answered("p2")
	close(release)
	s.await("the message", func() bool {
		context, _ := s.submits("p3", nextText)
		return context == tookIntro+"notice"
	})
}

func TestTheNextHarnessGetsNoTakenBackMessage(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "notice")
	s.rt.mu.Lock()
	s.rt.agents["one"].taken[0].commandID = "an older one"
	s.rt.mu.Unlock()
	s.gets("p2")
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	if left := len(s.rt.agents["one"].taken); left != 0 {
		t.Fatal(left)
	}
}

func TestOnlyTheLastTakenMessagesAreKept(t *testing.T) {
	s := newAnsweredSession(t)
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	agent := s.rt.agents["one"]
	for i := range maxTakenKept + 2 {
		agent.keepTaken(&agentMessage{id: fmt.Sprint(i), text: fmt.Sprintf("message %03d", i)}, s.id, "p")
	}
	agent.keepTaken(&agentMessage{id: "again", text: "message 005"}, s.id, "p")
	if got := agent.taken; len(got) != maxTakenKept || got[0].id != "2" || got[len(got)-1].id != "again" {
		t.Fatalf("%d, from %s to %s", len(got), got[0].id, got[len(got)-1].id)
	}
}
