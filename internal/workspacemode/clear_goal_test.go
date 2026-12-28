package workspacemode

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

// What Claude Code 2.1.356 writes of a goal: when it is set, after a check, when it is met, and at a /goal clear.
const (
	goalIsSet     = `{"type":"attachment","isSidechain":false,"attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":TEXT},"timestamp":"NOW"}`
	goalIsChecked = `{"type":"attachment","isSidechain":false,"attachment":{"type":"goal_status","met":false,"condition":TEXT,"reason":"not yet"},"timestamp":"NOW"}`
	goalIsMet     = `{"type":"attachment","isSidechain":false,"attachment":{"type":"goal_status","met":true,"condition":TEXT,"reason":"done"},"timestamp":"NOW"}`
	goalIsCleared = `{"type":"attachment","isSidechain":false,"attachment":{"type":"goal_status","met":true,"sentinel":true,"condition":TEXT},"timestamp":"NOW"}`
)

func clears(t *testing.T, rt *AgentRuntime, text string, want apigen.AgentGoalState) {
	t.Helper()
	if got, err := rt.ClearGoal("one", text); err != nil || got != want {
		t.Fatalf("clear: %s %v, want %s", got, err, want)
	}
}

// goal gives the agent the goal id, which its session takes.
func (s *told) goal(id string) {
	s.t.Helper()
	line := codingagents.TurnOneLine(goalText)
	s.sayGoal(id, apigen.AgentMessageStateTyped.String())
	s.prompt("/goal " + line)
	s.sayGoal(id, apigen.AgentMessageStateTaken.String())
	s.records(goalIsSet, line)
}

func TestTheOwnGoalIsClearedOnce(t *testing.T) {
	s := newTold(t)
	line := codingagents.TurnOneLine(goalText)
	s.goal("g1")
	s.stop()
	s.records(goalIsChecked, line)
	clears(t, s.rt, goalText, apigen.AgentGoalStateCleared)
	clears(t, s.rt, goalText, apigen.AgentGoalStateCleared)
	s.entered("/goal "+line, "/goal clear")
	s.records(goalIsCleared, line)

	// The same goal can be set and cleared again.
	s.goal("g2")
	clears(t, s.rt, goalText, apigen.AgentGoalStateCleared)
	s.entered("/goal "+line, "/goal clear", "/goal "+line, "/goal clear")
}

func TestAGoalThatIsNotActiveIsNotCleared(t *testing.T) {
	line := codingagents.TurnOneLine(goalText)
	for name, after := range map[string]func(*told){
		"met":     func(s *told) { s.records(goalIsMet, line) },
		"cleared": func(s *told) { s.records(goalIsCleared, line) },
		"a person's goal": func(s *told) {
			s.prompt("/goal finish my essay")
			s.records(goalIsSet, "finish my essay")
		},
		"a person's goal, which no hook told": func(s *told) { s.records(goalIsSet, "finish my essay") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTold(t)
			s.goal("g1")
			after(s)
			s.stop()
			clears(t, s.rt, goalText, apigen.AgentGoalStateNotActive)
			s.entered("/goal " + line)
		})
	}
	t.Run("a person's goal, without a session file", func(t *testing.T) {
		s := newTold(t)
		s.prompt("/goal finish my essay")
		clears(t, s.rt, goalText, apigen.AgentGoalStateNotActive)
		s.untouched()
	})
}

func TestNoGoalIsClearedInADialogOrBehindADraft(t *testing.T) {
	line := codingagents.TurnOneLine(goalText)
	s := newTold(t)
	s.goal("g1")
	s.hook("Notification", `"notification_type":"permission_prompt"`)
	clears(t, s.rt, goalText, apigen.AgentGoalStateWaiting)
	s.stop()
	s.types("a draft")
	clears(t, s.rt, goalText, apigen.AgentGoalStateWaiting)
	s.entered("/goal " + line)
}

func TestWhichHarnessClearsAGoal(t *testing.T) {
	s := newAgyTold(t)
	clears(t, s.rt, goalText, apigen.AgentGoalStateUnsupported)
	if _, err := s.rt.ClearGoal("nobody", goalText); err == nil {
		t.Fatal("an unknown agent has a goal")
	}
}

// For an ad-hoc agent it waits for the idle prompt by itself, and starts no turn: a name follows at once.
func TestAnAdhocAgentsGoalIsClearedAtItsPrompt(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	clears(t, s.rt, "do them", apigen.AgentGoalStateWaiting)
	s.name("one 1/3")
	s.submitted()
	s.idles()
	s.submitted("/goal clear", "/rename one 1/3")
	clears(t, s.rt, "do them", apigen.AgentGoalStateCleared)
	s.submitted("/goal clear", "/rename one 1/3")
}

func TestAPersonsNewGoalIsNotClearedByAWaitingClear(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	clears(t, s.rt, "do them", apigen.AgentGoalStateWaiting)
	s.hook("UserPromptSubmit", `"prompt":"/goal finish my essay"`)
	s.idles()
	s.submitted()
	clears(t, s.rt, "do them", apigen.AgentGoalStateNotActive)
}

