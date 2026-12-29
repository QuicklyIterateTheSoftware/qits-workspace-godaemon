package workspacemode

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

const (
	agyFails = `"hookEventName":"Stop","conversationId":"main","rootConversationId":"main","fullyIdle":true,"terminationReason":"ERROR","error":"the model did not answer"`
	agyEnds  = `"hookEventName":"Stop","conversationId":"main","rootConversationId":"main","fullyIdle":true,"terminationReason":"NO_TOOL_CALL"`
)

func shortRest(t *testing.T, d time.Duration) {
	was := errorRest
	errorRest = d
	t.Cleanup(func() { errorRest = was })
}

// workingWorker is a worker on Antigravity in the middle of a turn, that has got a new name meanwhile.
func workingWorker(t *testing.T) *told {
	t.Helper()
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	req := standingStart(apigen.AgentTypeAgy, "0/1 worker-1")
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	s.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"x"`)
	s.hook("Stop", agyEnds)
	s.entered("/rename 0/1 worker-1")
	s.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"x"`)
	if _, err := s.rt.SetSessionName("one", "1/1 worker-1"); err != nil {
		t.Fatal(err)
	}
	return s
}

// workingAdhoc is an ad-hoc agent on Antigravity in the middle of a turn, for which a message and a name wait.
func workingAdhoc(t *testing.T) *personSession {
	t.Helper()
	s := &personSession{t: t}
	s.rt, s.fake, _ = adhocRuntime(t)
	s.rt.heldTurnRetry = 10 * time.Millisecond
	s.hooks = NewHookWebhook(HookWebhookOptions{Send: func(m Message) { s.rt.Tag(m) }, OnHook: s.rt.ObserveHook})
	t.Cleanup(s.hooks.Close)
	t.Cleanup(s.rt.registry.TerminateAll)
	t.Cleanup(s.rt.Close)
	req := adhocStart("one")
	req.Harness = apigen.AgentTypeAgy
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.terminal(started.CommandID)
	s.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"x"`)
	if res, err := s.rt.Say("one", "m1", "a message"); err != nil || res.State != apigen.AgentMessageStateHeld.String() {
		t.Fatalf("%+v %v", res, err)
	}
	s.name("one 1/3")
	return s
}

// The error may have been a usage limit, whose menu is open then (qits-5705). What waited is typed a moment later.
func TestNothingThatWaitedIsTypedJustAfterAnErrorOfAntigravity(t *testing.T) {
	t.Run("a worker's name", func(t *testing.T) {
		shortRest(t, time.Second)
		s := workingWorker(t)
		s.hook("Stop", agyFails)
		time.Sleep(500 * time.Millisecond)
		s.entered("/rename 0/1 worker-1")
		s.entered("/rename 0/1 worker-1", "/rename 1/1 worker-1")
	})
	t.Run("an ad-hoc agent's message and name", func(t *testing.T) {
		shortRest(t, 1500*time.Millisecond)
		s := workingAdhoc(t)
		s.hook("Stop", agyFails)
		s.submitted()
		s.submitted("a message")
		s.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"a message"`)
		s.hook("Stop", agyEnds)
		s.submitted("a message", "/rename one 1/3")
	})
}

func TestAPersonTypesAfterAnErrorOfAntigravity(t *testing.T) {
	shortRest(t, time.Second)
	s := workingAdhoc(t)
	s.hook("Stop", agyFails)
	if s.rt.DialogOpen(s.id) {
		t.Fatal("a dialog is shown to the person")
	}
	s.types("half a ")
	time.Sleep(1200 * time.Millisecond)
	s.submitted() // the draft holds the message, as ever
	s.types("text\r")
	s.submitted("half a text")
	s.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"half a text"`)
	s.hook("Stop", agyEnds)
	s.submitted("half a text", "a message")
}

func TestATurnThatEndsWellEndsTheRest(t *testing.T) {
	shortRest(t, time.Hour)
	s := workingWorker(t)
	s.hook("Stop", agyFails)
	time.Sleep(3 * codingagents.SubmitPause)
	s.entered("/rename 0/1 worker-1")
	s.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"x"`)
	s.hook("Stop", agyEnds)
	s.entered("/rename 0/1 worker-1", "/rename 1/1 worker-1")
}

// qits-workspaces says that the error was a limit. What waited stays until the harness goes on, and a word that comes
// after that changes nothing.
func TestALimitThatTheServiceTellsIsWaitedFor(t *testing.T) {
	shortRest(t, 300*time.Millisecond)
	worker, person := workingWorker(t), workingAdhoc(t)
	tell := func(rt *AgentRuntime, hooks *HookWebhook, id string, since int64) {
		r := &Runtime{agents: rt, hooks: hooks}
		reset := time.Now().Add(time.Hour).UnixMilli()
		r.takeUsageLimit(AgentUsageLimit{CommandID: S(id), UsageLimit: UsageLimit{Since: since, ResetsAt: &reset, Window: S("FIVE_HOUR")}})
	}
	worker.hook("Stop", agyFails)
	person.hook("Stop", agyFails)
	since := time.Now().UnixMilli()
	tell(worker.rt, worker.hooks, worker.id, since)
	tell(person.rt, person.hooks, person.id, since)
	time.Sleep(700 * time.Millisecond)
	worker.entered("/rename 0/1 worker-1")
	person.submitted()
	worker.say("m2", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDialog.String())

	worker.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"a notice"`) // before the reset
	worker.hook("Stop", agyFails)
	time.Sleep(700 * time.Millisecond)
	worker.entered("/rename 0/1 worker-1")

	worker.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"x"`)
	person.hook("PreInvocation", `"hookEventName":"PreInvocation","conversationId":"main","rootConversationId":"main","lastUserInput":"x"`)
	worker.hook("Stop", agyEnds)
	person.hook("Stop", agyEnds)
	tell(worker.rt, worker.hooks, worker.id, since)
	tell(person.rt, person.hooks, person.id, since)
	worker.entered("/rename 0/1 worker-1", "/rename 1/1 worker-1")
	person.submitted("a message")
	if worker.hooks.limitedNow(worker.id) || person.hooks.limitedNow(person.id) {
		t.Fatal("a late word begins a wait")
	}
}
