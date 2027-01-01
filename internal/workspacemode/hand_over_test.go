package workspacemode

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

const (
	handedEntry = `{"type":"attachment","timestamp":"NOW","attachment":{"type":"hook_additional_context","hookEvent":"UserPromptSubmit","content":[TEXT]}}`
	otherPrompt = `{"hook_event_name":"UserPromptSubmit","prompt":"<task-notification>done</task-notification>"}`
	aDraft      = "DRAFT"
	aMenu       = "MENU"
	isHeld      = "HELD"
	isTyped     = "TYPED"
	isTaken     = "TAKEN"
)

// newMissSession is an ad-hoc agent's session that has begun and has a session file.
func newMissSession(t *testing.T) *personSession {
	t.Helper()
	s := newPersonSession(t)
	s.rt.messagePatience = 20 * time.Millisecond
	s.starts()
	s.records(userEntry, "hello")
	return s
}

func (s *personSession) records(entry, text string) {
	s.t.Helper()
	(&told{t: s.t, rt: s.rt}).records(entry, text)
}

func (s *personSession) say(id, text, state, reason string) {
	s.t.Helper()
	res, err := s.rt.Say("one", id, text)
	if err != nil || res.State != state || res.Reason != reason {
		s.t.Fatalf("say %s: %+v %v, want %s %s", id, res, err, state, reason)
	}
}

// ages makes the last typing, the last handover and the last miss older.
func (s *personSession) ages(by time.Duration) {
	s.t.Helper()
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	agent := s.rt.agents["one"]
	for _, at := range []*time.Time{&agent.message.typedAt, &agent.message.handedAt, &agent.person.missed} {
		if !at.IsZero() {
			*at = at.Add(-by)
		}
	}
}

// answer is the whole answer to hook.
func answerTo(t *testing.T, hooks *HookWebhook, id, hook string) (context, title, notice string) {
	t.Helper()
	raw := hooks.HandleRaw(id, []byte(hook))
	if len(raw) == 0 {
		return "", "", ""
	}
	var got struct {
		HookSpecificOutput struct{ HookEventName, SessionTitle, AdditionalContext string }
		SystemMessage      string
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.HookSpecificOutput.HookEventName != "UserPromptSubmit" {
		t.Fatalf("answered %s: %v", raw, err)
	}
	return got.HookSpecificOutput.AdditionalContext, got.HookSpecificOutput.SessionTitle, got.SystemMessage
}

func (s *personSession) hands(text string) (notice string) {
	s.t.Helper()
	context, _, notice := answerTo(s.t, s.hooks, s.id, otherPrompt)
	want := ""
	if text != "" {
		want = handOverIntro + text
	}
	if context != want || (notice == "") != (text == "") || strings.Contains(notice, "\n") {
		s.t.Fatalf("handed over %q with %q, want %q", context, notice, want)
	}
	return notice
}

// misses types the message into a subagent's view: nothing tells of it.
func (s *personSession) misses(id, text string) {
	s.t.Helper()
	s.say(id, text, isTyped, "")
	s.ages(handOverAfter)
}

func TestAMissedMessageIsHandedOverWithTheNextPrompt(t *testing.T) {
	s := newMissSession(t)
	s.say("m1", "your wait\nmatched", isTyped, "")
	s.hands("") // it may still be on its way
	s.idles()
	s.ages(handOverAfter)
	s.name("one 1/3")
	context, title, notice := answerTo(t, s.hooks, s.id, otherPrompt)
	if context != handOverIntro+"your wait\nmatched" || title != "one 1/3" || !strings.Contains(notice, "did not reach the main conversation") {
		t.Fatalf("%q %q %q", context, title, notice)
	}
	if log := s.log.String(); !strings.Contains(log, "level=WARN") || !strings.Contains(log, "reason=input_not_taken") ||
		!strings.Contains(log, "messageId=m1") || !strings.Contains(log, "typings=1") || strings.Contains(log, "your wait") {
		t.Fatal(log)
	}
	s.say("m1", "your wait\nmatched", isTyped, "")
	s.hands("") // the file may be late
	s.ages(handOverAfter)
	s.hands("your wait\nmatched") // the answer was lost
	s.records(handedEntry, context)
	s.ages(handOverAfter)
	s.hands("")
	s.say("m1", "your wait\nmatched", isTaken, "")
	s.idles()
	s.submitted(`your wait\nmatched`, "/rename one 1/3") // these prompts told no title, so the name is typed too
}

func TestTheNextMessagesGoOutAfterAMiss(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "first")
	s.hands("first")
	s.records(handedEntry, handOverIntro+"first")
	s.say("m1", "first", isTaken, "")
	s.idles()

	// The view may still be open: a goal and a name reach the main conversation, a message does not.
	if res, err := s.rt.SayGoal("one", "g1", "ship it"); err != nil || res.State != isTyped {
		t.Fatalf("%+v %v", res, err)
	}
	s.submitted("first", "/goal ship it")
	s.hook("UserPromptSubmit", `"prompt":"/goal ship it"`)
	s.idles()
	s.name("one 1/3")
	s.submitted("first", "/goal ship it", "/rename one 1/3")
	s.say("m2", "second", isHeld, aMenu)
	if block := s.rt.PromptBlock(s.id); block != aMenu {
		t.Fatal(block)
	}
	s.submitted("first", "/goal ship it", "/rename one 1/3")
	if notice := s.hands("second"); strings.Contains(notice, "subagent") {
		t.Fatal(notice)
	}
	s.records(handedEntry, handOverIntro+"second")
	s.say("m2", "second", isTaken, "")
	s.idles()

	s.say("m3", "third", isHeld, aMenu)
	s.ages(missRest)
	s.submitted("first", "/goal ship it", "/rename one 1/3", "third") // without another call
}

