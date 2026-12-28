package workspacemode

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

func standingStart(harness apigen.AgentType, name string) AgentStartRequest {
	return AgentStartRequest{AgentID: "one", Standing: true, Mode: apigen.AgentLaunchModeInteractive, Harness: harness, SessionName: name,
		AgyTermsAccepted: true}
}

// newStanding is a worker in a real PTY, whose harness has started.
func newStanding(t *testing.T, harness apigen.AgentType, name string) *told {
	t.Helper()
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	started, err := s.rt.Start(standingStart(harness, name))
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	return s
}

func (s *told) name(name string) {
	s.t.Helper()
	if got, err := s.rt.SetSessionName("one", name); err != nil || got != name {
		s.t.Fatalf("%q: %q %v", name, got, err)
	}
}

func TestAStandingAgentGetsItsNameAtATurnsEnd(t *testing.T) {
	s := newStanding(t, apigen.AgentTypeClaude, "worker-5")
	s.hook("SessionStart", `"source":"startup"`)
	s.prompt("work")
	s.name("0/2 worker-5")
	s.name("1/2 worker-5")
	s.entered("") // not into the turn
	s.hook("PermissionRequest", ``)
	s.name("2/2 worker-5")
	s.entered("") // nor into a dialog
	s.hook("PostToolBatch", ``)
	s.stop()
	s.entered("/rename 2/2 worker-5")
	s.name("2/2 worker-5")
	s.entered("/rename 2/2 worker-5")

	// A start of the running agent, as after a new connection, renames it too, and one without a name keeps it.
	for _, name := range []string{"2/3 worker-5", ""} {
		if again, err := s.rt.Start(standingStart(apigen.AgentTypeClaude, name)); err != nil || again.Launched {
			t.Fatalf("%+v %v", again, err)
		}
		s.entered("/rename 2/2 worker-5", "/rename 2/3 worker-5")
	}
}

func TestAnAntigravityStandingAgentIsNamedByATypedRename(t *testing.T) {
	s := newStanding(t, apigen.AgentTypeAgy, "0/1 worker-5")
	s.hook("PreInvocation", `"lastUserInput":"work"`)
	s.entered("")
	s.hook("Stop", `"fullyIdle":true`)
	s.entered("/rename 0/1 worker-5")
}

func TestAStandingAgentsLaunchCarriesTheName(t *testing.T) {
	s := newStanding(t, apigen.AgentTypeClaude, "0/1 worker-5")
	if !strings.Contains(s.pty.script, "--remote-control '0/1 worker-5'") {
		t.Fatal(s.pty.script)
	}
	s.hook("SessionStart", `"source":"startup"`)
	s.prompt("work")
	s.stop()
	s.entered("") // the launch said it

	// A resumed session may keep the name it had.
	agent := s.rt.agents["one"]
	covARWriteSessionFile(t, s.rt, agent.directory, agent.sessionID)
	s.rt.registry.TerminateAll()
	s.await("the harness has ended", func() bool {
		s.rt.mu.Lock()
		defer s.rt.mu.Unlock()
		return s.rt.runningLocked(agent) == nil
	})
	again, err := s.rt.Start(standingStart(apigen.AgentTypeClaude, "1/1 worker-5"))
	if err != nil || !again.Resumed || !strings.Contains(s.pty.script, "--remote-control '1/1 worker-5'") {
		t.Fatalf("%+v %v: %s", again, err, s.pty.script)
	}
	s.id = again.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	s.hook("SessionStart", `"source":"resume"`)
	s.prompt("work")
	s.stop()
	s.entered("/rename 1/1 worker-5")
}

// Idle at its SessionStart, the harness is about to take its opening prompt, and loses a line typed then.
func TestAResumeWithAnOpeningPromptIsNamedAtItsEnd(t *testing.T) {
	for _, opening := range []string{"", "carry on"} {
		t.Run("opening "+opening, func(t *testing.T) {
			s := newStanding(t, apigen.AgentTypeClaude, "0/1 worker-5")
			s.hook("SessionStart", `"source":"startup"`)
			agent := s.rt.agents["one"]
			covARWriteSessionFile(t, s.rt, agent.directory, agent.sessionID)
			s.rt.registry.TerminateAll()
			s.await("the harness has ended", func() bool {
				s.rt.mu.Lock()
				defer s.rt.mu.Unlock()
				return s.rt.runningLocked(agent) == nil
			})
			req := standingStart(apigen.AgentTypeClaude, "1/1 worker-5")
			req.Instruction = opening
			again, err := s.rt.Start(req)
			if err != nil || !again.Resumed {
				t.Fatalf("%+v %v", again, err)
			}
			s.id = again.CommandID
			s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
			s.hook("SessionStart", `"source":"resume"`)
			if opening != "" {
				time.Sleep(2 * codingagents.SubmitPause)
				s.entered("")
				s.prompt(opening)
				s.entered("")
				s.stop()
			}
			s.entered("/rename 1/1 worker-5")
		})
	}
}

// An ad-hoc agent gets its name with the hook of that prompt, so nothing is typed.
func TestAnAdhocResumeWithAnOpeningPromptIsNamedByItsHook(t *testing.T) {
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	s.rt.heldTurnRetry = 10 * time.Millisecond
	req := adhocStart("one")
	first, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	covARWriteSessionFile(t, s.rt, first.Path, *first.SessionID)
	s.rt.registry.TerminateAll()
	s.await("the harness has ended", func() bool {
		s.rt.mu.Lock()
		defer s.rt.mu.Unlock()
		return s.rt.runningLocked(s.rt.agents["one"]) == nil
	})
	req.SessionName, req.Instruction = "one 1/2", "carry on"
	again, err := s.rt.Start(req)
	if err != nil || !again.Resumed {
		t.Fatalf("%+v %v", again, err)
	}
	s.id = again.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	s.hook("SessionStart", `"source":"resume"`)
	time.Sleep(2 * codingagents.SubmitPause)
	s.entered("")
	s.prompt("carry on")
	s.stop()
	time.Sleep(4 * codingagents.SubmitPause)
	s.entered("")
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	if carried := s.rt.agents["one"].carriedName; carried != "one 1/2" {
		t.Fatalf("carried %q", carried)
	}
}