// Nothing is typed while the agent waits for its usage limit (qits-5705).
func TestNoGoalIsClearedAtAUsageLimit(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.hook("StopFailure", `"error":"rate_limit"`)
	s.hooks.mu.Lock()
	s.hooks.limits.waits[s.id] = UsageLimit{Since: time.Now().UnixMilli()}
	s.hooks.mu.Unlock()
	s.hook("Notification", `"notification_type":"idle_prompt"`)
	clears(t, s.rt, "do them", apigen.AgentGoalStateWaiting)
	s.submitted()
}

// A relaunch restores the goal in Claude Code. Whose it is tells the session file, and what the daemon wrote down.
func TestARestoredGoalIsTheSamePersons(t *testing.T) {
	line := codingagents.TurnOneLine(goalText)
	for restored, want := range map[string]string{
		line:                     "/goal next",
		"finish my essay":        "next",
		"Each. " + formerGoalEnd: "/goal next",
	} {
		s := newTold(t)
		s.goal("g1")
		s.records(goalIsSet, restored)
		s.rt.mu.Lock()
		stored, _ := s.rt.readMetadata("one")
		agent := s.rt.agents["one"]
		agent.lastGoal, agent.personGoal, agent.message = stored.LastGoal, "", nil // as after a restart
		s.rt.mu.Unlock()
		if _, err := s.rt.SayGoal("one", "g2", "next"); err != nil {
			t.Fatal(err)
		}
		s.entered("/goal "+line, want)
	}
}

// A person's goal that was met does not keep the next one of the platform from being one.
func TestAPersonsGoalThatWasMetIsReplaced(t *testing.T) {
	s := newTold(t)
	s.prompt("/goal finish my essay")
	s.records(goalIsSet, "finish my essay")
	s.records(goalIsMet, "finish my essay")
	s.stop()
	s.sayGoal("g1", apigen.AgentMessageStateTyped.String())
	s.entered("/goal " + codingagents.TurnOneLine(goalText))
}

func TestTheClearGoalOperation(t *testing.T) {
	s := newTold(t)
	s.goal("g1")
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(s.rt.worktrees, nil)
	api.WireAgents(s.rt, nil, nil, nil, nil, nil, "", nil)
	for _, c := range []struct {
		body, want string
		status     int
	}{
		{`{"text":"another"}`, "NOT_ACTIVE", 200}, {`{"text":" "}`, "text is required", 400}, {`{}`, "text is required", 400},
		{fmt.Sprintf(`{"text":%q}`, goalText), "CLEARED", 200},
	} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-worktrees/one/clear-goal", strings.NewReader(c.body)))
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
}

// After a check of its goal that says "not yet", Claude Code works on without a UserPromptSubmit.
func TestAToolCallAfterAStopIsWork(t *testing.T) {
	const done = `"background_tasks":[],"session_crons":[]`
	var frames []AgentActivity
	h := NewHookWebhook(HookWebhookOptions{Send: func(m Message) { frames = append(frames, m.(AgentActivity)) }})
	t.Cleanup(h.Close)
	hook := func(event, body string) { h.Handle(event, mustRawMap(t, "{"+body+"}"), "c") }
	last := func(n int, state string, waits bool) {
		t.Helper()
		if len(frames) != n {
			t.Fatalf("%d frames, want %d", len(frames), n)
		}
		if f := frames[n-1]; V(f.State) != state || f.AwaitingInput == nil || *f.AwaitingInput != waits {
			t.Fatalf("frame %d: %+v", n, f)
		}
	}
	hook("PostToolBatch", ``) // before any other hook it tells nothing
	hook("UserPromptSubmit", `"prompt":"x"`)
	hook("PreToolUse", `"tool_name":"Bash"`)
	hook("PostToolBatch", ``)
	last(1, StateBusy, false)
	for i, event := range []string{"PostToolBatch", "PreToolUse"} {
		hook("Stop", done)
		last(2+2*i, StateIdle, true)
		hook(event, `"tool_name":"Bash","agent_id":"a"`) // a subagent's
		last(2+2*i, StateIdle, true)
		hook(event, `"tool_name":"Bash"`)
		last(3+2*i, StateBusy, false)
		if !h.InFlight("c") {
			t.Fatal("not in flight")
		}
	}
	hook("Stop", done)
	last(6, StateIdle, true)
	hook("Notification", `"notification_type":"permission_prompt"`)
	hook("PostToolBatch", ``) // the dialog stays until the turn's end, as before
	last(7, StateWaiting, true)
}

func TestTheHarnessThatWorksOnIsNotAtItsPrompt(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.idles()
	s.hook("PreToolUse", `"tool_name":"Bash"`)
	s.turn("notice", true)
	s.submitted()
	s.hook("PostToolBatch", ``)
	s.submitted()
	s.idles()
	s.submitted("notice")
}