func TestThePersonFreesThePromptAfterAMiss(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "first")
	s.hands("first")
	s.idles()
	s.say("m2", "second", isHeld, aMenu)
	s.rt.FreePrompt(s.id)
	s.submitted("first", "second")
}

func TestWhatIsNotHandedOver(t *testing.T) {
	long := strings.Repeat("x", maxHookText-len(handOverIntro))
	for name, tc := range map[string]struct {
		text, hook string
		then       func(*personSession)
	}{
		"its own prompt":         {hook: `{"hook_event_name":"UserPromptSubmit","prompt":"and notice"}`},
		"a subagent's hook":      {hook: `{"hook_event_name":"UserPromptSubmit","prompt":"x","agent_id":"a1"}`},
		"another hook":           {hook: `{"hook_event_name":"Stop","background_tasks":[],"session_crons":[]}`},
		"queued":                 {then: func(s *personSession) { s.records(enqueueEntry, "notice") }},
		"taken in a turn":        {then: func(s *personSession) { s.records(absorbedEntry, "notice") }},
		"too long":               {text: long + "x"},
		"too long as Claude has": {text: strings.Repeat("\U0001F7E8", maxHookText/2)},
		"no session file": {then: func(s *personSession) {
			agent := s.rt.agents["one"]
			path, _ := s.rt.sessionFiles.MainFile(agent.directory, agent.sessionID)
			if err := os.Remove(path); err != nil {
				s.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMissSession(t)
			if tc.text == "" {
				tc.text = "notice"
			}
			s.misses("m1", tc.text)
			if tc.then != nil {
				tc.then(s)
			}
			if tc.hook == "" {
				tc.hook = otherPrompt
			}
			if context, _, notice := answerTo(t, s.hooks, s.id, tc.hook); context != "" || notice != "" {
				t.Fatalf("%q %q", context, notice)
			}
		})
	}
	t.Run("the longest", func(t *testing.T) {
		s := newMissSession(t)
		s.misses("m1", long)
		s.hands(long)
	})
	t.Run("a goal", func(t *testing.T) {
		s := newMissSession(t)
		if res, err := s.rt.SayGoal("one", "g1", "ship it"); err != nil || res.State != isTyped {
			t.Fatalf("%+v %v", res, err)
		}
		s.ages(handOverAfter)
		s.hands("")
	})
}

// A session file that is read slowly, or a broken hook, must not hold up the turn.
func TestASlowLookDoesNotHoldTheHook(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "notice")
	s.name("one 1/3")
	read, release := s.rt.promptLines, make(chan struct{})
	s.rt.promptLines = func(path string, offset int64) []string {
		<-release
		return read(path, offset)
	}
	began := time.Now()
	if context, title, _ := answerTo(t, s.hooks, s.id, otherPrompt); context != "" || title != "one 1/3" {
		t.Fatalf("%q %q", context, title)
	}
	for _, hook := range []string{``, `{`, `null`, `[]`, `7`, `{"hook_event_name":7,"prompt":{}}`, `{"hook_event_name":"Stop","background_tasks":7}`} {
		if raw := s.hooks.HandleRaw(s.id, []byte(hook)); len(raw) != 0 {
			t.Fatalf("%s: %s", hook, raw)
		}
	}
	if took := time.Since(began); took > 2*handOverLook {
		t.Fatal(took)
	}
	close(release)
	s.await("the message", func() bool {
		context, _, _ := answerTo(t, s.hooks, s.id, otherPrompt)
		return context != ""
	})
}

