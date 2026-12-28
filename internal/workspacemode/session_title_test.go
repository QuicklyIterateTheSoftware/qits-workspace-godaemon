package workspacemode

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// prompts sends the hook of a new prompt from a session that is called title, and wants the answer to give
// it the name want, or to be empty.
func (s *personSession) prompts(title, want string) {
	s.t.Helper()
	s.answers(`{"hook_event_name":"UserPromptSubmit","prompt":"x"`+titleField(title)+`}`, want)
}

func titleField(title string) string {
	if title == "" {
		return ""
	}
	raw, _ := json.Marshal(title)
	return `,"session_title":` + string(raw)
}

func (s *personSession) answers(hook, want string) {
	s.t.Helper()
	raw := s.hooks.HandleRaw(s.id, []byte(hook))
	if want == "" {
		if len(raw) != 0 {
			s.t.Fatalf("%s: answered %s, want nothing", hook, raw)
		}
		return
	}
	// The whole answer: a field more could block the prompt or add to it.
	var got map[string]map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		s.t.Fatalf("%s: answered %q: %v", hook, raw, err)
	}
	out := got["hookSpecificOutput"]
	if len(got) != 1 || len(out) != 2 || out["hookEventName"] != "UserPromptSubmit" || out["sessionTitle"] != want {
		s.t.Fatalf("%s: answered %s, want the name %q", hook, raw, want)
	}
}

// A message that the session never took holds every typed name back (qits-5632).
func TestAPromptIsAnsweredWithTheNameBehindAnUnheardMessage(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	if said, err := s.rt.Say("one", "m1", "carry on"); err != nil || said.State != apigen.AgentMessageStateTyped.String() {
		t.Fatalf("%+v %v", said, err)
	}
	s.idles()
	s.name("one 1/3")
	s.submitted("carry on")
	s.prompts("one", "one 1/3")
	s.name("one 2/3") // in the same turn
	s.prompts("one 1/3", "one 2/3")
	s.prompts("one 2/3", "")
	s.idles()
	s.submitted("carry on")
	s.rt.mu.Lock()
	unheard := s.rt.agents["one"].unheardLocked()
	s.rt.mu.Unlock()
	if !unheard {
		t.Fatal("the message counts as taken")
	}
}

// As when a shell in the background ends: Claude Code starts the turn, beside the person's draft.
func TestATurnThatTheHarnessStartsSetsTheNameAndLeavesTheDraft(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.types("half")
	s.name("one 1/3")
	s.submitted()
	s.answers(`{"hook_event_name":"UserPromptSubmit","prompt":"<task-notification>done</task-notification>","session_title":"one"}`, "one 1/3")
	s.idles()
	s.submitted()
	if s.carried() != "one 1/3" {
		t.Fatal(s.carried())
	}
	s.types(" done\r")
	s.submitted("half done")
}

func TestANameGivenByTheHookIsNotTyped(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.name("one 1/3")
	s.prompts("one", "one 1/3")
	s.idles()
	s.submitted()
	s.name("one 1/3") // the host says it again
	s.prompts("one 1/3", "")
	s.idles()
	s.name("one 2/3") // no turn starts
	s.submitted("/rename one 2/3")
	s.prompts("one 2/3", "")
}

func TestANameWhoseAnswerWasLostIsGivenAgain(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.name("one 1/3")
	s.prompts("one", "one 1/3")
	s.prompts("one", "one 1/3")
	s.idles()
	s.submitted()
	s.prompts("one 1/3", "")
	s.idles()
	s.submitted()

	// The name changed back since: the session is still called so.
	s.name("one 2/3")
	s.prompts("one 1/3", "one 2/3")
	s.name("one 1/3")
	s.prompts("one 1/3", "")
	s.idles()
	s.submitted()
}

// A Claude Code that does not know the field, or does not tell its title, gets the name typed.
func TestASessionThatTakesNoTitleGetsItsNameTyped(t *testing.T) {
	for title, shown := range map[string]string{"it tells no title": "", "it tells one": "one"} {
		t.Run(title, func(t *testing.T) {
			s := newPersonSession(t)
			s.starts()
			s.works()
			s.name("one 1/3")
			s.prompts(shown, "one 1/3")
			s.prompts(shown, "one 1/3")
			s.prompts(shown, "one 1/3")
			s.submitted()
			s.idles()
			s.submitted("/rename one 1/3")
			if shown != "" {
				return
			}
			s.prompts("", "") // it has the name now
			s.idles()
			s.submitted("/rename one 1/3")
			s.works()
			s.name("one 2/3")
			s.prompts("", "one 2/3") // one that is known not to tell waits no longer for the typed name
			s.idles()
			s.submitted("/rename one 1/3", "/rename one 2/3")
		})
	}
}

