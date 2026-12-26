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

const goalText = "Each of these work items has a fresh subagent: qits-1 (implement).\nStarted is enough."

func (s *told) sayGoal(id, state string) {
	s.t.Helper()
	res, err := s.rt.SayGoal("one", id, goalText)
	if err != nil || res.State != state {
		s.t.Fatalf("goal %s: %+v %v, want %s", id, res, err, state)
	}
}

// The forms that Claude Code 2.1.356 was seen to report and record a goal in (qits-5415).
func TestAGoalIsTypedOnceAndSeenAsTaken(t *testing.T) {
	line := codingagents.TurnOneLine(goalText)
	command := "<command-name>/goal</command-name>\n            <command-message>goal</command-message>\n" +
		"            <command-args>" + line + "</command-args>"
	for name, take := range map[string]func(*told){
		"the hook at the prompt":           func(s *told) { s.prompt("/goal " + line) },
		"the hook of a goal set in a turn": func(s *told) { s.prompt("Goal set: " + line) },
		"the session file":                 func(s *told) { s.records(userEntry, command) },
		"the session file, set in a turn":  func(s *told) { s.records(absorbedEntry, "Goal set: "+line) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTold(t)
			s.sayGoal("g1", apigen.AgentMessageStateTyped.String())
			s.entered("/goal " + line)
			take(s)
			s.sayGoal("g1", apigen.AgentMessageStateTaken.String())
			s.rt.messagePatience = time.Millisecond
			s.stop()
			time.Sleep(10 * time.Millisecond)
			s.sayGoal("g1", apigen.AgentMessageStateTaken.String())
			s.entered("/goal " + line)

			// The next message is an ordinary one.
			s.say("m2", "notice", apigen.AgentMessageStateTyped.String(), "")
			s.entered("/goal "+line, "notice")
		})
	}
}

// While Claude Code keeps the goal in its own queue, it is not typed again.
func TestAGoalInTheHarnessQueueIsNotTypedAgain(t *testing.T) {
	s := newTold(t)
	line := codingagents.TurnOneLine(goalText)
	s.sayGoal("g1", apigen.AgentMessageStateTyped.String())
	s.entered("/goal " + line)
	s.records(enqueueEntry, "Goal set: "+line)
	s.stop()
	s.rt.messagePatience = time.Millisecond
	for range 4 {
		time.Sleep(5 * time.Millisecond)
		s.sayGoal("g1", apigen.AgentMessageStateTyped.String())
	}
	s.entered("/goal " + line)
}

func TestWhichHarnessGetsAGoalCommand(t *testing.T) {
	for harness, want := range map[apigen.AgentType]string{
		apigen.AgentTypeClaude: "/goal text", apigen.AgentTypeAgy: "/goal text", apigen.AgentTypeKimi: "text",
	} {
		cmd := commands.Command{AgentType: harness.String()}
		if got := lineOf(&agentMessage{text: "text", goal: true}, cmd); got != want {
			t.Errorf("%s: %q, want %q", harness, got, want)
		}
		if got := lineOf(&agentMessage{text: "text"}, cmd); got != "text" {
			t.Errorf("%s: an ordinary message is typed as %q", harness, got)
		}
	}
}

// An ad-hoc agent's goal does not wait for the person: it is dropped, and a later one is typed. A harness
// that has to be started gets the plain text.
func TestAnAdhocAgentsGoal(t *testing.T) {
	s := newPersonSession(t)
	say := func(id, state string) AgentTurnResult {
		t.Helper()
		res, err := s.rt.SayGoal("one", id, "do them")
		if err != nil || res.State != state {
			t.Fatalf("%s: %+v %v, want %s", id, res, err, state)
		}
		return res
	}
	s.starts()
	s.types("half")
	if res := say("g0", apigen.AgentMessageStateHeld.String()); !res.Dropped || res.Held || res.Delivered {
		t.Fatalf("%+v", res)
	}
	s.types(" done\r")
	s.works()
	s.idles()
	time.Sleep(3 * s.rt.heldTurnRetry)
	s.submitted("half done")
	say("g1", apigen.AgentMessageStateTyped.String())
	s.submitted("half done", "/goal do them")
	s.hook("UserPromptSubmit", `"prompt":"/goal do them"`)
	say("g1", apigen.AgentMessageStateTaken.String())

	endCommand(t, s.rt.store, s.id)
	s.rt.registry.Terminate(s.id)
	time.Sleep(50 * time.Millisecond)
	if res := say("g2", apigen.AgentMessageStateTyped.String()); !res.Restarted || !strings.Contains(s.fake.lastScript, "'do them'") {
		t.Fatalf("%+v: %s", res, s.fake.lastScript)
	}
}

