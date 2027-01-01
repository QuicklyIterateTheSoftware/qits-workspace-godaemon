package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// personSession is an ad-hoc agent whose terminal is a real PTY. Its program prints GOT[line] for
// each line that gets an Enter; the PTY handles Backspace as a prompt does.
type personSession struct {
	t     *testing.T
	rt    *AgentRuntime
	fake  *covARFakeAgentCommands
	hooks *HookWebhook
	id    string
	log   syncBuffer

	mu  sync.Mutex
	out strings.Builder
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func (s *personSession) Write(data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.WriteString(data)
}
func (s *personSession) IsOpen() bool { return true }

func (s *personSession) screen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

func newPersonSession(t *testing.T) *personSession {
	t.Helper()
	s := &personSession{t: t}
	s.rt, s.fake, _ = adhocRuntime(t)
	s.rt.logger = slog.New(slog.NewTextHandler(&s.log, nil))
	s.hooks = NewHookWebhook(HookWebhookOptions{
		Send:                 func(m Message) { s.rt.Tag(m) },
		OnHook:               s.rt.ObserveHook,
		BackgroundShellGrace: 200 * time.Millisecond,
	})
	t.Cleanup(s.hooks.Close)
	t.Cleanup(s.rt.registry.TerminateAll)
	t.Cleanup(s.rt.Close)
	started, err := s.rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	s.terminal(started.CommandID)
	return s
}

// terminal gives the launched command its PTY.
func (s *personSession) terminal(id string) {
	s.t.Helper()
	s.id = id
	if _, err := s.rt.registry.Start(commands.CommandSpec{ID: id, Script: `stty iutf8; echo READY-` + id + `; while IFS= read -r l; do echo "GOT[$l]"; done`}); err != nil {
		s.t.Fatal(err)
	}
	s.rt.registry.Attach(id, s)
	s.shows("READY-" + id)
}

func (s *personSession) hook(event, body string) {
	s.t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte("{"+body+"}"), &raw); err != nil {
		s.t.Fatal(err)
	}
	s.hooks.Handle(event, raw, s.id)
}

func (s *personSession) starts() { s.t.Helper(); s.hook("SessionStart", `"source":"startup"`) }
func (s *personSession) works()  { s.t.Helper(); s.hook("UserPromptSubmit", `"prompt":"x"`) }
func (s *personSession) idles() {
	s.t.Helper()
	s.hook("Stop", `"background_tasks":[],"session_crons":[]`)
}
func (s *personSession) asks() {
	s.t.Helper()
	s.hook("Notification", `"notification_type":"permission_prompt"`)
}
func (s *personSession) types(keys string) { s.rt.registry.PersonInput(s.id, []byte(keys)) }

func (s *personSession) turn(text string, held bool) {
	s.t.Helper()
	said, err := s.rt.Turn("one", text)
	if err != nil || !said.Delivered || said.Restarted || said.Held != held || said.Kind != "TERMINAL" {
		s.t.Fatalf("%s: %+v %v", text, said, err)
	}
}

