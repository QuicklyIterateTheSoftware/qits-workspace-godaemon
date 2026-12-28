package workspacemode

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func (s *personSession) name(name string) {
	s.t.Helper()
	if got, err := s.rt.SetSessionName("one", name); err != nil || got != name {
		s.t.Fatalf("%q: %q %v", name, got, err)
	}
}

func (s *personSession) carried() string {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	return s.rt.agents["one"].carriedName
}

func TestANameIsTypedAtTheIdlePromptOnce(t *testing.T) {
	s := newPersonSession(t)
	s.name("one 1/3")
	s.submitted() // no hook yet
	s.starts()
	s.submitted("/rename one 1/3")
	s.name("one 1/3")
	s.submitted("/rename one 1/3")
	// No hook follows a /rename, and the harness is still idle.
	s.name("one 2/3")
	s.submitted("/rename one 1/3", "/rename one 2/3")
	s.turn("notice", false)
	s.submitted("/rename one 1/3", "/rename one 2/3", "notice")
}

func TestTheAgentsOwnNameIsNotTypedAgain(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.name("one")
	s.submitted()
}

func TestOnlyTheNewestNameWaitsAndANoticeGoesFirst(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.name("one 1/3")
	s.name("one 2/3")
	s.turn("notice", true)
	s.name("qits-12 Fix the login")
	s.submitted()
	s.idles()
	s.submitted("notice")
	s.prompts("one", "qits-12 Fix the login")
	s.idles()
	s.submitted("notice")
}

func TestANameWaitsForDraftsAndDialogs(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.types("half")
	s.idles()
	s.name("one 1/3")
	s.submitted()
	s.types(" done\r")
	s.prompts("one", "one 1/3")
	s.asks()
	s.name("one 2/3")
	s.submitted("half done")
	s.types("y\r")
	s.idles()
	s.submitted("half done", "y", "/rename one 2/3")
}

func TestARenameWithoutItsEnterIsReplaced(t *testing.T) {
	left := func(t *testing.T) *personSession {
		s := newPersonSession(t)
		s.starts()
		s.name("one 1/3")
		s.shows("/rename one 1/3")
		s.asks()
		s.submitted()
		return s
	}
	t.Run("by a newer name", func(t *testing.T) {
		s := left(t)
		s.name("one 2/3")
		s.idles()
		s.submitted("/rename one 2/3")
	})
	t.Run("by the name the session has", func(t *testing.T) {
		s := left(t)
		s.name("one")
		s.idles()
		s.submitted("/rename one")
	})
	t.Run("by a notice, whose hook is answered with the name", func(t *testing.T) {
		s := left(t)
		s.turn("notice", true)
		s.idles()
		s.submitted("notice")
		s.prompts("one", "one 1/3")
		s.idles()
		s.submitted("notice")
	})
}

// A name is no message: nothing waits, nothing is unheard, and nothing warns.
func TestANameIsNoMessage(t *testing.T) {
	s := newPersonSession(t)
	s.rt.terminalTurns.timeout = 0
	s.name("one 1/3")
	s.submitted()
	if s.queue() != 0 || strings.Contains(s.log.String(), "no hook from the harness yet") {
		t.Fatalf("%d held: %s", s.queue(), s.log.String())
	}
	s.starts()
	s.submitted("/rename one 1/3")
	s.rt.mu.Lock()
	message := s.rt.agents["one"].message
	s.rt.mu.Unlock()
	if message != nil {
		t.Fatalf("a message: %+v", message)
	}
}

// A message whose Enter may have been lost can still be in the input line.
func TestNoNameIsTypedBehindAnUnheardMessage(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	if said, err := s.rt.Say("one", "m1", "carry on"); err != nil || said.State != apigen.AgentMessageStateTyped.String() {
		t.Fatalf("%+v %v", said, err)
	}
	s.name("one 1/3")
	s.idles()
	s.submitted("carry on")
	s.answers(`{"hook_event_name":"UserPromptSubmit","prompt":"carry on","session_title":"one"}`, "one 1/3")
	s.idles()
	s.submitted("carry on")
	s.name("one 2/3") // the message is taken, so nothing holds it
	s.submitted("carry on", "/rename one 2/3")
}

