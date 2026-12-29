package workspacemode

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// The dialogs of a work agent (qits-5186).

const beside = `"background_tasks":[{"id":"a","type":"subagent"}],"session_crons":[]`

func (s *told) held(id, reason string) {
	s.t.Helper()
	s.say(id, "do it", apigen.AgentMessageStateHeld.String(), reason)
}
func (s *told) wantDialog()       { s.t.Helper(); s.held("m1", apigen.AgentTurnResultReasonDialog.String()) }
func (s *told) types(keys string) { s.rt.registry.PersonInput(s.id, []byte(keys)) }

// typed says the message until it is typed.
func (s *told) typed(id string) {
	s.t.Helper()
	s.await("the message is typed", func() bool {
		res, err := s.rt.Say("one", id, "do it")
		if err != nil {
			s.t.Fatal(err)
		}
		return res.State == apigen.AgentMessageStateTyped.String()
	})
}

func (s *told) await(what string, done func() bool) {
	s.t.Helper()
	for range 500 {
		if done() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("never: %s; entered %q", what, s.pty.lines())
}

// halfway waits until text is in the input line without its Enter.
func (s *told) halfway(text string) {
	s.t.Helper()
	s.await(text+" is in the line", func() bool { return s.rt.registry.Left(s.id) == text })
}

func (s *told) rename() {
	s.rt.agents["one"].launch.SetEntityForKey("", "qits-1", codingagents.EntityFacts{Title: "A title"})
}

func (s *told) renamed() bool {
	return slices.ContainsFunc(s.pty.lines(), func(l string) bool {
		return strings.HasPrefix(l, "/rename ") && strings.HasSuffix(l, " qits-1 A title")
	})
}

func TestADialogBeforeItsNotification(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.hook("Stop", beside)
	s.hook("PermissionRequest", `"agent_id":"a","tool_name":"Bash"`)
	s.wantDialog()
}

func TestATurnBesideADialog(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.hook("Stop", beside)
	s.hook("Notification", `"notification_type":"permission_prompt"`)
	s.prompt("<task-notification>")
	s.hook("Stop", beside)
	s.wantDialog()
}

func TestATurnWithoutAnIDAndADialog(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.hook("Notification", `"notification_type":"permission_prompt"`)
	said, err := s.rt.Turn("one", "do it")
	var refused *AgentWorktreeError
	if !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable || said.Delivered || s.pty.launches != 1 {
		t.Fatalf("%+v %v after %d launches", said, err, s.pty.launches)
	}
	s.entered("")
}

func TestWhatEndsADialog(t *testing.T) {
	const main, sub = `"tool_name":"AskUserQuestion"`, `"agent_id":"a","tool_name":"Bash"`
	keys := func(frames ...string) func(*told) {
		return func(s *told) {
			for _, f := range frames {
				s.types(f)
			}
		}
	}
	hook := func(event, body string) func(*told) { return func(s *told) { s.hook(event, body) } }
	for name, tc := range map[string]struct {
		event, asks string
		do          func(*told)
		holds       string // "" when the message is typed then
	}{
		"Esc":              {"PermissionRequest", main, keys("\x1b"), ""},
		"Down, Esc":        {"PermissionRequest", main, keys("\x1b[B", "\x1b"), ""},
		"Esc in CSI-u":     {"PermissionRequest", main, keys("\x1b[B", "\x1b[27u"), ""},
		"Esc in a call":    {"PreToolUse", main, keys("\x1b"), ""},
		"Esc, notified":    {"Notification", `"notification_type":"permission_prompt"`, keys("\x1b[B", "\x1b"), ""},
		"text, Esc":        {"PermissionRequest", main, keys("n", "o", "\x1b"), "DRAFT"},
		"an arrow":         {"PermissionRequest", main, keys("\x1b[B"), "DIALOG"},
		"Interrupt":        {"PermissionRequest", main, func(s *told) { s.rt.Interrupt("one") }, ""},
		"answered":         {"PermissionRequest", main, func(s *told) { keys("\x1b[B", "\x1b[B")(s); s.hook("PostToolBatch", ``) }, ""},
		"Up after it":      {"PermissionRequest", main, func(s *told) { keys("\x1b", "\x1b[B")(s); time.Sleep(400 * time.Millisecond) }, "DRAFT"},
		"its turn ends":    {"PermissionRequest", main, hook("Stop", beside), ""},
		"the next prompt":  {"PermissionRequest", main, hook("UserPromptSubmit", `"prompt":"x"`), "DIALOG"},
		"a subagent's":     {"PermissionRequest", sub, hook("PostToolBatch", `"agent_id":"a"`), ""},
		"another's":        {"PermissionRequest", sub, hook("PostToolBatch", ``), "DIALOG"},
		"Esc beside it":    {"PermissionRequest", sub, keys("\x1b"), "DIALOG"},
		"Interrupt beside": {"PermissionRequest", sub, func(s *told) { s.rt.Interrupt("one") }, "DIALOG"},
		"no subagent left": {"PermissionRequest", sub, (*told).stop, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTold(t)
			s.prompt("other work")
			s.hook(tc.event, tc.asks)
			s.held("m1", map[bool]string{true: "WORKING", false: "DIALOG"}[tc.event == "PreToolUse"])
			tc.do(s)
			if tc.holds == "" {
				s.typed("m1")
				s.entered("do it")
				return
			}
			s.await(tc.holds, func() bool { res, _ := s.rt.Say("one", "m1", "do it"); return res.Reason == tc.holds })
			time.Sleep(400 * time.Millisecond) // longer than the pause after an Esc
			s.held("m1", tc.holds)
		})
	}
}