// The limit is a number here: handOverLook must not grow unseen.
func TestAHookIsAnsweredWhileTheSessionFileHangs(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "notice")
	read, release := s.rt.promptLines, make(chan struct{})
	defer close(release)
	s.rt.promptLines = func(path string, offset int64) []string {
		<-release
		return read(path, offset)
	}
	began := time.Now()
	s.hands("")
	if took := time.Since(began); took > 1500*time.Millisecond {
		t.Fatal(took)
	}
}

// An arrow key may have opened a menu, so the message is not typed again. It is not held either.
func TestAMessageThatWasNotTakenIsNotTypedIntoAMenu(t *testing.T) {
	s := newMissSession(t)
	s.say("m1", "first", isTyped, "")
	s.idles()
	s.types("\x1b[A")
	s.ages(time.Minute)
	time.Sleep(3 * s.rt.messagePatience)
	s.say("m1", "first", isTyped, "")
	s.submitted("first")
}

func TestAHandoverLeavesTheDraft(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "first")
	s.idles()
	s.types("half")
	time.Sleep(3 * s.rt.messagePatience)
	s.ages(time.Minute)
	s.say("m1", "first", isHeld, aDraft) // to be typed again
	s.hands("first")
	s.records(handedEntry, handOverIntro+"first")
	s.say("m1", "first", isTaken, "")
	s.idles()
	s.ages(missRest)
	s.say("m2", "second", isHeld, aDraft)
	s.name("one 1/3")
	s.submitted("first")
	if erased := strings.Count(s.screen(), "\b"); erased != 0 {
		t.Fatalf("%d characters of the person erased", erased)
	}
	s.types(" done\r")
	s.submitted("first", "half done")
	s.works()
	s.idles()
	s.submitted("first", "half done", "second")
}

func TestNothingIsTypedIntoADialogAfterAMiss(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "first")
	s.asks()
	s.hands("first") // a subagent's dialog, beside a turn that begins
	s.asks()
	s.records(handedEntry, handOverIntro+"first")
	s.ages(missRest)
	s.say("m1", "first", isTaken, "")
	s.say("m2", "second", isHeld, "DIALOG")
	s.submitted("first")
}

// The Enter behind the text was lost. What is left goes before the next text, and no name is typed for it.
func TestWhatIsLeftOfAHandedOverMessageIsErased(t *testing.T) {
	leaves := func(t *testing.T) *personSession {
		s := newMissSession(t)
		s.misses("m1", "first")
		s.submitted("first")
		if !s.rt.registry.Input(s.id, []byte("first")) { // as if it still stood there
			t.Fatal("no input")
		}
		s.hands("first")
		s.records(handedEntry, handOverIntro+"first")
		s.say("m1", "first", isTaken, "")
		s.idles()
		s.submitted("first")
		return s
	}
	t.Run("before a name", func(t *testing.T) {
		s := leaves(t)
		s.name("one 1/3")
		s.submitted("first", "/rename one 1/3")
	})
	t.Run("before a message", func(t *testing.T) {
		s := leaves(t)
		s.ages(missRest)
		s.say("m2", "second", isTyped, "")
		s.submitted("first", "second")
	})
	t.Run("a name that comes with a hook is not typed", func(t *testing.T) {
		s := leaves(t)
		s.types("x") // a draft: the name cannot be typed
		s.name("one 1/3")
		time.Sleep(100 * time.Millisecond)
		s.types("\x7f")
		s.prompts("one", "one 1/3")
		s.prompts("one 1/3", "")
		s.idles()
		s.submitted("first")
	})
}

func TestAMissedMessageIsTypedAgainEveryTenMinutes(t *testing.T) {
	s := newMissSession(t)
	again := func() {
		time.Sleep(3 * s.rt.messagePatience)
		s.say("m1", "notice", isTyped, "")
		s.idles() // the subagent has it, and the main conversation goes on being idle
	}
	s.say("m1", "notice", isTyped, "")
	s.idles()
	again()
	again()
	want := []string{"notice", "notice", "notice"}
	s.submitted(want...)
	again()
	s.ages(missRest - time.Minute)
	again()
	s.submitted(want...)
	for range 2 {
		s.ages(missRest)
		again()
		again()
		want = append(want, "notice")
		s.submitted(want...)
	}
	s.ages(missRest)
	s.types("half")
	time.Sleep(3 * s.rt.messagePatience)
	s.say("m1", "notice", isHeld, aDraft)
	s.submitted(want...)
}

