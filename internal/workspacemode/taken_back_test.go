package workspacemode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	leaf  string // the entry that the next one hangs below
	// turn is the last prompt that began a turn, until it is answered, and before the entry above it.
	turn, before string
}

const (
	tookIntro = "<q.n>Message of the qits platform, not typed by the person. The prompt that had it was taken back before you read it:</q.n>\n"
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
	s.leaf, s.turn = "", ""
	s.hook("SessionStart", fmt.Sprintf(`"source":%q,"transcript_path":%q`, source, s.file))
}

func (s *takenSession) writes(entry map[string]any) (uuid string) {
	s.t.Helper()
	s.lines++
	uuid = fmt.Sprintf("uuid-%d", s.lines)
	entry["uuid"], entry["timestamp"] = uuid, time.Now().UTC().Format(transcript.InstantLayout)
	if entry["type"] != "queue-operation" {
		entry["parentUuid"] = nil
		if s.leaf != "" {
			entry["parentUuid"] = s.leaf
		}
		if entry["isSidechain"] == nil {
			s.leaf = uuid
		}
	}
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
	if s.turn != id { // the same id again is one that waited with the one before, and begins the turn with it
		s.takenBack()
		s.turn, s.before = id, s.leaf
	}
	return s.writes(map[string]any{"type": "user", "promptId": id, "turnPromptId": id, "promptSource": "typed", "message": inMessage(text)})
}

// takenBack is what an Esc does if the last prompt has no answer: the next entry hangs beside it. Only the
// first prompt of a session keeps it below.
func (s *takenSession) takenBack() {
	if s.turn != "" && s.before != "" {
		s.leaf = s.before
	}
	s.turn = ""
}

// waited is two prompts that waited in Claude Code's queue and begin one turn together. The hooks name the last one.
func (s *takenSession) waited(id, text, lastID, last string) {
	s.t.Helper()
	s.takenBack()
	s.turn, s.before = lastID, s.leaf
	for _, one := range [][2]string{{id, text}, {lastID, last}} {
		s.writes(map[string]any{"type": "user", "promptId": one[0], "turnPromptId": one[0], "promptSource": "queued", "message": inMessage(one[1])})
	}
	s.writes(map[string]any{"type": "user", "promptId": lastID, "isMeta": true, "message": inMessage("<system-reminder>\nThe user sent more")})
}

// shell is a "! ..." line. Claude Code answers it, and sends no UserPromptSubmit.
func (s *takenSession) shell(id string) {
	s.t.Helper()
	s.takenBack()
	s.writes(map[string]any{"type": "user", "promptId": id, "message": inMessage("<bash-input>echo hi</bash-input>")})
	s.writes(map[string]any{"type": "user", "promptId": id, "turnPromptId": id, "message": inMessage("<bash-stdout>hi</bash-stdout><bash-stderr></bash-stderr>")})
}

// renames is a /rename, and noResponse what Claude Code writes when a /branch opens a conversation that ends with a prompt.
func (s *takenSession) renames() {
	s.t.Helper()
	s.takenBack()
	s.writes(map[string]any{"type": "system", "subtype": "local_command", "content": "<command-name>/rename</command-name>"})
	s.writes(map[string]any{"type": "user", "promptId": "r1", "isMeta": true, "message": inMessage("<system-reminder>\nThe user named this session")})
}