// Kimi and Antigravity tell of a dialog by its Notification only.
func TestAnotherHarnessEndsItsDialogWithTheTurn(t *testing.T) {
	for _, event := range []string{"Stop", "StopFailure", "UserPromptSubmit", "PreInvocation"} {
		s := newTold(t)
		cmd, _ := s.rt.store.Find(s.id)
		cmd.AgentType = apigen.AgentTypeKimi.String()
		s.rt.store.Put(cmd)
		s.prompt("other work")
		s.hook("Notification", `"notification_type":"permission_prompt"`)
		s.wantDialog()
		s.hook(event, ``)
		if res, err := s.rt.Say("one", "m1", "do it"); err != nil || !res.Delivered {
			t.Fatalf("%s: %+v %v", event, res, err)
		}
	}
}

func TestADialogBetweenAMessageAndItsEnter(t *testing.T) {
	for name, tc := range map[string]struct {
		then func(*told)
		want []string
	}{
		"answered":           {func(*told) {}, []string{"do it"}},
		"a rename was first": {func(s *told) { s.rt.commands.SendKeystrokesUnlessDraft(s.id, "/rename x") }, []string{"/rename x", "do it"}},
		"the person sent it": {func(s *told) { s.types("!\r"); s.prompt("do it!") }, []string{"do it!"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTold(t)
			s.prompt("other work")
			said := make(chan AgentTurnResult, 1)
			go func() { res, _ := s.rt.Say("one", "m1", "do it"); said <- res }()
			s.halfway("do it")
			s.hook("PermissionRequest", `"agent_id":"a"`)
			if res := <-said; res.State != "HELD" || res.Reason != "DIALOG" || s.rt.registry.HasDraft(s.id) {
				t.Fatalf("%+v, draft %v", res, s.rt.registry.HasDraft(s.id))
			}
			s.entered("")
			s.hook("PostToolBatch", `"agent_id":"a"`)
			tc.then(s)
			if res, err := s.rt.Say("one", "m1", "do it"); err != nil || !res.Delivered {
				t.Fatalf("%+v %v", res, err)
			}
			s.entered(tc.want...)
		})
	}
}