func TestThePersonsOwnNameStaysUntilTheNextOne(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.name("one 1/3")
	s.prompts("one", "one 1/3")
	s.prompts("my own", "") // renamed right after the answer
	s.idles()
	s.submitted()
	s.prompts("my own", "")
	s.name("one 1/3") // said again
	s.prompts("my own", "")
	s.name("one 2/3")
	s.prompts("my own", "one 2/3")
	s.prompts("one 2/3", "")
	s.idles()
	s.submitted()
}

func TestWhatIsLeftOfARenameIsErasedAlsoAfterAnAnswer(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.name("one 1/3")
	s.shows("/rename one 1/3")
	s.asks() // no Enter
	s.submitted()
	s.prompts("one", "one 1/3")
	s.prompts("one 1/3", "")
	s.idles()
	s.submitted("/rename one 1/3")
}

func TestATitleWithOddCharactersIsAValidAnswer(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	title := "one"
	for _, said := range []string{`qits-12 "It's" <b> & \n 🟨 }`, "a\u2028\u202eb", "a\xff\x1b[2J\r\nb"} {
		name, err := s.rt.SetSessionName("one", said)
		if err != nil {
			t.Fatal(err)
		}
		name = strings.ToValidUTF8(name, "\uFFFD")
		s.prompts(title, name)
		title = name
	}
}

// The daemon starts again: the session carries what it was answered.
func TestAnAnsweredNameIsWrittenDown(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.name("one 1/3")
	s.prompts("one", "one 1/3")
	if stored, ok := s.rt.readMetadata("one"); !ok || stored.SessionName != "one 1/3" {
		t.Fatalf("%+v", stored)
	}
}

func TestOnlyAPromptOfTheMainConversationIsAnswered(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.name("one 1/3")
	for _, hook := range []string{
		`"PreToolUse"`, `"PostToolBatch"`, `"PermissionRequest"`, `"Notification","notification_type":"idle_prompt"`,
		`"SessionStart","source":"compact"`, `"UserPromptSubmit","agent_id":"sub"`, `"Nonsense"`,
	} {
		s.answers(`{"hook_event_name":`+hook+`,"session_title":"one"}`, "")
	}
	if raw := s.hooks.HandleRaw("another", []byte(`{"hook_event_name":"UserPromptSubmit"}`)); len(raw) != 0 {
		t.Fatalf("another command: %s", raw)
	}
	s.prompts("one", "one 1/3")
}

func TestOtherSessionsGetNoTitle(t *testing.T) {
	for name, change := range map[string]func(*AgentStartRequest){
		"antigravity": func(r *AgentStartRequest) { r.Harness = apigen.AgentTypeAgy },
		"kimi":        func(r *AgentStartRequest) { r.Harness = apigen.AgentTypeKimi },
		"chat":        func(r *AgentStartRequest) { r.Mode = apigen.AgentLaunchModeChat },
		"worker":      func(r *AgentStartRequest) { r.Adhoc, r.Standing = false, true },
	} {
		t.Run(name, func(t *testing.T) {
			rt, _, _ := adhocRuntime(t)
			t.Cleanup(rt.Close)
			hooks := NewHookWebhook(HookWebhookOptions{Send: func(m Message) { rt.Tag(m) }, OnHook: rt.ObserveHook})
			t.Cleanup(hooks.Close)
			req := adhocStart("one")
			change(&req)
			started, err := rt.Start(req)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rt.SetSessionName("one", "x 1/2"); err != nil {
				t.Fatal(err)
			}
			for _, hook := range []string{`{"hook_event_name":"UserPromptSubmit"}`, `{"hookEventName":"PreInvocation","conversationId":"c"}`} {
				if raw := hooks.HandleRaw(started.CommandID, []byte(hook)); len(raw) != 0 {
					t.Errorf("%s: %s", hook, raw)
				}
			}
		})
	}
}
