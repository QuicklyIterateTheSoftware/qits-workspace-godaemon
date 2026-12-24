package workspacemode

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// stops ends a turn beside background work of these types.
func (s *personSession) stops(types ...string) {
	s.t.Helper()
	tasks := ""
	for i, kind := range types {
		if i > 0 {
			tasks += ","
		}
		tasks += `{"id":"x","type":"` + kind + `","status":"running"}`
	}
	s.hook("Stop", `"background_tasks":[`+tasks+`],"session_crons":[{"id":"c"}]`)
}

func (s *personSession) sub(event, agent string) {
	s.t.Helper()
	s.hook(event, `"agent_id":"`+agent+`","tool_name":"Bash"`)
}

// says tells the message id and wants it held for reason, or typed when that is "".
func (s *personSession) says(id, reason string) {
	s.t.Helper()
	state := apigen.AgentMessageStateTyped.String()
	if reason != "" {
		state = apigen.AgentMessageStateHeld.String()
	}
	if res, err := s.rt.Say("one", id, "text "+id); err != nil || res.State != state || res.Reason != reason {
		s.t.Fatalf("%s: %+v %v, want %s %s", id, res, err, state, reason)
	}
}

func TestBackgroundWorkHoldsNoMessage(t *testing.T) {
	for _, kind := range []string{"subagent", "shell", "monitor"} {
		t.Run(kind, func(t *testing.T) {
			s := newPersonSession(t)
			s.starts()
			s.works()
			s.says("m1", apigen.AgentTurnResultReasonWorking.String())
			s.stops(kind, kind)
			s.submitted("text m1")
			s.works()
			s.stops(kind)
			s.types("half")
			s.says("m2", apigen.AgentTurnResultReasonDraft.String())
			s.types("\x7f\x7f\x7f\x7f")
			s.submitted("text m1", "text m2")
			s.works()
			s.stops(kind)
			s.types("/model\r")
			s.says("m3", apigen.AgentTurnResultReasonMenu.String())
			time.Sleep(300 * time.Millisecond) // the shell's grace ends, and that is no news of the menu
			s.submitted("text m1", "text m2", "/model")
			s.says("m3", apigen.AgentTurnResultReasonMenu.String())
		})
	}
}

func TestBackgroundWorkThatIsNotKnown(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.stops("subagent", "workflow")
	s.says("m1", apigen.AgentTurnResultReasonBackgroundWork.String())
	s.works()
	s.says("m1", apigen.AgentTurnResultReasonWorking.String())
	s.hook("Stop", ``)
	s.says("m1", apigen.AgentTurnResultReasonBackgroundWork.String())
	s.works()
	s.hook("StopFailure", ``)
	s.says("m1", apigen.AgentTurnResultReasonBackgroundWork.String())
	s.submitted()
	s.stops("subagent")
	s.submitted("text m1")
}

func TestASubagentsDialogHoldsAMessage(t *testing.T) {
	for name, answer := range map[string]func(*personSession){
		"allowed":              func(s *personSession) { s.types("\r"); s.sub("PostToolBatch", "a") },
		"refused":              func(s *personSession) { s.types("\x1b"); s.sub("SubagentStop", "a") },
		"chosen by number":     func(s *personSession) { s.types("1"); s.sub("PostToolBatch", "a") },
		"answered elsewhere":   func(s *personSession) { s.sub("PostToolBatch", "a") },
		"its agent is stopped": func(s *personSession) { s.works(); s.stops("shell") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newPersonSession(t)
			s.starts()
			s.works()
			s.stops("subagent", "shell")
			s.sub("PermissionRequest", "a")
			s.says("m1", apigen.AgentTurnResultReasonDialog.String())
			s.asks()
			// The shell ends and starts a turn; the dialog stays.
			s.works()
			s.stops("subagent")
			s.sub("PostToolBatch", "b")
			s.sub("PostToolBatch", "")
			s.says("m1", apigen.AgentTurnResultReasonDialog.String())
			s.hooks.ReportCurrent()
			s.submitted()
			s.rt.registry.MarkDraft(s.id, false)
			answer(s)
			s.await("typed", func() bool { return s.queue() == 0 })
		})
	}
}

