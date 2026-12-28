package workspacemode

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

// A fresh standing Antigravity launch with an opening prompt omits --remote-control on the CLI
// (avoiding the agy 1.6.4 double-conversation race) and types /remote-control before /rename
// once the opening turn finishes (qits-5678).
func TestAnAntigravityStandingFreshLaunchWithOpeningPromptTypesRemoteControlBeforeRename(t *testing.T) {
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	req := standingStart(apigen.AgentTypeAgy, "0/1 worker-12")
	req.Instruction = "Run qits help guide"
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)

	if strings.Contains(s.pty.script, "--remote-control") {
		t.Fatalf("fresh AGY standing launch with -i must omit --remote-control:\n%s", s.pty.script)
	}
	if !strings.Contains(s.pty.script, "--log-file") {
		t.Fatalf("fresh AGY standing launch with -i must keep --log-file:\n%s", s.pty.script)
	}

	s.hook("SessionStart", `"source":"startup"`)
	time.Sleep(2 * codingagents.SubmitPause)
	s.entered("") // opening turn has not begun yet

	s.hook("PreInvocation", `"lastUserInput":"Run qits help guide"`)
	s.entered("")

	s.hook("Stop", `"fullyIdle":true`)
	s.entered(codingagents.RemoteControlCommand, "/rename 0/1 worker-12")

	// A second Stop must not re-send /remote-control or /rename.
	s.hook("Stop", `"fullyIdle":true`)
	time.Sleep(2 * codingagents.SubmitPause)
	s.entered(codingagents.RemoteControlCommand, "/rename 0/1 worker-12")
}

// A person-led (ad-hoc) fresh interactive Antigravity launch with an opening prompt also omits
// --remote-control on the CLI and types /remote-control via typeHeld before /rename once idle (qits-5678).
func TestAnAntigravityAdhocFreshLaunchWithOpeningPromptTypesRemoteControlBeforeRename(t *testing.T) {
	s := &personSession{t: t}
	s.rt, s.fake, _ = adhocRuntime(t)
	s.rt.heldTurnRetry = 10 * time.Millisecond
	s.hooks = NewHookWebhook(HookWebhookOptions{
		Send:   func(m Message) { s.rt.Tag(m) },
		OnHook: s.rt.ObserveHook,
	})
	t.Cleanup(s.hooks.Close)
	t.Cleanup(s.rt.registry.TerminateAll)
	t.Cleanup(s.rt.Close)

	req := adhocStart("one")
	req.Harness = apigen.AgentTypeAgy
	req.SessionName = "one 1/2"
	req.Instruction = "Run qits help guide"
	started, err := s.rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	s.terminal(started.CommandID)

	if strings.Contains(s.fake.lastScript, "--remote-control") {
		t.Fatalf("fresh ad-hoc AGY launch with -i must omit --remote-control:\n%s", s.fake.lastScript)
	}
	if !strings.Contains(s.fake.lastScript, "--log-file") {
		t.Fatalf("fresh ad-hoc AGY launch with -i must keep --log-file:\n%s", s.fake.lastScript)
	}

	s.hook("SessionStart", `"source":"startup"`)
	time.Sleep(2 * codingagents.SubmitPause)
	s.submitted() // opening turn has not begun yet

	s.hook("PreInvocation", `"lastUserInput":"Run qits help guide"`)
	s.submitted()

	s.hook("Stop", `"fullyIdle":true`)
	s.submitted(codingagents.RemoteControlCommand, "/rename one 1/2")

	// Another Stop does not repeat /remote-control or /rename.
	s.hook("Stop", `"fullyIdle":true`)
	time.Sleep(2 * codingagents.SubmitPause)
	s.submitted(codingagents.RemoteControlCommand, "/rename one 1/2")
	if s.carried() != "one 1/2" {
		t.Fatalf("carried %q", s.carried())
	}
}

// Tag logs ERROR with reason=session_lost when a non-ad-hoc agent's harness unexpectedly switches
// to a different conversation, while staying silent on first session, NewSession, and ad-hoc /clear.
// Also verifies launchLocked clears stale sessionID when !resume (qits-5678).
func TestAnUnexpectedConversationSwitchLogsSessionLost(t *testing.T) {
	rt, fake, _ := adhocRuntime(t)
	t.Cleanup(rt.Close)
	var logs syncBuffer
	rt.logger = slog.New(slog.NewTextHandler(&logs, nil))

	req := standingStart(apigen.AgentTypeAgy, "worker-12")
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	tag := func(cmdID, sid string) {
		rt.Tag(AgentActivity{CommandID: S(cmdID), SessionID: S(sid), State: S(StateIdle), HookEvent: S("Stop")})
	}

	// First session reported: no error.
	const sid1 = "11111111-1111-4111-8111-111111111111"
	const sid2 = "22222222-2222-4222-8222-222222222222"
	const sid3 = "33333333-3333-4333-8333-333333333333"
	tag(started.CommandID, sid1)
	if strings.Contains(logs.String(), "session_lost") {
		t.Fatalf("unexpected error on first session: %s", logs.String())
	}

	// Same session again: no error.
	tag(started.CommandID, sid1)
	if strings.Contains(logs.String(), "session_lost") {
		t.Fatalf("unexpected error on same session: %s", logs.String())
	}

	// Silent mid-harness switch to another conversation: ERROR with reason=session_lost.
	tag(started.CommandID, sid2)
	out := logs.String()
	for _, want := range []string{
		"level=ERROR",
		"an agent's harness switched to another conversation",
		"reason=session_lost",
		"agentId=one",
		"commandId=" + started.CommandID,
		"harness=AGY",
		"previousSessionId=" + sid1,
		"sessionId=" + sid2,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in log:\n%s", want, out)
		}
	}

	// Intentional NewSession clears sessionID so reporting sid3 logs no second error.
	endCommand(t, fake.store, started.CommandID)
	freshReq := standingStart(apigen.AgentTypeAgy, "worker-12")
	freshReq.NewSession = true
	freshStarted, err := rt.Start(freshReq)
	if err != nil {
		t.Fatal(err)
	}
	if freshStarted.Resumed || freshStarted.SessionID != nil {
		t.Fatalf("expected unresumed nil session on NewSession, got %+v", freshStarted)
	}
	before := strings.Count(logs.String(), "session_lost")
	tag(freshStarted.CommandID, sid3)
	if got := strings.Count(logs.String(), "session_lost"); got != before {
		t.Fatalf("expected no error after NewSession, log:\n%s", logs.String())
	}

	// Unresumed restart when session files are missing clears stale sessionID (returns nil, not sid3).
	endCommand(t, fake.store, freshStarted.CommandID)
	unresumed, err := rt.Start(standingStart(apigen.AgentTypeAgy, "worker-12"))
	if err != nil {
		t.Fatal(err)
	}
	if unresumed.Resumed || unresumed.SessionID != nil {
		t.Fatalf("expected unresumed launch with missing files to clear stale sessionID, got %+v", unresumed)
	}

	// Ad-hoc agent switching conversations (e.g. /clear): no error.
	adhocReq := adhocStart("two")
	adhocReq.Harness = apigen.AgentTypeAgy
	adhocStarted, err := rt.Start(adhocReq)
	if err != nil {
		t.Fatal(err)
	}
	tag(adhocStarted.CommandID, sid1)
	tag(adhocStarted.CommandID, sid2)
	if got := strings.Count(logs.String(), "session_lost"); got != before {
		t.Fatalf("ad-hoc /clear must not log session_lost, log:\n%s", logs.String())
	}
}
