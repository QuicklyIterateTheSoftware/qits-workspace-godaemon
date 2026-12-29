package workspacemode

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

const nothingLeft = `"background_tasks":[],"session_crons":[]`

// resting is a work agent whose first turn has ended.
func resting(t *testing.T) *told {
	t.Helper()
	s := newTold(t)
	s.rt.restSettle = time.Millisecond
	s.prompt("work")
	s.stop()
	time.Sleep(5 * time.Millisecond)
	return s
}

func (s *told) session() string {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	return s.rt.agents["one"].sessionID
}

func (s *told) running() bool {
	cmd, ok := s.rt.store.Find(s.id)
	return ok && cmd.IsRunning()
}

func (s *told) waitsFor(reason string) {
	s.t.Helper()
	yielded, waits, err := s.rt.YieldIdle("one", s.session())
	if err != nil || yielded || waits.String() != reason || !s.running() || s.rt.StoppedByDaemon(s.id) {
		s.t.Fatalf("yielded %v, %q, %v, running %v; want %s", yielded, waits, err, s.running(), reason)
	}
}

func (s *told) yields() {
	s.t.Helper()
	yielded, waits, err := s.rt.YieldIdle("one", s.session())
	if err != nil || !yielded || !waits.IsZero() || s.running() {
		s.t.Fatalf("yielded %v, %q, %v, running %v", yielded, waits, err, s.running())
	}
}

func TestAHarnessAtRestIsStopped(t *testing.T) {
	s := resting(t)
	s.yields()
	if yielded, waits, err := s.rt.YieldIdle("one", s.session()); yielded || !waits.IsZero() || err != nil {
		t.Fatalf("a second call: %v %q %v", yielded, waits, err)
	}
	if owner := s.rt.ExitOwner(s.id); owner == nil || owner.StoppedBy != "yield" {
		t.Fatalf("owner %+v", owner)
	}
}

func TestWhatIsNotAtRest(t *testing.T) {
	hook := func(event, body string) func(*told) { return func(s *told) { s.hook(event, body) } }
	keys := func(frames ...string) func(*told) {
		return func(s *told) {
			for _, f := range frames {
				s.types(f)
			}
		}
	}
	stop := func(lists string) func(*told) {
		return func(s *told) { s.prompt("more"); s.hook("Stop", lists) }
	}
	for name, tc := range map[string]struct {
		do    func(*told)
		waits string // "" when it is stopped
	}{
		"a turn":              {hook("UserPromptSubmit", `"prompt":"x"`), "WORKING"},
		"a shell":             {stop(`"background_tasks":[{"type":"shell"}],"session_crons":[]`), "BACKGROUND_WORK"},
		"a subagent":          {stop(beside), "BACKGROUND_WORK"},
		"a monitor":           {stop(`"background_tasks":[{"type":"monitor"}],"session_crons":[]`), "BACKGROUND_WORK"},
		"a schedule":          {stop(`"background_tasks":[],"session_crons":[{"id":"c"}]`), "BACKGROUND_WORK"},
		"no lists":            {stop(``), "BACKGROUND_WORK"},
		"one list":            {stop(`"background_tasks":[]`), "BACKGROUND_WORK"},
		"an API error":        {func(s *told) { s.prompt("more"); s.hook("StopFailure", ``) }, "BACKGROUND_WORK"},
		"a cleared session":   {func(s *told) { stop(beside)(s); s.hook("SessionStart", `"source":"clear"`) }, "BACKGROUND_WORK"},
		"the work has ended":  {func(s *told) { stop(beside)(s); stop(nothingLeft)(s) }, ""},
		"a dialog":            {hook("Notification", `"notification_type":"permission_prompt"`), "DIALOG"},
		"a menu":              {keys("/", "m", "\r"), "DIALOG"},
		"a sent prompt":       {keys("h", "i", "\r"), "DIALOG"}, // its hook has not come yet
		"half a prompt":       {keys("h", "i"), "DRAFT"},
		"a pasted text":       {keys("\x1b[200~hi\x1b[201~"), "DRAFT"},
		"an erased prompt":    {keys("h", "\x7f"), ""},
		"a dialog, then more": {func(s *told) { s.prompt("x"); s.hook("PermissionRequest", ``); s.types("\x1b") }, "BACKGROUND_WORK"},
		"other text": {func(s *told) {
			end, ok := s.rt.registry.BeginTyping(s.id)
			if !ok {
				s.t.Fatal("the line is taken")
			}
			s.t.Cleanup(end)
		}, "LINE_BUSY"},
		"a typed message":      {func(s *told) { s.say("m1", "do it", "TYPED", "") }, "WORKING"},
		"the turn just ended":  {func(s *told) { s.rt.restSettle = time.Minute }, "WORKING"},
		"the hooks say busy":   {func(s *told) { s.rt.inFlight = func(string) bool { return true } }, "WORKING"},
		"its launch goes on":   {func(s *told) { s.rt.agents["one"].launches++ }, "STARTING"},
		"its session is new":   {func(s *told) { s.rt.agents["one"].sessionID = "" }, "STARTING"},
		"a rename a while ago": {func(s *told) { s.rt.commands.SendKeystrokes(s.id, "/rename x") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := resting(t)
			tc.do(s)
			time.Sleep(400 * time.Millisecond) // longer than the pause after an Esc
			if tc.waits == "" {
				s.yields()
				return
			}
			s.waitsFor(tc.waits)
			s.types("") // the person's line is free again
		})
	}
}