// The dialog comes and goes while the main conversation still works.
func TestADialogBesideAWorkingAgent(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.sub("PermissionRequest", "a")
	s.asks()
	s.stops("subagent")
	s.says("m1", apigen.AgentTurnResultReasonDialog.String())
	s.types("\r")
	s.sub("PostToolBatch", "a")
	s.submitted("", "text m1")
}

func TestWhatThePersonDidBesideADialogStays(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.stops("subagent")
	s.types("half")
	s.sub("PermissionRequest", "a")
	s.says("m1", apigen.AgentTurnResultReasonDialog.String())
	s.types("\r") // the answer: the text at the prompt is still unsent
	s.sub("PostToolBatch", "a")
	s.says("m1", apigen.AgentTurnResultReasonDraft.String())
	s.types("\r")
	s.works()
	s.stops("subagent")
	s.submitted("half", "", "text m1")

	s.works()
	s.stops("subagent")
	s.sub("PermissionRequest", "a")
	s.types("\r")
	s.types("/model\r") // while the allowed command runs
	s.sub("PostToolBatch", "a")
	s.says("m2", apigen.AgentTurnResultReasonMenu.String())

	s.works()
	s.stops("subagent")
	s.types("/model\r") // a menu, and then a dialog over it
	s.sub("PermissionRequest", "a")
	s.types("\r")
	s.sub("PostToolBatch", "a")
	s.says("m2", apigen.AgentTurnResultReasonMenu.String())
}

func TestACallThatMayOpenADialogUnannounced(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.stops("subagent")
	s.sub("PreToolUse", "a")
	s.says("m1", apigen.AgentTurnResultReasonBackgroundWork.String())
	s.asks()
	s.says("m1", apigen.AgentTurnResultReasonDialog.String())
	s.submitted()
	s.sub("PostToolBatch", "a")
	s.submitted("text m1")

	// A dialog that nothing announced may be any subagent's, so it ends with the last of them.
	s.works()
	s.stops("subagent")
	s.asks()
	s.works()
	s.stops("subagent")
	s.says("m2", apigen.AgentTurnResultReasonDialog.String())
	s.works()
	s.stops("shell")
	s.submitted("text m1", "text m2")
}

func TestADialogOfASubagentStopsTheEnter(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.stops("subagent")
	go s.rt.Turn("one", "notice")
	s.shows("notice")
	s.sub("PermissionRequest", "a")
	s.submitted()
	s.sub("PostToolBatch", "a")
	s.submitted("notice")
}

// The harness opens the dialog once its hook has the answer, so that must not come during a write.
func TestAHookWaitsForTheWrite(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	line := &s.rt.agents["one"].person.line
	line.Lock()
	answered := make(chan struct{})
	go func() {
		s.sub("PermissionRequest", "a")
		close(answered)
	}()
	select {
	case <-answered:
		t.Error("the hook has its answer")
	case <-time.After(50 * time.Millisecond):
	}
	line.Unlock()
	<-answered
}

func TestTheNextTurnStartsBesideAMessage(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.works()
	s.stops("subagent")
	go s.rt.Turn("one", "notice")
	s.shows("notice")
	s.hook("UserPromptSubmit", `"prompt":"<task-notification>"`)
	s.submitted()
	s.stops("subagent")
	s.submitted("notice")
}

func TestADialogEndsWithItsHarness(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.sub("PermissionRequest", "a")
	s.turn("first", true)
	s.turn("second", true)
	endCommand(t, s.rt.store, s.id)
	s.rt.registry.Terminate(s.id)
	time.Sleep(50 * time.Millisecond)
	said, err := s.rt.Turn("one", "third")
	if err != nil || !said.Restarted {
		t.Fatalf("%+v %v", said, err)
	}
	s.terminal(said.CommandID)
	s.starts()
	s.works()
	s.stops("subagent")
	s.submitted("second")
}

// Antigravity starts a turn with PreInvocation, and says nothing of background work when it ends.
func TestAntigravityWorksFromPreInvocation(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	s.hook("PreInvocation", `"lastUserInput":"hello"`)
	s.says("m1", apigen.AgentTurnResultReasonWorking.String())
	s.hook("Stop", ``)
	s.says("m1", apigen.AgentTurnResultReasonBackgroundWork.String())
	s.submitted()
}