func (s *personSession) await(what string, done func() bool) {
	s.t.Helper()
	for range 500 {
		if done() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("%s: never; screen %q", what, s.screen())
}

func (s *personSession) shows(text string) {
	s.t.Helper()
	s.await(text, func() bool { return strings.Contains(s.screen(), text) })
}

// submitted waits for the lines, and then a while for one too many.
func (s *personSession) submitted(lines ...string) {
	s.t.Helper()
	want := strings.Join(lines, "|")
	got := func() string {
		var out []string
		for _, part := range strings.Split(s.screen(), "GOT[")[1:] {
			line, _, _ := strings.Cut(part, "]")
			out = append(out, line)
		}
		return strings.Join(out, "|")
	}
	s.await(want, func() bool { return got() == want })
	time.Sleep(450 * time.Millisecond) // longer than one turn takes
	if got() != want {
		s.t.Fatalf("submitted %q, want %q", got(), want)
	}
}

func (s *personSession) queue() int {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	return len(s.rt.agents["one"].person.held)
}

func TestHeldTurnsAreTypedOneByOneAsTheHarnessIdles(t *testing.T) {
	s := newPersonSession(t)
	s.turn("one", true) // it starts
	s.turn("two", true)
	s.submitted()
	s.starts()
	s.submitted("one") // busy from its Enter on, before any hook says so
	s.works()
	s.submitted("one")
	s.idles()
	s.submitted("one", "two")
	s.works()
	s.idles()
	s.turn("at the prompt", false)
	s.turn("right behind", true)
	s.submitted("one", "two", "at the prompt")
}

func TestADialogDuringTheFirstTurnHoldsTheSecond(t *testing.T) {
	s := newPersonSession(t)
	s.turn("one", true)
	s.turn("two", true)
	s.starts()
	s.submitted("one")
	s.works()
	s.asks()
	s.submitted("one")
	s.types("y\r")
	s.submitted("one", "y")
	s.idles()
	s.submitted("one", "y", "two")
}

func TestADialogBetweenTextAndEnterStopsTheEnter(t *testing.T) {
	for name, tc := range map[string]struct {
		then func(*personSession)
		want []string
	}{
		"nobody types: the text is submitted as it is": {
			func(s *personSession) { s.idles() }, []string{"notice"},
		},
		"the person answered: the text is replaced": {
			// The dialog takes the answer, so for the PTY nothing but the count of keys changes.
			func(s *personSession) {
				s.rt.registry.PersonInput(s.id, []byte("\x7f\x7f\r"))
				s.idles()
			}, []string{"noti", "notice"},
		},
		"the person sent it": {
			func(s *personSession) {
				s.types("!\r")
				s.hook("UserPromptSubmit", `"prompt":"notice!"`)
				s.idles()
			}, []string{"notice!"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPersonSession(t)
			s.starts()
			go s.rt.Turn("one", "notice")
			s.shows("notice")
			s.asks()
			s.submitted()
			if s.queue() != 1 || !s.rt.registry.HasDraft(s.id) {
				t.Fatal("the turn is lost, or its text is not marked as a draft")
			}
			tc.then(s)
			s.submitted(tc.want...)
			if s.queue() != 0 {
				t.Fatal("the turn is still held")
			}
		})
	}
}

func TestLeftTextIsErasedWhenThePersonMayHaveChangedIt(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	go s.rt.Turn("one", "größe")
	s.shows("größe")
	s.works()
	s.submitted()
	// As if a dialog took the person's Enter: one more key, no draft, and the text is still there.
	s.rt.mu.Lock()
	s.rt.agents["one"].person.held[0].keys--
	s.rt.mu.Unlock()
	s.rt.registry.MarkDraft(s.id, false)
	s.idles()
	s.submitted("größe")
}

func TestNoHookNoTurn(t *testing.T) {
	s := newPersonSession(t)
	s.rt.terminalTurns.timeout = 20 * time.Millisecond
	s.turn("one", true)
	s.submitted()
	if got := strings.Count(s.log.String(), "no hook from the harness yet"); got != 1 {
		t.Fatalf("%d warnings: %s", got, s.log.String())
	}
	s.starts()
	s.submitted("one")
}

func TestWhatDoesNotCountAsIdle(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.turn("one", true)
	s.hook("SessionStart", `"source":"compact"`)
	s.hook("Notification", `"notification_type":"idle_prompt"`)
	for _, unknown := range []string{``, `"background_tasks":[]`, `"session_crons":[]`, `"background_tasks":"x","session_crons":[]`} {
		s.works()
		s.hook("Stop", unknown)
		s.rt.typeHeld(s.rt.agents["one"])
		s.submitted()
	}
	s.hook("Stop", `"background_tasks":[{"type":"agent"}],"session_crons":[]`)
	s.submitted()
	s.idles()
	s.submitted("one")

	s.works()
	s.idles()
	s.types("/model\r") // opens a menu, and no hook tells
	s.turn("two", true)
	s.hooks.ReportCurrent() // the replayed Stop is no news
	s.submitted("one", "/model")
	s.works()
	s.hook("Stop", `"background_tasks":[{"type":"shell"}],"session_crons":[]`)
	s.submitted("one", "/model", "two") // once the shell's grace is over
}

// A turn left in the prompt that the person then edits is theirs: only their Enter sends it.
func TestAnEditedLeftTurnIsNeverSentForThePerson(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	go s.rt.Turn("one", "first notice")
	s.shows("first notice")
	s.works() // no Enter for it
	s.submitted()
	s.types(" and mine")
	s.idles()
	agent := s.rt.agents["one"]
	for range 3 { // each try used to take the line as unchanged one try later
		s.rt.typeHeld(agent)
	}
	s.submitted()
	if s.queue() != 1 {
		t.Fatalf("%d held", s.queue())
	}
}

func TestAnUnsentDraftHoldsATurn(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.types("half")
	s.idles()
	s.turn("one", true)
	s.submitted()
	s.types(" done\r")
	s.works()
	s.idles()
	s.submitted("half done", "one")
}

// qprgs-rr-142 (qits-4979): text that the person typed and erased again at the idle prompt held
// every later notice.
func TestErasedTextHoldsNoTurn(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.idles()
	s.types("hm")
	s.turn("one", true)
	s.types("\x7f\x7f")
	s.submitted("one")
	s.works()
	s.idles()
	s.types("\x1b[A") // an older prompt may be in the line now
	s.turn("two", true)
	s.types("\x7f")
	s.submitted("one")
}

func TestHeldTurnsGoToTheNextSession(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	go s.rt.Turn("one", "first")
	s.shows("first")
	s.asks() // leaves "first" in this session's input line
	s.submitted()
	s.turn("second", true)
	old := s.id
	endCommand(t, s.rt.store, old)
	s.rt.registry.Terminate(old)
	time.Sleep(50 * time.Millisecond) // the retry ends with the harness

	s.fake.launchErr = errors.New("no")
	if _, err := s.rt.Turn("one", "third"); err == nil {
		t.Fatal("no error")
	}
	s.fake.launchErr = nil
	said, err := s.rt.Turn("one", "third")
	if err != nil || !said.Restarted || !said.Held {
		t.Fatalf("%+v %v", said, err)
	}
	if !strings.Contains(s.fake.lastScript, "'first'") {
		t.Fatalf("the oldest turn opens the session: %s", s.fake.lastScript)
	}
	s.terminal(said.CommandID)
	s.starts() // the first turn is about to begin
	s.submitted()
	s.works()
	s.idles()
	s.submitted("second")
	s.works()

	s.rt.Close()
	s.idles()
	s.submitted("second")
}

func TestAnAdhocAgentAlwaysHasActivityHooks(t *testing.T) {
	rt, fake, _ := adhocRuntime(t)
	if _, err := rt.Start(adhocStart("one")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fake.lastScript, "UserPromptSubmit") {
		t.Fatal(fake.lastScript)
	}
	// The person goes on with it elsewhere, under its own name (qits-4980).
	if !strings.Contains(fake.lastScript, "--remote-control 'one'") {
		t.Fatal(fake.lastScript)
	}
}

// qits-5324: an Esc too many at the empty prompt held every message, and nobody saw it before one came.
func TestAPersonFreesThePrompt(t *testing.T) {
	s := newPersonSession(t)
	blocked := func(want string) {
		t.Helper()
		if got := s.rt.PromptBlock(s.id); got != want {
			t.Fatalf("blocked by %q, want %q", got, want)
		}
	}
	s.starts()
	s.works()
	s.idles()
	blocked("")
	for _, key := range []string{"\x1b", "\x1b[A", "\x0c", "\t"} {
		s.types(key)
		blocked("DRAFT")
		s.rt.FreePrompt(s.id)
		blocked("")
	}
	s.types("a \x7f\x7f\x1b")
	s.turn("one", true)
	s.submitted()
	s.rt.FreePrompt(s.id)
	s.await("one", func() bool { return s.queue() == 0 })

	// It is no answer to a dialog.
	s.works()
	s.idles()
	s.types("\x1b")
	s.asks()
	s.turn("two", true)
	s.rt.FreePrompt(s.id)
	time.Sleep(300 * time.Millisecond)
	if s.queue() != 1 {
		t.Error("typed into a dialog")
	}
	if s.rt.PromptBlock("unknown") != "" {
		t.Error("an unknown command is blocked")
	}
	s.rt.FreePrompt("unknown")
}

func TestAMenuBlocksThePrompt(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.idles()
	s.types("\x1b")
	s.rt.registry.MarkDraft(s.id, false)
	if got := s.rt.PromptBlock(s.id); got != "MENU" {
		t.Fatalf("blocked by %q", got)
	}
	s.rt.FreePrompt(s.id)
	if got := s.rt.PromptBlock(s.id); got != "" {
		t.Errorf("blocked by %q", got)
	}
}

// qits-5436 / qits-6146: the CLI's message box distinguishes startup state from open dialogs.
func TestADialogIsTold(t *testing.T) {
	s := newPersonSession(t)
	check := func(when string, wantStarting, wantDialog bool) {
		t.Helper()
		if got := s.rt.Starting(s.id); got != wantStarting {
			t.Fatalf("%s: starting=%v, want %v", when, got, wantStarting)
		}
		if got := s.rt.DialogOpen(s.id); got != wantDialog {
			t.Fatalf("%s: dialog=%v, want %v", when, got, wantDialog)
		}
	}
	check("before the first hook", true, false)
	if s.rt.UnlessDialog(s.id, func() { t.Error("wrote while starting") }) {
		t.Fatal("UnlessDialog allowed write before first hook")
	}
	s.starts()
	check("at the start", false, false)
	s.works()
	check("in a turn", false, false)
	s.asks()
	check("asked", false, true)
	s.types("\x1b")
	check("after an Esc", false, false)
	if s.rt.DialogOpen("unknown") || s.rt.Starting("unknown") {
		t.Error("an unknown command has a dialog or is starting")
	}
}