func TestTheLoneEnterIsNotPressedIntoADialog(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.typed("m1")
	s.hook("Stop", beside)
	s.rt.messagePatience = time.Millisecond
	time.Sleep(10 * time.Millisecond)
	s.hook("PermissionRequest", `"agent_id":"a"`)
	s.typed("m1")
	s.entered("do it")
	s.hook("PostToolBatch", `"agent_id":"a"`)

	// It opens while the call already waits to press.
	go s.rt.Say("one", "m1", "do it")
	s.await("the line is taken", func() bool {
		end, free := s.rt.registry.BeginTyping(s.id)
		if free {
			end()
		}
		return !free
	})
	s.hook("PermissionRequest", `"agent_id":"a"`)
	time.Sleep(2 * codingagents.SubmitPause)
	s.entered("do it")
	s.hook("PostToolBatch", `"agent_id":"a"`)
	s.rt.messagePatience = time.Hour
	s.rt.agents["one"].message.typedAt = time.Now().Add(-3 * time.Hour)
	s.rt.agents["one"].hooks[s.id].idleSince = time.Now().Add(-2 * time.Hour)
	s.typed("m1")
	s.entered("do it", "")
}

func TestARenameWaitsForTheDialog(t *testing.T) {
	for name, tc := range map[string]struct {
		asks string
		end  func(*told)
	}{
		"PostToolBatch": {`"agent_id":"a"`, func(s *told) { s.hook("PostToolBatch", `"agent_id":"a"`) }},
		"SubagentStop":  {`"agent_id":"a"`, func(s *told) { s.hook("SubagentStop", `"agent_id":"a"`) }},
		"Esc":           {``, func(s *told) { s.types("\x1b") }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTold(t)
			s.prompt("other work")
			if tc.asks != "" {
				s.hook("Stop", beside)
			}
			s.hook("PermissionRequest", tc.asks)
			s.hook("Notification", `"notification_type":"permission_prompt"`)
			s.rename()
			s.entered("")
			tc.end(s)
			s.await("the rename", s.renamed)
			if len(s.pty.lines()) != 1 {
				t.Fatalf("entered %q", s.pty.lines())
			}
		})
	}
}

// A start of a running agent renames it under the lock that the hooks need.
func TestAStartRenamesARunningAgent(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.rename()
	s.stop()
	s.await("the first name", s.renamed)
	done := make(chan error, 1)
	go func() {
		_, err := s.rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", EntityID: "qits-1", WrapperBranch: "ticket/qits-1",
			Mode: apigen.AgentLaunchModeInteractive, Entity: &codingagents.EntityFacts{Title: "Another"}})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start hangs")
	}
	s.await("the rename", func() bool { lines := s.pty.lines(); return len(lines) == 2 && strings.HasSuffix(lines[1], " Another") })
}

func TestAHeldFirstTurnOutlivesADialog(t *testing.T) {
	s := newTold(t)
	gate := NewTerminalTurnGate(s.pty.SendKeystrokes, time.Hour, nil)
	defer gate.Close()
	gate.retry = 20 * time.Millisecond
	s.hook("PermissionRequest", ``)
	if gate.Type(s.id, "first") != commands.GuardedInputWritten {
		t.Fatal("not accepted")
	}
	gate.Started(s.id)
	time.Sleep(100 * time.Millisecond)
	s.entered("")
	s.hook("PostToolBatch", ``)
	s.entered("first")
}

func TestAWorkingAgentGetsAMessage(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.hook("Stop", `"background_tasks":[{"type":"workflow"}],"session_crons":[]`)
	s.typed("m1")
	s.prompt("other work")
	s.typed("m2")
	s.hook("PreToolUse", `"tool_name":"mcp__x__y"`)
	s.held("m3", apigen.AgentTurnResultReasonWorking.String())
	s.hook("PostToolBatch", ``)
	s.typed("m3")
	s.entered("do it", "do it", "do it")
}

// Claude Code denies instead of asking, so no hook tells of a question (qits-5903).
func TestAWorkAgentReportsItsDialogs(t *testing.T) {
	if s := newTold(t); strings.Contains(s.pty.script, `"PermissionRequest"`) || !strings.Contains(s.pty.script, `"PostToolBatch"`) || !strings.Contains(s.pty.script, `"matcher":"Bash"`) {
		t.Fatal(s.pty.script)
	}
}