func TestTheLaunchCarriesTheName(t *testing.T) {
	rt, fake, _ := adhocRuntime(t)
	t.Cleanup(rt.Close)
	req := adhocStart("one")
	req.SessionName = "--qits-12 It's\n\x1b[2J \"new\" \\"
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	const name = `qits-12 It's [2J "new"`
	if !strings.Contains(fake.lastScript, ` --remote-control 'qits-12 It'\''s [2J "new"'`) {
		t.Fatal(fake.lastScript)
	}
	if rt.agents["one"].carriedName != name || rt.renameWaitsLocked(rt.agents["one"]) {
		t.Fatalf("carries %q", rt.agents["one"].carriedName)
	}

	// The daemon came up again, and the session goes on under another name: a resume may keep its own.
	endCommand(t, fake.store, started.CommandID)
	delete(rt.agents, "one")
	covARWriteSessionFile(t, rt, started.Path, *started.SessionID)
	req.SessionName = "one 1/2"
	if again, err := rt.Start(req); err != nil || !again.Resumed {
		t.Fatalf("%+v %v", again, err)
	}
	agent := rt.agents["one"]
	if !strings.Contains(fake.lastScript, "--remote-control 'one 1/2'") || agent.carriedName != name || !rt.renameWaitsLocked(agent) {
		t.Fatalf("carries %q: %s", agent.carriedName, fake.lastScript)
	}
}

func TestAStartOfARunningAgentRenamesIt(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	req := adhocStart("one")
	req.SessionName = "one 1/2"
	if again, err := s.rt.Start(req); err != nil || again.Launched {
		t.Fatalf("%+v %v", again, err)
	}
	s.submitted("/rename one 1/2")
	if s.carried() != "one 1/2" {
		t.Fatal(s.carried())
	}
	if again, err := s.rt.Start(adhocStart("one")); err != nil || again.Launched {
		t.Fatalf("%+v %v", again, err)
	}
	s.submitted("/rename one 1/2") // a start without a name keeps it
}

func TestWhatHasNoNameToSet(t *testing.T) {
	rt, fake, _ := adhocRuntime(t)
	t.Cleanup(rt.Close)
	kimi := adhocStart("kimi")
	kimi.Harness = apigen.AgentTypeKimi
	chat := adhocStart("chat")
	chat.Mode = apigen.AgentLaunchModeChat
	for _, req := range []AgentStartRequest{kimi, chat, adhocStart("ended")} {
		started, err := rt.Start(req)
		if err != nil {
			t.Fatal(err)
		}
		if req.AgentID == "ended" {
			endCommand(t, fake.store, started.CommandID)
		}
		if _, err := rt.SetSessionName(req.AgentID, "x 1/2"); err != nil {
			t.Fatal(err)
		}
		if agent := rt.agents[req.AgentID]; rt.renameWaitsLocked(agent) || agent.person.retrying {
			t.Fatalf("%s: a name waits", req.AgentID)
		}
	}
	work := adhocStart("work")
	work.Adhoc, work.WorkID = false, "qits-1"
	if _, err := rt.Start(work); err != nil {
		t.Fatal(err)
	}

	api := NewWorkspaceAPI(nil)
	api.agents, api.worktrees = rt, rt.worktrees
	for _, tc := range []struct {
		method, agent, body string
		status              int
		answer              string
	}{
		{http.MethodPost, "ended", `{"name":" a\nb "}`, 200, `{"name":"a b"}`},
		{http.MethodPost, "ended", `{"name":" - "}`, 400, "blank"},
		{http.MethodPost, "ended", `{"name":7}`, 400, "name is required"},
		{http.MethodPost, "ended", `{}`, 400, "name is required"},
		{http.MethodPost, "ended", `{`, 400, ""},
		{http.MethodGet, "ended", ``, 405, ""},
		{http.MethodPost, "work", `{"name":"a"}`, 409, "Only the session of an ad-hoc"},
		{http.MethodPost, "nobody", `{"name":"a"}`, 404, ""},
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(tc.method, "/agent-worktrees/"+tc.agent+"/session-name", strings.NewReader(tc.body)))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.answer) {
			t.Errorf("%s %s %s: %d %s", tc.method, tc.agent, tc.body, w.Code, w.Body)
		}
	}
	if req, err := parseStartRequest(membersOf(t, `{"agentId":"a","adhoc":true,"wrapperBranch":"external/a","sessionName":"a 1/2"}`)); err != nil || req.SessionName != "a 1/2" {
		t.Fatalf("%+v %v", req, err)
	}
	if _, err := parseStartRequest(membersOf(t, `{"agentId":"a","adhoc":true,"wrapperBranch":"external/a","sessionName":1}`)); err == nil {
		t.Fatal("a number for a name")
	}
}