func TestATextWithoutAnIDIsATurnToCome(t *testing.T) {
	s := resting(t)
	if _, err := s.rt.Turn("one", "do it"); err != nil {
		t.Fatal(err)
	}
	s.rt.restSettle = time.Minute
	s.rt.agents["one"].person.idleAt = time.Time{}
	s.waitsFor("WORKING")
}

func TestAStartingHarnessIsNotStopped(t *testing.T) {
	rt, hooks, pty := ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	started, err := rt.Start(AgentStartRequest{AgentID: "one", Standing: true, Mode: apigen.AgentLaunchModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	s := &told{t: t, rt: rt, hooks: hooks, pty: pty, id: started.CommandID}
	rt.restSettle = time.Millisecond
	s.waitsFor("STARTING")
	s.hook("SessionStart", `"source":"startup"`)
	time.Sleep(5 * time.Millisecond)
	s.yields() // it has never had a turn
}

func TestAnotherSessionIsNotStopped(t *testing.T) {
	s := resting(t)
	yielded, waits, err := s.rt.YieldIdle("one", "another")
	if yielded || waits != apigen.AgentNotAtRestReasonOtherSession || err != nil || !s.running() {
		t.Fatalf("%v %q %v", yielded, waits, err)
	}
}

// The shell's grace time is over, and the activity says that the agent waits for input.
func TestAnOldShellStillCounts(t *testing.T) {
	s := resting(t)
	s.hooks.backgroundShellGrace = time.Millisecond
	s.rt.inFlight = s.hooks.InFlight
	s.prompt("start a shell")
	s.hook("Stop", `"background_tasks":[{"type":"shell"}],"session_crons":[]`)
	s.await("the grace time is over", func() bool { return !s.hooks.InFlight(s.id) })
	s.waitsFor("BACKGROUND_WORK")
}

// blocked waits until the call that runs in the background is at its check.
func (s *told) blocked() {
	s.t.Helper()
	s.await("the check holds the line", func() bool {
		end, ok := s.rt.registry.BeginTyping(s.id)
		if ok {
			end()
		}
		return !ok
	})
}

func TestAKeyDuringTheCheckWaits(t *testing.T) {
	for _, atRest := range []bool{true, false} {
		s := resting(t)
		if !atRest {
			s.hook("Stop", beside)
		}
		line := &s.rt.agents["one"].person.line
		line.Lock() // the check stops here
		done := make(chan apigen.AgentNotAtRestReason, 1)
		go func() { _, waits, _ := s.rt.YieldIdle("one", s.session()); done <- waits }()
		s.blocked()
		typed := make(chan struct{})
		go func() { s.types("x"); close(typed) }()
		select {
		case <-typed:
			t.Fatal("the key did not wait")
		case <-time.After(50 * time.Millisecond):
		}
		if s.rt.registry.HasDraft(s.id) {
			t.Fatal("the key is in the line")
		}
		line.Unlock()
		if waits := <-done; waits.IsZero() != atRest || s.running() == atRest {
			t.Fatalf("at rest %v: %q, running %v", atRest, waits, s.running())
		}
		<-typed
		if !atRest && !s.rt.registry.HasDraft(s.id) {
			t.Fatal("the key is lost")
		}
	}
}

// A text that waited for the line while the harness was stopped is refused, and starts nothing.
func TestAPromptDuringTheStop(t *testing.T) {
	s := resting(t)
	line := &s.rt.agents["one"].person.line
	line.Lock()
	done := make(chan bool, 1)
	go func() { yielded, _, _ := s.rt.YieldIdle("one", s.session()); done <- yielded }()
	s.blocked()
	said := make(chan error, 1)
	go func() { _, err := s.rt.Turn("one", "do it"); said <- err }()
	time.Sleep(50 * time.Millisecond)
	line.Unlock()
	if !<-done {
		t.Fatal("not stopped")
	}
	if err := <-said; err == nil || s.pty.launches != 1 {
		t.Fatalf("%v after %d launches", err, s.pty.launches)
	}
}

func TestAChatAtRest(t *testing.T) {
	rt, hooks, pty := ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	started, err := rt.Start(AgentStartRequest{AgentID: "one", Standing: true, Mode: apigen.AgentLaunchModeChat})
	if err != nil {
		t.Fatal(err)
	}
	s := &told{t: t, rt: rt, hooks: hooks, pty: pty, id: started.CommandID}
	rt.restSettle = time.Millisecond
	s.hook("SessionStart", `"source":"startup"`)
	rt.registry.PersonChatSend(s.id, "go on")
	time.Sleep(5 * time.Millisecond)
	s.waitsFor("WORKING") // no hook of its turn has come yet
	s.prompt("go on")
	s.stop()
	time.Sleep(5 * time.Millisecond)

	end, ok := rt.registry.HoldInputLine(s.id)
	if !ok {
		t.Fatal("not held")
	}
	before, sent := rt.registry.ChatSentAt(s.id), make(chan struct{})
	go func() { rt.registry.PersonChatSend(s.id, "hi"); close(sent) }()
	time.Sleep(20 * time.Millisecond)
	if !rt.registry.ChatSentAt(s.id).Equal(before) {
		t.Fatal("the person's message did not wait")
	}
	s.waitsFor("LINE_BUSY")
	end()
	<-sent
	s.waitsFor("WORKING")
	s.prompt("hi")
	s.stop()
	time.Sleep(5 * time.Millisecond)

	rt.mu.Lock()
	rt.daemonStops[s.id] = struct{}{}
	rt.mu.Unlock()
	if _, err := rt.Turn("one", "x"); err == nil {
		t.Fatal("a turn went to a chat that is being stopped")
	}
	if _, err := rt.Say("one", "m9", "x"); err == nil {
		t.Fatal("a message went to a chat that is being stopped")
	}
	rt.mu.Lock()
	delete(rt.daemonStops, s.id)
	rt.mu.Unlock()
	s.yields()
}

// The other harnesses say less of their background work.
func TestTheBackgroundOfOtherHarnesses(t *testing.T) {
	h := NewHookWebhook(HookWebhookOptions{})
	for body, want := range map[string]bool{`{"fullyIdle":true}`: false, `{"fullyIdle":false}`: true, `{}`: true} {
		if got := h.harnessHook("Stop", mustRawMap(t, body), false).Background; got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

// --- newSession ---

// again is the start of the agent as resting made it.
func (s *told) again(change func(*AgentStartRequest)) AgentStarted {
	s.t.Helper()
	req := AgentStartRequest{AgentID: "one", WorkID: "qits-1", EntityID: "qits-1", WrapperBranch: "ticket/qits-1",
		Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive}
	if change != nil {
		change(&req)
	}
	started, err := s.rt.Start(req)
	if err != nil {
		s.t.Fatal(err)
	}
	return started
}

func newSession(req *AgentStartRequest) { req.NewSession = true }

// writes makes the session's file, without which nothing is resumed.
func (s *told) writes(session string) string {
	s.t.Helper()
	s.rt.mu.Lock()
	file, ok := s.rt.sessionFiles.MainFile(s.rt.agents["one"].directory, session)
	s.rt.mu.Unlock()
	if !ok || os.MkdirAll(filepath.Dir(file), 0o755) != nil || os.WriteFile(file, []byte("{}\n"), 0o644) != nil {
		s.t.Fatalf("no file for %q", session)
	}
	return file
}

// forgets makes the daemon forget the agent, as a restart does.
func (s *told) forgets() {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	delete(s.rt.agents, "one")
}

func TestANewSessionReplacesTheOldOne(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		s := resting(t)
		old := s.session()
		file := s.writes(old)
		s.yields()
		if restarted {
			s.forgets()
		}
		started := s.again(newSession)
		fresh := V(started.SessionID)
		if !started.Launched || started.Resumed || fresh == "" || fresh == old || strings.Contains(s.pty.script, old) {
			t.Fatalf("%+v after %s: %s", started, old, s.pty.script)
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatal(err)
		}

		// A late hook of the old harness.
		s.hooks.Handle("SessionEnd", mustRawMap(t, `{"session_id":"`+old+`"}`), s.id)
		s.rt.Tag(AgentActivity{CommandID: S(s.id), SessionID: S(old), State: S(StateIdle), HookEvent: S("Stop")})
		if stored, _ := s.rt.readMetadata("one"); s.session() != fresh || V(stored.SessionID) != fresh {
			t.Fatalf("%s, stored %s, want %s", s.session(), V(stored.SessionID), fresh)
		}
		// Its own hooks still tell of another session, as after a /clear.
		s.rt.Tag(AgentActivity{CommandID: S(started.CommandID), SessionID: S("cleared"), State: S(StateIdle), HookEvent: S("SessionStart")})
		if s.session() != "cleared" {
			t.Fatal(s.session())
		}
		s.rt.Tag(AgentActivity{CommandID: S(started.CommandID), SessionID: S(fresh), State: S(StateIdle), HookEvent: S("SessionStart")})

		s.writes(fresh)
		s.id = started.CommandID
		if _, err := s.rt.Yield("one"); err != nil {
			t.Fatal(err)
		}
		s.forgets()
		if resumed := s.again(nil); !resumed.Resumed || V(resumed.SessionID) != fresh {
			t.Fatalf("%+v, want %s", resumed, fresh)
		}
	}
}

func TestANewSessionLeavesARunningHarness(t *testing.T) {
	s := resting(t)
	old := s.session()
	if started := s.again(newSession); started.Launched || V(started.SessionID) != old || started.CommandID != s.id || s.session() != old {
		t.Fatalf("%+v, want %s", started, old)
	}
}

func TestANewSessionThatDoesNotStartStillForgetsTheOldOne(t *testing.T) {
	s := resting(t)
	old := s.session()
	s.writes(old)
	s.yields()
	s.pty.refuses = errors.New("no terminal")
	if _, err := s.rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", WrapperBranch: "ticket/qits-1", NewSession: true}); err == nil {
		t.Fatal("started")
	}
	s.pty.refuses = nil
	s.forgets()
	if started := s.again(nil); started.Resumed || V(started.SessionID) == old {
		t.Fatalf("%+v", started)
	}
}

func TestANewSessionBesideALaunchIsRefused(t *testing.T) {
	s := resting(t)
	s.yields()
	old := s.session()
	s.rt.agents["one"].launches++
	_, err := s.rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", WrapperBranch: "ticket/qits-1", NewSession: true})
	var refused *AgentWorktreeError
	if !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable || s.session() != old || s.pty.launches != 1 {
		t.Fatalf("%v after %d launches", err, s.pty.launches)
	}
}

// Kimi and Antigravity name their session in a hook, and until then the agent has none.
func TestANewSessionOfOtherHarnesses(t *testing.T) {
	for _, harness := range []apigen.AgentType{apigen.AgentTypeKimi, apigen.AgentTypeAgy} {
		s := resting(t)
		old := s.session()
		s.yields()
		s.rt.mu.Lock()
		s.rt.agents["one"].harness = harness
		s.rt.mu.Unlock()
		started := s.again(newSession)
		if stored, _ := s.rt.readMetadata("one"); started.Resumed || started.SessionID != nil || stored.SessionID != nil || strings.Contains(s.pty.script, old) {
			t.Fatalf("%s: %+v, stored %v", harness, started, stored.SessionID)
		}
		s.rt.Tag(AgentActivity{CommandID: S(s.id), SessionID: S(old), State: S(StateIdle), HookEvent: S("Stop")})
		s.rt.Tag(AgentActivity{CommandID: S(started.CommandID), SessionID: S("fresh"), State: S(StateIdle), HookEvent: S("SessionStart")})
		if s.session() != "fresh" {
			t.Fatalf("%s: %s", harness, s.session())
		}
	}
}

// --- the doors ---

func TestTheYieldIdleDoor(t *testing.T) {
	s := resting(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(s.rt.worktrees, nil)
	api.WireAgents(s.rt, nil, nil, nil, nil, nil, "", nil)
	post := func(path, body string, status int, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(w, req)
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: %d %s, want %d %s", path, body, w.Code, w.Body, status, want)
		}
	}
	const door = "/agent-worktrees/one/yield-idle"
	asked := `{"sessionId":"` + s.session() + `"}`
	post(door, `{}`, 400, "sessionId is required")
	post(door, `{"sessionId":"x"}`, 409, `{"reason":"OTHER_SESSION"}`)
	post("/agent-worktrees/gone/yield-idle", asked, 404, CodeNoSuchAgent)
	post(door, asked, 200, `{"agentId":"one","yielded":true}`)
	post(door, asked, 200, `{"agentId":"one","yielded":false}`)
	s.forgets()
	post(door, asked, 200, `{"agentId":"one","yielded":false}`)
	start := `"agentId":"one","workId":"qits-1","wrapperBranch":"ticket/qits-1","mode":"INTERACTIVE"`
	post("/agent-worktrees", `{`+start+`,"newSession":"yes"}`, 400, "newSession must be a boolean")
	post("/agent-worktrees", `{`+start+`,"newSession":true,"sessionId":"x"}`, 400, "exclude each other")
	post("/agent-worktrees", `{`+start+`,"newSession":true}`, 200, `"launched":true,"resumed":false`)
}

// --- unmet /goal (qits-5867) ---

func TestAnUnmetGoalHoldsYieldIdleUntilMetOrCleared(t *testing.T) {
	for name, endEntry := range map[string]string{
		"met":     goalIsMet,
		"cleared": goalIsCleared,
	} {
		t.Run(name, func(t *testing.T) {
			s := resting(t)
			s.records(goalIsSet, "finish the task")
			s.records(goalIsChecked, "finish the task")
			s.waitsFor("WORKING")

			// Higher-priority reasons still take precedence over an active unmet goal.
			s.types("draft")
			s.waitsFor("DRAFT")
			for range "draft" {
				s.types("\x7f")
			}
			s.waitsFor("WORKING")

			// Once the goal is met or cleared and restSettle has elapsed, YieldIdle stops the harness.
			s.records(endEntry, "finish the task")
			s.yields()
		})
	}
}

func TestAPendingGoalClearHoldsYieldIdle(t *testing.T) {
	s := resting(t)
	s.rt.mu.Lock()
	s.rt.agents["one"].goalEnds = goalEnd{in: s.id, text: "finish the task"}
	s.rt.mu.Unlock()
	s.waitsFor("WORKING")

	s.rt.mu.Lock()
	s.rt.agents["one"].goalEnds = goalEnd{}
	s.rt.mu.Unlock()
	s.yields()
}

func TestAResumedSessionWithUnmetGoalBeforeFirstTurnYields(t *testing.T) {
	rt, hooks, pty := ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	started, err := rt.Start(AgentStartRequest{AgentID: "one", Standing: true, Mode: apigen.AgentLaunchModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	s := &told{t: t, rt: rt, hooks: hooks, pty: pty, id: started.CommandID}
	rt.restSettle = time.Millisecond
	// The transcript from a prior run still has an unmet goal, but this launch has had no Stop yet.
	s.records(goalIsSet, "carry on")
	s.hook("SessionStart", `"source":"resume"`)
	time.Sleep(5 * time.Millisecond)
	s.yields()
}

func TestAStalledUnmetGoalYieldsAndTranscriptWriteResetsWindow(t *testing.T) {
	s := resting(t)
	s.rt.goalStall = time.Minute
	s.records(goalIsSet, "finish the task")
	s.waitsFor("WORKING")

	// Backdate idleAt, wrote, and the transcript mtime past goalStall.
	old := time.Now().Add(-2 * time.Minute)
	s.rt.mu.Lock()
	agent := s.rt.agents["one"]
	file := s.rt.sessionFileLocked(agent, s.id)
	agent.person.idleAt = old
	agent.person.wrote = old
	s.rt.mu.Unlock()
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}

	// A fresh transcript write resets the stall window even when idleAt and wrote are old.
	now := time.Now()
	if err := os.Chtimes(file, now, now); err != nil {
		t.Fatal(err)
	}
	s.waitsFor("WORKING")

	// Once the transcript mtime is also past goalStall, YieldIdle stops the harness.
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	s.yields()
}

func TestForcedYieldStopsHarnessWithUnmetGoal(t *testing.T) {
	s := resting(t)
	s.records(goalIsSet, "finish the task")
	s.waitsFor("WORKING")

	yielded, err := s.rt.Yield("one")
	if err != nil || !yielded || s.running() {
		t.Fatalf("forced yield: yielded=%v err=%v running=%v", yielded, err, s.running())
	}
}

func TestAntigravityUnmetGoalHoldsYieldIdle(t *testing.T) {
	const (
		agyGoalSet = `{"type":"USER_INPUT","content":"<USER_REQUEST>\n/goal finish the task\n</USER_REQUEST>"}` + "\n"
		agyDone    = `{"type":"PLANNER_RESPONSE","content":"All done.\n<!-- GOAL_COMPLETE -->"}` + "\n"
		agyCancel  = `{"type":"PLANNER_RESPONSE","content":"Cancelled.\n<!-- GOAL_CANCELLED -->"}` + "\n"
	)

	setupAgy := func(t *testing.T) (*told, string) {
		t.Helper()
		s := newAgyTold(t)
		s.rt.restSettle = time.Millisecond
		file := filepath.Join(t.TempDir(), "transcript.jsonl")
		if err := os.WriteFile(file, []byte(agyGoalSet), 0o644); err != nil {
			t.Fatal(err)
		}
		rawPath, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		s.agy("Stop", `"fullyIdle":true,"transcriptPath":`+string(rawPath))
		time.Sleep(5 * time.Millisecond)
		return s, file
	}

	for name, marker := range map[string]string{
		"complete":  agyDone,
		"cancelled": agyCancel,
	} {
		t.Run(name, func(t *testing.T) {
			s, file := setupAgy(t)
			s.waitsFor("WORKING")

			f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString(marker)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			s.yields()
		})
	}

	t.Run("stalled", func(t *testing.T) {
		s, file := setupAgy(t)
		s.rt.goalStall = time.Minute
		s.waitsFor("WORKING")

		old := time.Now().Add(-2 * time.Minute)
		s.rt.mu.Lock()
		agent := s.rt.agents["one"]
		agent.person.idleAt = old
		agent.person.wrote = old
		s.rt.mu.Unlock()
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
		s.yields()
	})
}