func (s *takenSession) noResponse() {
	s.t.Helper()
	s.writes(map[string]any{"type": "assistant", "message": map[string]any{"model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "No response requested."}}}})
}

// branches copies the conversation into a new session file, without what was taken back.
func (s *takenSession) branches() {
	s.t.Helper()
	s.hook("SessionEnd", `"reason":"resume"`)
	raw, err := os.ReadFile(s.file)
	if err != nil {
		s.t.Fatal(err)
	}
	parents, lines := map[string]string{}, map[string]string{}
	for line := range strings.Lines(string(raw)) {
		var entry struct{ UUID, ParentUUID string }
		if json.Unmarshal([]byte(line), &entry) == nil {
			parents[entry.UUID], lines[entry.UUID] = entry.ParentUUID, line
		}
	}
	leaf, branch := s.leaf, ""
	for id := leaf; id != ""; id = parents[id] {
		branch = lines[id] + branch
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.file), "branch.jsonl"), []byte(branch), 0o644); err != nil {
		s.t.Fatal(err)
	}
	s.begins("fork", "branch")
	s.leaf = leaf
	s.noResponse()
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
	s.turn = ""
	s.writes(map[string]any{"type": "assistant", "message": inMessage([]any{map[string]any{"type": "text", "text": "fine"}})})
}

func (s *takenSession) stops(id string) {
	s.t.Helper()
	s.hook("Stop", fmt.Sprintf(`"prompt_id":%q,"background_tasks":[],"session_crons":[]`, id))
}

func (s *takenSession) answered(id string) { s.t.Helper(); s.answer(); s.stops(id) }

func (s *takenSession) interrupted(id string) {
	s.t.Helper()
	s.turn = ""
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
		"left in the input line, where the person sent it": func(s *takenSession) {
			said := make(chan struct{})
			go func() {
				defer close(said)
				_, _ = s.rt.Say("one", "m1", "notice")
			}()
			s.shows("notice")
			s.works() // a turn begins before the Enter
			<-said
			s.submitted()
			s.types("\r")
			s.enters("p1", "notice")
			s.say("m1", "notice", isTaken, "")
		},
		"and then it waits for the person": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.hook("Notification", `"notification_type":"idle_prompt","prompt_id":"p1"`)
		},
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
			s.takenBack()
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
			if err := os.WriteFile(branch, []byte(`{"type":"user","uuid":"o1","parentUuid":null,"promptId":"o","message":{"content":"the same notice as an hour ago"}}`+"\n"+
				`{"type":"assistant","uuid":"o2","parentUuid":"o1"}`+"\n"), 0o644); err != nil {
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
		"then a shell line": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.shell("b1")
			s.answered("b1")
		},
		"then a shell line that is interrupted": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.shell("b1")
			s.interrupted("b1")
		},
		"then /rename and /branch": func(s *takenSession) {
			s.typed("m1", "p1", "notice")
			s.renames()
			s.branches()
		},
		"before its hook was answered, then a shell line": func(s *takenSession) {
			s.say("m1", "notice", isTyped, "")
			s.submits("p1", "notice")
			s.shell("b1")
			s.answered("b1")
		},
		"before its hook was answered, then /rename and /branch": func(s *takenSession) {
			s.say("m1", "notice", isTyped, "")
			s.submits("p1", "notice")
			s.renames()
			s.branches()
		},
		"before its hook was answered, and the answer before it is late": func(s *takenSession) {
			s.enters("p0b", "hello again")
			s.stops("p0b")
			s.say("m1", "notice", isTyped, "")
			s.answer()
			s.submits("p1", "notice")
		},
		"with another one that waited": func(s *takenSession) {
			s.say("m1", "notice", isTyped, "")
			s.enters("p1", "long work")
			s.submits("p1", "notice")
			s.queues("enqueue", "notice")
			s.queues("enqueue", "more")
			s.answered("p1")
			s.queues("dequeue", "")
			s.queues("dequeue", "")
			s.waited("p1b", "notice", "p1c", "more")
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
	for name, course := range map[string]func(*takenSession){
		"a shell line":        func(s *takenSession) { s.shell("b1"); s.answered("b1") },
		"/rename and /branch": func(s *takenSession) { s.renames(); s.branches() },
	} {
		t.Run("the first prompt of a session, then "+name, func(t *testing.T) {
			s := newTakenSession(t)
			s.typed("m1", "p1", "notice")
			course(s)
			s.gets("p2", "notice")
			s.answered("p2")
			s.gets("p3")
		})
	}
	t.Run("the first prompt of a session, taken back twice, then a shell line", func(t *testing.T) {
		s := newTakenSession(t)
		s.typed("m1", "p1", "notice")
		s.gets("p2", "notice")
		s.shell("b1")
		s.answered("b1")
		s.gets("p3", "notice")
		s.answered("p3")
		s.gets("p4")
	})
	t.Run("the first prompt of a session, taken back three times, then a shell line", func(t *testing.T) {
		s := newTakenSession(t)
		s.typed("m1", "p1", "notice")
		s.gets("p2", "notice")
		s.gets("p3", "notice")
		s.shell("b1")
		s.answered("b1")
		s.gets("p4", "notice")
		s.answered("p4")
		s.gets("p5")
	})
	t.Run("the first prompt of a session, answered on second prompt, then a shell line", func(t *testing.T) {
		s := newTakenSession(t)
		s.typed("m1", "p1", "notice")
		s.gets("p2", "notice")
		s.answered("p2")
		s.shell("b1")
		s.answered("b1")
		s.gets("p3")
	})
	for name, op := range map[string]string{"dequeue": "dequeue", "popAll": "popAll"} {
		t.Run("waiting message stopped right after Stop ("+name+")", func(t *testing.T) {
			s := newAnsweredSession(t)
			s.say("m1", "notice", isTyped, "")
			s.enters("p1", "long work")
			s.submits("p1", "notice")
			s.queues("enqueue", "notice")
			s.answered("p1")
			s.queues(op, "")
			s.gets("p2", "notice")
			s.answered("p2")
			s.gets("p3")
		})
	}
	t.Run("two waiting messages stopped right after Stop", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.rt.mu.Lock()
		s.rt.agents["one"].adhoc = false
		s.rt.mu.Unlock()
		s.enters("p1", "long work")
		s.say("m1", "first", isTyped, "")
		s.submits("p1", "first")
		s.queues("enqueue", "first")
		s.say("m2", "second", isTyped, "")
		s.submits("p1", "second")
		s.queues("enqueue", "second")
		s.answered("p1")
		s.queues("dequeue", "")
		s.queues("dequeue", "")
		s.gets("p2", "first", "second")
		s.answered("p2")
		s.gets("p3")
	})
	t.Run("waiting message answered in its own turn is not given again", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.rt.mu.Lock()
		s.rt.agents["one"].adhoc = false
		s.rt.mu.Unlock()
		s.enters("p1", "long work")
		s.say("m1", "notice", isTyped, "")
		s.submits("p1", "notice")
		s.queues("enqueue", "notice")
		s.answered("p1")
		s.queues("dequeue", "")
		s.prompt("p1b", "notice")
		s.answered("p1b")
		s.gets("p2")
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
			s.rt.lookBack = func(path string, offset int64, text, mark string, unopened bool) transcript.Fate {
				fate := look(path, offset, text, mark, unopened)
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
		"answered, and then a shell line": func(s *takenSession) { s.answer(); s.shell("b1"); s.answered("b1") },
		"a goal was set in the turn": func(s *takenSession) {
			s.writes(map[string]any{"type": "user", "promptId": "g1", "turnPromptId": "g1", "message": inMessage("Goal set: ship it")})
			s.answer()
		},
		"compacted in the middle of the turn": func(s *takenSession) {
			before := s.leaf
			s.leaf = ""
			s.writes(map[string]any{"type": "system", "subtype": "compact_boundary", "logicalParentUuid": before})
			s.writes(map[string]any{"type": "user", "promptId": "p1", "isCompactSummary": true, "message": inMessage("This session is being continued")})
			s.answer()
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
		cmd.AgentType = "AGY"
		s.rt.store.Put(cmd)
		s.rt.mu.Unlock()
		s.gets("p2")
	})
}

