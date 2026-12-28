package workspacemode

import (
	"strings"
	"testing"
	"time"
)

const isBlocked = "NOTIFICATIONS_BLOCKED"

func (s *personSession) blocks(want bool) {
	s.t.Helper()
	if got, ok := s.rt.NotificationsBlocked(s.id); got != want || !ok {
		s.t.Fatalf("blocked %v (%v), want %v", got, ok, want)
	}
}

func (s *personSession) held(count int) {
	s.t.Helper()
	time.Sleep(300 * time.Millisecond)
	if got := s.queue(); got != count {
		s.t.Fatalf("%d held, want %d", got, count)
	}
}

func TestAPersonHoldsEveryMessageUntilTheyUnblock(t *testing.T) {
	s := newMissSession(t)
	s.idles()
	s.blocks(false)
	s.rt.BlockNotifications(s.id, true)
	s.blocks(true)
	if got := s.rt.PromptBlock(s.id); got != "" {
		t.Fatalf("the person's own prompts are held: %q", got)
	}
	s.say("m1", "first", isHeld, isBlocked)
	s.turn("second", true)
	s.types("mine\r")
	s.works()
	s.idles()
	s.types("\x1b\x7f")
	s.rt.FreePrompt(s.id) // of the guessed block only
	s.blocks(true)
	s.say("m1", "first", isHeld, isBlocked)
	s.submitted("mine")
	if res, err := s.rt.SayGoal("one", "g1", "ship it"); err != nil || res.State != isHeld || !res.Dropped || res.Reason != isBlocked {
		t.Fatalf("%+v %v", res, err)
	}

	s.say("m1", "first", isHeld, isBlocked)
	s.rt.BlockNotifications(s.id, false)
	s.blocks(false)
	s.submitted("mine", "first")
	s.works()
	s.idles()
	s.submitted("mine", "first", "second")
}

func TestABlockedMessageIsNotHandedOver(t *testing.T) {
	s := newMissSession(t)
	s.misses("m1", "first")
	s.rt.BlockNotifications(s.id, true)
	s.hands("")
	s.idles()
	s.ages(2 * missRest)
	s.say("m1", "first", isTyped, "") // nor typed again
	s.hands("")
	s.submitted("first")
	s.rt.BlockNotifications(s.id, false)
	s.hands("first")

	// One that waits because of the miss.
	s.records(handedEntry, handOverIntro+"first")
	s.say("m1", "first", isTaken, "")
	s.idles()
	s.say("m2", "second", isHeld, aMenu)
	s.rt.BlockNotifications(s.id, true)
	s.hands("")
	s.say("m2", "second", isHeld, isBlocked)
	s.rt.BlockNotifications(s.id, false)
	s.hands("second")
}

func TestTheBlockOutlastsRestarts(t *testing.T) {
	s := newMissSession(t)
	s.idles()
	s.rt.BlockNotifications(s.id, true)
	stop := func() {
		old := s.id
		endCommand(t, s.rt.store, old)
		s.rt.registry.Terminate(old)
		time.Sleep(50 * time.Millisecond)
	}
	stop()

	// No message starts the harness, or opens it.
	launches := s.fake.lastScript
	s.say("m1", "first", isHeld, isBlocked)
	s.turnAtRest("second")
	if s.fake.lastScript != launches {
		t.Fatal("a message started the harness")
	}
	req := adhocStart("one")
	req.InstructionID, req.Instruction = "m1", "first"
	start := func() {
		t.Helper()
		started, err := s.rt.Start(req)
		if err != nil || !started.Launched || started.InstructionState != isHeld || strings.Contains(s.fake.lastScript, "'first'") {
			t.Fatalf("%+v %v %s", started, err, s.fake.lastScript)
		}
		s.terminal(started.CommandID)
		s.blocks(true)
		s.starts()
		s.submitted()
	}
	start()
	s.held(2)
	stop()

	// The daemon comes up again and knows only what is on disk.
	s.rt.mu.Lock()
	clear(s.rt.agents)
	s.rt.mu.Unlock()
	start()
	s.held(1)
	s.rt.BlockNotifications(s.id, false)
	s.submitted("first")
	if stored, ok := s.rt.readMetadata("one"); !ok || stored.NotificationsBlocked {
		t.Fatalf("%+v %v", stored, ok)
	}
}

// turnAtRest is a turn while no harness runs.
func (s *personSession) turnAtRest(text string) {
	s.t.Helper()
	if res, err := s.rt.Turn("one", text); err != nil || !res.Held || res.Restarted {
		s.t.Fatalf("%+v %v", res, err)
	}
}

// What an attempt left in the input line would go out with the person's next Enter.
func TestABlockErasesWhatIsLeftOfAMessage(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	go s.rt.Turn("one", "notice")
	s.shows("notice")
	s.works() // no Enter for it
	s.submitted()
	s.rt.BlockNotifications(s.id, true)
	s.await("an empty line", func() bool { return !s.rt.registry.HasDraft(s.id) })
	s.types("mine\r")
	s.idles()
	s.submitted("mine")
	s.held(1)
	s.rt.BlockNotifications(s.id, false)
	s.submitted("mine", "notice")
}

func TestABlockInTheMiddleOfTyping(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	long := strings.Repeat("a long notice ", 60)
	go s.rt.Turn("one", long)
	s.shows("a long notice")
	s.rt.BlockNotifications(s.id, true)
	s.submitted()
	s.await("an empty line", func() bool { return !s.rt.registry.HasDraft(s.id) })
	s.types("mine\r")
	s.submitted("mine")
	s.held(1)
}

func TestOnlyAnAdhocAgentIsBlocked(t *testing.T) {
	s := newPersonSession(t)
	s.rt.mu.Lock()
	s.rt.agents["one"].adhoc = false
	s.rt.mu.Unlock()
	for _, id := range []string{s.id, "unknown"} {
		s.rt.BlockNotifications(id, true)
		if blocked, ok := s.rt.NotificationsBlocked(id); blocked || ok {
			t.Error(id, blocked, ok)
		}
	}
}