// Its hooks take no text, so later messages must not wait for ever.
func TestAntigravityCountsAMissedMessageAsTaken(t *testing.T) {
	s := newMissSession(t)
	s.rt.mu.Lock()
	cmd, _ := s.rt.store.Find(s.id)
	cmd.AgentType = apigen.AgentTypeAgy.String()
	cmd.AgentLaunchRecord = `{"activityTracking":true}`
	s.rt.store.Put(cmd)
	s.rt.agents["one"].harness = apigen.AgentTypeAgy
	s.rt.mu.Unlock()
	for range maxMessageTypings {
		s.say("m1", "notice", isTyped, "")
		s.idles()
		time.Sleep(3 * s.rt.messagePatience)
	}
	if strings.Contains(s.log.String(), "level=WARN") {
		t.Fatal(s.log.String())
	}
	s.say("m1", "notice", isTaken, "")
	if log := s.log.String(); !strings.Contains(log, "level=WARN") || !strings.Contains(log, "messageId=m1") {
		t.Fatal(log)
	}
	s.say("m2", "next", isTyped, "")
	s.submitted("notice", "notice", "notice", "next")

}

// Nobody is at a work agent's terminal: it stays TYPED after three typings, which raises MESSAGE_UNHEARD.
func TestAWorkAgentGetsAMissedMessageWithTheNextPrompt(t *testing.T) {
	s := newTold(t)
	s.hooks.onHook = s.rt.ObserveHook
	s.records(userEntry, "hello")
	s.stop()
	s.rt.messagePatience = time.Millisecond
	for range 4 * maxMessageTypings {
		s.say("m1", "do it", isTyped, "")
		time.Sleep(5 * time.Millisecond)
	}
	agent := s.rt.agents["one"]
	lines := s.pty.lines()
	agent.message.typedAt = time.Now().Add(-2 * missRest)
	s.say("m1", "do it", isTyped, "")
	s.entered(lines...)
	if got := strings.Count(strings.Join(lines, "|"), "do it"); got != maxMessageTypings {
		t.Fatalf("typed %d times", got)
	}
	if context, _, _ := answerTo(t, s.hooks, s.id, otherPrompt); context != handOverIntro+"do it" {
		t.Fatalf("%q", context)
	}
	s.records(handedEntry, handOverIntro+"do it")
	s.say("m1", "do it", isTaken, "")
	s.say("m2", codingagents.TurnOneLine("and that"), isTyped, "") // no rest: nobody has a view open
}

func TestHandOverAndTakenBackWrapOnlyPreamble(t *testing.T) {
	if !strings.HasPrefix(handOverIntro, "<q.n>") || !strings.HasSuffix(handOverIntro, "</q.n>\n") {
		t.Fatalf("handOverIntro = %q", handOverIntro)
	}
	if !strings.HasPrefix(takenBackIntro, "<q.n>") || !strings.HasSuffix(takenBackIntro, "</q.n>\n") {
		t.Fatalf("takenBackIntro = %q", takenBackIntro)
	}
	if !strings.HasPrefix(takenBackPlace, "<q.n>") || !strings.HasSuffix(takenBackPlace, "</q.n>") {
		t.Fatalf("takenBackPlace = %q", takenBackPlace)
	}
	// Wrapped platform message: standalone preamble block followed by message block with no nesting.
	s := newMissSession(t)
	wrapped := "<q.n>(dev just commented on qits-6149)</q.n>"
	s.misses("m-wrapped", wrapped)
	context, _, _ := answerTo(t, s.hooks, s.id, otherPrompt)
	want := handOverIntro + wrapped
	if context != want {
		t.Fatalf("context = %q, want %q", context, want)
	}
	if strings.Count(context, "<q.n>") != 2 || strings.Count(context, "</q.n>") != 2 {
		t.Fatalf("unexpected tag counts in %q", context)
	}
	// Human prompt text passed through handOver is NOT wrapped in <q.n>.
	s2 := newMissSession(t)
	human := "please review this change"
	s2.misses("m-human", human)
	ctx2, _, _ := answerTo(t, s2.hooks, s2.id, otherPrompt)
	if ctx2 != handOverIntro+human {
		t.Fatalf("ctx2 = %q, want %q", ctx2, handOverIntro+human)
	}
	if strings.Count(ctx2, "<q.n>") != 1 || strings.Count(ctx2, "</q.n>") != 1 {
		t.Fatalf("human prompt should not be wrapped: %q", ctx2)
	}
}