func TestTheTurnTakesAGoal(t *testing.T) {
	s := newTold(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(s.rt.worktrees, nil)
	api.WireAgents(s.rt, nil, nil, nil, nil, nil, "", nil)
	for _, body := range []string{`{"text":"a","messageId":"m1","goal":true}`, `{"text":"b","messageId":"m2","goal":false}`} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-worktrees/one/turn", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
		s.prompt(string(body[9]))
	}
	s.entered("/goal a", "b")
}

// No hook reports in this harness, so the typed goal counts as taken at once.
func TestAnAntigravityGoal(t *testing.T) {
	s := newAgyTold(t)
	s.agy("Stop", `"fullyIdle":true`)
	s.sayGoal("g1", apigen.AgentMessageStateTaken.String())
	s.sayGoal("g1", apigen.AgentMessageStateTaken.String())
	line, goals := "/goal "+codingagents.TurnOneLine(goalText), 0
	time.Sleep(50 * time.Millisecond)
	for _, l := range s.pty.lines() { // a /rename may come before it
		if l == line {
			goals++
		}
	}
	if goals != 1 {
		t.Fatalf("entered %q, want %q once", s.pty.lines(), line)
	}
}

// A person's own goal is not replaced: ours is an ordinary message until the harness ends. Our own goal,
// reported again later, is none of the person's.
func TestAPersonsGoalIsKept(t *testing.T) {
	line := codingagents.TurnOneLine(goalText)
	for _, theirs := range []string{"/goal finish my essay", "Goal set: finish my essay"} {
		s := newTold(t)
		s.sayGoal("g1", apigen.AgentMessageStateTyped.String())
		s.prompt("/goal " + line)
		s.sayGoal("g1", apigen.AgentMessageStateTaken.String())
		s.say("m1", "notice", apigen.AgentMessageStateTyped.String(), "")
		s.prompt("notice")
		s.prompt("/goal " + line)
		s.sayGoal("g2", apigen.AgentMessageStateTyped.String())
		s.prompt("/goal " + line)
		s.prompt(theirs)
		s.sayGoal("g3", apigen.AgentMessageStateTyped.String())
		s.entered("/goal "+line, "notice", "/goal "+line, line)
	}
}

// With a dialog open a work agent's goal is dropped too, and the next message is not held up by it.
func TestAHeldGoalIsDropped(t *testing.T) {
	s := newTold(t)
	s.types("a draft")
	res, err := s.rt.SayGoal("one", "g1", goalText)
	if err != nil || res.State != apigen.AgentMessageStateHeld.String() || !res.Dropped {
		t.Fatalf("%+v %v", res, err)
	}
	if s.rt.agents["one"].message != nil {
		t.Fatal("the goal is kept")
	}
}

// Antigravity reports its prompt at every call of the turn. A goal that was only tried meanwhile does not
// make the one it works on look like the person's.
func TestAGoalOnlyTriedIsNotTheLastOne(t *testing.T) {
	s := newTold(t)
	line := "/goal " + codingagents.TurnOneLine(goalText)
	s.sayGoal("g1", apigen.AgentMessageStateTyped.String())
	s.prompt(line)
	s.types("a draft")
	if res, err := s.rt.SayGoal("one", "g2", "another goal"); err != nil || !res.Dropped {
		t.Fatalf("%+v %v", res, err)
	}
	s.prompt(line)
	if got := s.rt.agents["one"].personGoal; got != "" {
		t.Fatalf("a person's goal in %s", got)
	}
}