// An Antigravity launch carries no name, so also the first one is typed, once a hook tells that the
// session is at its prompt (qits-5312).
func TestAnAntigravitySessionIsNamedByATypedRename(t *testing.T) {
	s := &personSession{t: t}
	s.rt, s.fake, _ = adhocRuntime(t)
	s.hooks = NewHookWebhook(HookWebhookOptions{Send: func(m Message) { s.rt.Tag(m) }, OnHook: s.rt.ObserveHook})
	t.Cleanup(s.hooks.Close)
	t.Cleanup(s.rt.registry.TerminateAll)
	t.Cleanup(s.rt.Close)
	req := adhocStart("one")
	req.Harness, req.SessionName = apigen.AgentTypeAgy, "one 1/3"
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.terminal(started.CommandID)
	if s.carried() != "" {
		t.Fatalf("the launch carried %q", s.carried())
	}
	s.name("one 1/3")
	s.submitted() // the screen may still show a dialog
	s.hook("PreInvocation", `"lastUserInput":"hello"`)
	s.submitted()
	s.hook("Stop", `"fullyIdle":true`)
	s.submitted("/rename one 1/3")
	s.name("one 1/3")
	s.submitted("/rename one 1/3")
	if s.carried() != "one 1/3" {
		t.Fatalf("carried %q", s.carried())
	}
}

// awaitLineFree waits until typeHeld has released HoldInputLine.
func (s *personSession) awaitLineFree() {
	s.t.Helper()
	s.await("input line free", func() bool {
		end, ok := s.rt.registry.HoldInputLine(s.id)
		if ok {
			end()
		}
		return ok
	})
}

func (s *personSession) leftRename() string {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	return s.rt.agents["one"].person.rename.typed
}

// qits-5667: an aborted /rename without an open dialog is erased immediately before HoldInputLine
// ends, so a person's keystrokes can never join it.
func TestAPersonsTextDoesNotJoinAnAbortedRename(t *testing.T) {
	t.Run("turn starts during SubmitPause and person types immediately (UTF-8)", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		s.name("größe 1/3")
		s.shows("/rename größe 1/3")
		s.works()
		s.types("my text\r")
		s.submitted("my text")
		if s.leftRename() != "" {
			t.Fatalf("rename still tracked: %q", s.leftRename())
		}
	})

	t.Run("turn starts during SubmitPause and person types during turn", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		s.name("one 1/3")
		s.shows("/rename one 1/3")
		s.works()
		s.awaitLineFree()
		if s.leftRename() != "" || s.rt.registry.HasDraft(s.id) {
			t.Fatalf("left=%q draft=%v", s.leftRename(), s.rt.registry.HasDraft(s.id))
		}
		s.types("my text\r")
		s.submitted("my text")
	})

	t.Run("turn starts during SubmitPause and person types right after Stop", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		s.name("one 1/3")
		s.shows("/rename one 1/3")
		s.works()
		s.awaitLineFree()
		s.idles()
		s.types("my text\r")
		s.submitted("my text")
	})

	t.Run("newer name arrives before Enter", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		s.name("one 1/3")
		s.shows("/rename one 1/3")
		s.name("one 2/3")
		s.types("my text\r")
		s.submitted("my text")
	})

	t.Run("held turn arrives before Enter", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		s.name("one 1/3")
		s.shows("/rename one 1/3")
		s.turn("notice", true)
		s.types("my text\r")
		s.submitted("my text")
	})
}