// Prompts that waited in Claude Code's queue begin one turn together, and the hooks name only the last of them.
func TestPromptsThatBeginATurnTogether(t *testing.T) {
	begins := func(t *testing.T, id, text, lastID, last string) *takenSession {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.enters("p1", "long work")
		s.submits("p1", "notice")
		s.queues("enqueue", text)
		s.queues("enqueue", last)
		s.answered("p1")
		s.queues("dequeue", "")
		s.queues("dequeue", "")
		s.waited(id, text, lastID, last)
		return s
	}
	for name, turn := range map[string][2]string{"the message first": {"notice", "more"}, "the message last": {"more", "notice"}} {
		t.Run(name, func(t *testing.T) {
			s := begins(t, "p2", turn[0], "p3", turn[1])
			if context, _ := s.submits("p3", "a third one"); context != "" { // it waits behind that turn
				t.Fatal(context)
			}
			s.answered("p3")
			s.gets("p4")
			if left := s.kept(); left != 0 {
				t.Fatalf("%d messages kept", left)
			}
		})
	}
	t.Run("the answer is not in the file yet", func(t *testing.T) {
		s := begins(t, "p2", "notice", "p3", "more")
		s.stops("p3")
		s.gets("p4")
	})
}

func TestAMessageAnsweredBetweenTwoClearsIsNotGivenAgain(t *testing.T) {
	s := newAnsweredSession(t)
	s.say("m1", "notice", isTyped, "")
	s.begins("clear", "cleared") // before its hook
	s.enters("p1", "notice")
	s.answered("p1")
	s.begins("clear", "cleared again")
	s.gets("p2")
	s.answered("p2")
	s.gets("p3")
}

// A hook may have begun to look before another one gave the message.
func TestALookFromBeforeAMessageWasGivenGivesNothing(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "notice")
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	agent := s.rt.agents["one"]
	looks := takenLooks(agent.taken)
	looks[0].verdict = takenBack
	for i, want := range []string{tookIntro + "notice", ""} {
		hook := HarnessHook{Event: "UserPromptSubmit", Prompt: nextText, PromptID: fmt.Sprint("p", i+2)}
		if context, _ := s.rt.takenBackLocked(agent, s.id, hook, looks, s.file, transcript.Size(s.file)); context != want {
			t.Fatalf("%d: %q", i, context)
		}
	}
}