// qits-5667: a /rename left behind a dialog is never erased while the dialog is open (including
// while answering it), is untouched by terminal reports, and is erased before the person's first
// non-dialog keystroke after the dialog closes.
func TestADialogLeftRenameIsErasedBeforeThePersonsFirstKey(t *testing.T) {
	newRawSession := func(t *testing.T) *personSession {
		t.Helper()
		s := &personSession{t: t}
		s.rt, s.fake, _ = adhocRuntime(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.hooks = NewHookWebhook(HookWebhookOptions{
			Send:   func(m Message) { s.rt.Tag(m) },
			OnHook: s.rt.ObserveHook,
		})
		t.Cleanup(s.hooks.Close)
		t.Cleanup(s.rt.registry.TerminateAll)
		t.Cleanup(s.rt.Close)
		started, err := s.rt.Start(adhocStart("one"))
		if err != nil {
			t.Fatal(err)
		}
		s.id = started.CommandID
		if _, err := s.rt.registry.Start(commands.CommandSpec{
			ID:     s.id,
			Script: "stty raw -echo; printf READY; exec cat",
		}); err != nil {
			t.Fatal(err)
		}
		s.rt.registry.Attach(s.id, s)
		s.shows("READY")
		return s
	}

	const cmd = "/rename one 1/3"
	bs := strings.Repeat("\x7f", len(cmd))

	for name, tc := range map[string]struct {
		open   func(*personSession)
		answer string
		close  func(*personSession)
		waits  bool
	}{
		"PermissionRequest answered with 1 then PostToolBatch": {
			open:   func(s *personSession) { s.hook("PermissionRequest", `"tool_name":"Bash"`) },
			answer: "1",
			close:  func(s *personSession) { s.hook("PostToolBatch", ``) },
		},
		"Notification answered with y+Enter then Stop": {
			open:   func(s *personSession) { s.asks() },
			answer: "y\r",
			close:  func(s *personSession) { s.idles() },
		},
		"PermissionRequest closed by Esc": {
			open:   func(s *personSession) { s.hook("PermissionRequest", `"tool_name":"Bash"`) },
			answer: "\x1b",
			close:  func(*personSession) {},
			waits:  true,
		},
		"PreToolUse closed by Esc": {
			open:   func(s *personSession) { s.hook("PreToolUse", `"tool_name":"mcp__x__y"`) },
			answer: "\x1b",
			close:  func(*personSession) {},
			waits:  true,
		},
		"Notification closed by Esc": {
			open:   func(s *personSession) { s.asks() },
			answer: "\x1b",
			close:  func(*personSession) {},
			waits:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRawSession(t)
			s.starts()
			s.name("one 1/3")
			s.shows(cmd)
			tc.open(s)
			s.awaitLineFree()
			if s.leftRename() != cmd || !s.rt.registry.HasDraft(s.id) {
				t.Fatalf("left=%q draft=%v", s.leftRename(), s.rt.registry.HasDraft(s.id))
			}
			// Nothing is written into the open dialog, including while answering it.
			s.types(tc.answer)
			s.shows(cmd + tc.answer)
			if strings.Contains(s.screen(), "\x7f") {
				t.Fatalf("erased while dialog was open: %q", s.screen())
			}
			tc.close(s)
			// Terminal reports after the dialog closes do not erase the leftover rename.
			s.types("\x1b[I")
			s.shows(cmd + tc.answer + "\x1b[I")
			if s.leftRename() != cmd {
				t.Fatalf("terminal report erased rename: %q", s.leftRename())
			}
			start := time.Now()
			s.types("my text\r")
			elapsed := time.Since(start)
			if tc.waits && elapsed < codingagents.SubmitPause/2 {
				t.Fatalf("erased too soon after Esc: %v", elapsed)
			}
			want := "READY" + cmd + tc.answer + "\x1b[I" + bs + "my text\r"
			s.await("erased before person text", func() bool { return s.screen() == want })
			if s.leftRename() != "" || s.rt.registry.HasDraft(s.id) {
				t.Fatalf("after erase: left=%q draft=%v", s.leftRename(), s.rt.registry.HasDraft(s.id))
			}
		})
	}

	// End-to-end PTY line test for PermissionRequest, PreToolUse, and Notification closing without dialog keys.
	for name, tc := range map[string]struct {
		open  func(*personSession)
		close func(*personSession)
	}{
		"PermissionRequest then PostToolBatch": {
			open:  func(s *personSession) { s.hook("PermissionRequest", `"tool_name":"Bash"`) },
			close: func(s *personSession) { s.hook("PostToolBatch", ``) },
		},
		"PreToolUse then PostToolBatch": {
			open:  func(s *personSession) { s.hook("PreToolUse", `"tool_name":"mcp__x__y"`) },
			close: func(s *personSession) { s.hook("PostToolBatch", ``) },
		},
		"Notification then Stop": {
			open:  func(s *personSession) { s.asks() },
			close: func(s *personSession) { s.idles() },
		},
	} {
		t.Run("pty "+name, func(t *testing.T) {
			s := newPersonSession(t)
			s.rt.heldTurnRetry = DefaultHeldTurnRetry
			s.starts()
			s.name("one 1/3")
			s.shows(cmd)
			tc.open(s)
			s.awaitLineFree()
			tc.close(s)
			s.types("my text\r")
			s.submitted("my text")
		})
	}
}

// qits-5667: a dropped /goal follows the same erasure rules, both on non-dialog abort and when
// left behind a dialog, while a transferred rename that a held notice did not erase stays tracked.
func TestADroppedGoalIsErasedBeforeThePersonsText(t *testing.T) {
	t.Run("turn starts during /goal before Enter", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		done := make(chan AgentTurnResult, 1)
		go func() {
			res, err := s.rt.SayGoal("one", "g1", "do them")
			if err != nil {
				t.Error(err)
			}
			done <- res
		}()
		s.shows("/goal do them")
		s.works()
		res := <-done
		if !res.Dropped {
			t.Fatalf("expected dropped goal: %+v", res)
		}
		if s.leftRename() != "" || s.rt.registry.HasDraft(s.id) {
			t.Fatalf("left=%q draft=%v", s.leftRename(), s.rt.registry.HasDraft(s.id))
		}
		s.types("my text\r")
		s.submitted("my text")
	})

	t.Run("dialog opens during /goal then closes before retry", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		done := make(chan AgentTurnResult, 1)
		go func() {
			res, err := s.rt.SayGoal("one", "g1", "do them")
			if err != nil {
				t.Error(err)
			}
			done <- res
		}()
		s.shows("/goal do them")
		s.hook("PermissionRequest", `"tool_name":"Bash"`)
		res := <-done
		if !res.Dropped {
			t.Fatalf("expected dropped goal: %+v", res)
		}
		if s.leftRename() != "/goal do them" {
			t.Fatalf("dropped goal not tracked in p.rename: %q", s.leftRename())
		}
		s.hook("PostToolBatch", ``)
		s.types("my text\r")
		s.submitted("my text")
	})

	t.Run("transferred rename stays tracked when held notice aborts without erasing it", func(t *testing.T) {
		s := newPersonSession(t)
		s.rt.heldTurnRetry = DefaultHeldTurnRetry
		s.starts()
		s.name("one 1/3")
		s.shows("/rename one 1/3")
		s.hook("PermissionRequest", `"tool_name":"Bash"`)
		s.awaitLineFree()
		s.hook("PostToolBatch", ``)
		s.idles()

		s.rt.mu.Lock()
		agent := s.rt.agents["one"]
		notice := newHeldTurn("notice")
		agent.person.held = append(agent.person.held, notice)
		s.rt.mu.Unlock()

		// Block IfIdle at p.line after typeHeld transfers p.rename onto notice, then open a dialog so
		// TypePersonTurn aborts without erasing the transferred rename.
		agent.person.line.Lock()
		done := make(chan struct{})
		go func() {
			s.rt.typeHeld(agent)
			close(done)
		}()
		s.await("typeHeld holds input line", func() bool {
			end, ok := s.rt.registry.HoldInputLine(s.id)
			if ok {
				end()
			}
			return !ok
		})
		s.rt.mu.Lock()
		agent.person.dialog = true
		s.rt.mu.Unlock()
		agent.person.line.Unlock()
		<-done

		s.rt.mu.Lock()
		gotRename, gotNotice := agent.person.rename.typed, notice.typed
		agent.person.dialog = false
		s.rt.mu.Unlock()
		if gotRename != "/rename one 1/3" || gotNotice != "" {
			t.Fatalf("after aborted transfer: rename=%q notice=%q", gotRename, gotNotice)
		}
		s.types("my text\r")
		s.submitted("my text")
	})
}