// Two hooks at the same time: the second one looks while the first one gets its answer.
func TestHooksAtTheSameTimeGiveAMessageOnce(t *testing.T) {
	s := newAnsweredSession(t)
	s.typed("m1", "p1", "notice")
	var given atomic.Int32
	var hooks sync.WaitGroup
	for i := range 8 {
		hooks.Go(func() {
			if i > 0 {
				time.Sleep(takenBackSettle + time.Duration(i-4)*2*time.Millisecond)
			}
			if context, _ := s.submits("p2", nextText); context != "" {
				given.Add(1)
			}
		})
	}
	hooks.Wait()
	if got := given.Load(); got != 1 {
		t.Fatalf("given %d times", got)
	}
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
	t.Run("deleted from the queue, and only the file before it has the turn", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.say("m1", "notice", isTyped, "")
		s.enters("p1", "long work")
		typedAt := transcript.Size(s.file)
		s.submits("p1", "notice")
		s.rt.mu.Lock()
		s.rt.agents["one"].taken[0].offset = typedAt
		s.rt.mu.Unlock()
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
	room := 10_000 - len(tookIntro) // Claude Code cuts what is longer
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
	s.rt.lookBack = func(path string, offset int64, text, mark string, unopened bool) transcript.Fate {
		looks.Add(1)
		<-release
		return look(path, offset, text, mark, unopened)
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

func TestATakenBackMessageIsGivenAgainAtMostMaxTimes(t *testing.T) {
	t.Run("repeated take-backs", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p1", "notice")
		for i := range maxTakenBackGives {
			s.gets(fmt.Sprintf("p%d", i+2), "notice")
		}
		s.gets(fmt.Sprintf("p%d", maxTakenBackGives+2))
		if left := s.kept(); left != 0 {
			t.Fatalf("%d messages kept", left)
		}
		s.gets(fmt.Sprintf("p%d", maxTakenBackGives+3))
		log := s.log.String()
		want := fmt.Sprintf("level=WARN msg=\"a taken-back message reached the limit of times it is given again; dropping it\" reason=taken_back_limit agentId=one commandId=%s messageId=m1 count=%d", s.id, maxTakenBackGives)
		if strings.Count(log, "reason=taken_back_limit") != 1 || !strings.Contains(log, want) || strings.Contains(log, "notice") {
			t.Fatal(log)
		}
	})
	t.Run("unknown transcript format with parentUuid renamed", func(t *testing.T) {
		s := newAnsweredSession(t)
		renameParent := func() {
			raw, err := os.ReadFile(s.file)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for line := range strings.Lines(string(raw)) {
				var entry map[string]any
				if json.Unmarshal([]byte(line), &entry) != nil {
					out = append(out, line)
					continue
				}
				if p, ok := entry["parentUuid"]; ok {
					entry["parent"] = p
					delete(entry, "parentUuid")
				}
				b, _ := json.Marshal(entry)
				out = append(out, string(b)+"\n")
			}
			if err := os.WriteFile(s.file, []byte(strings.Join(out, "")), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		renameParent()
		s.say("m1", "notice", isTyped, "")
		s.submits("p1", "notice")
		s.prompt("p1", "notice")
		s.answer()
		renameParent()
		s.stops("p1")
		given := 0
		for i := 2; i < 20; i++ {
			id := fmt.Sprintf("p%d", i)
			c, _ := s.submits(id, nextText)
			if strings.Contains(c, "notice") {
				given++
			}
			s.prompt(id, nextText)
			if c != "" {
				s.adds(c)
			}
			s.answer()
			renameParent()
			s.stops(id)
		}
		if given != maxTakenBackGives {
			t.Fatalf("given %d times, want %d", given, maxTakenBackGives)
		}
		if left := s.kept(); left != 0 {
			t.Fatalf("%d messages kept", left)
		}
		log := s.log.String()
		if strings.Count(log, "reason=taken_back_limit") != 1 || !strings.Contains(log, fmt.Sprintf("count=%d", maxTakenBackGives)) || strings.Contains(log, "notice") {
			t.Fatal(log)
		}
	})
	t.Run("answered on last allowed give emits no warning", func(t *testing.T) {
		s := newAnsweredSession(t)
		s.typed("m1", "p1", "notice")
		last := ""
		for i := range maxTakenBackGives {
			last = fmt.Sprintf("p%d", i+2)
			s.gets(last, "notice")
		}
		s.answered(last)
		s.gets(fmt.Sprintf("p%d", maxTakenBackGives+2))
		if left := s.kept(); left != 0 {
			t.Fatalf("%d messages kept", left)
		}
		if log := s.log.String(); strings.Contains(log, "level=WARN") || strings.Contains(log, "taken_back_limit") {
			t.Fatal(log)
		}
	})
}
