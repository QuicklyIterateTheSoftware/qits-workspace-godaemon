package workspacemode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func agyAnnotationPath(claudeMount, sessionID string) string {
	return filepath.Join(claudeMount, ".gemini", "antigravity-cli", "annotations", sessionID+".pbtxt")
}

func agyAgentAnnotationPath(claudeMount, agentID, sessionID string) string {
	return filepath.Join(claudeMount, ".gemini", "antigravity-cli", "agents", agentID, "annotations", sessionID+".pbtxt")
}

func agyAgentStatePath(claudeMount, agentID string) string {
	return filepath.Join(claudeMount, ".gemini", "antigravity-cli", "agents", agentID)
}

func TestRemovingAnAntigravityAgentArchivesItsConversation(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	req := adhocStart("one")
	req.Harness = apigen.AgentTypeAgy
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "11111111-1111-4111-8111-111111111111"
	rt.Tag(AgentActivity{CommandID: S(started.CommandID), SessionID: S(sid), State: S(StateIdle), HookEvent: S("Stop")})

	// Seed an existing legacy annotation file and an isolated per-agent state dir.
	annPath := agyAnnotationPath(fx.claudeMount, sid)
	if err := os.MkdirAll(filepath.Dir(annPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(annPath, []byte(`title:"fix bug"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentState := agyAgentStatePath(fx.claudeMount, "one")
	if err := os.MkdirAll(filepath.Join(agentState, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentState, "conversations", sid+".pb"), []byte("conv"), 0o600); err != nil {
		t.Fatal(err)
	}

	if refused, err := rt.Remove("one", true, nil); err != nil || refused != nil {
		t.Fatalf("Remove: refused=%+v err=%v", refused, err)
	}

	raw, err := os.ReadFile(annPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", annPath, err)
	}
	got := string(raw)
	if !strings.Contains(got, `title:"fix bug"`) || !strings.Contains(got, "archived:true") || !strings.Contains(got, "archival_status_timestamp:") {
		t.Fatalf("expected archived annotation preserving title, got:\n%s", got)
	}
	if _, err := os.Stat(agentState); !os.IsNotExist(err) {
		t.Fatalf("expected per-agent AGY state dir removed on Remove, stat err=%v", err)
	}
}

func TestRemovingAStoppedAntigravityAgentAfterRestartArchivesFromMetadata(t *testing.T) {
	rt, fake, fx := adhocRuntime(t)
	req := adhocStart("one")
	req.Harness = apigen.AgentTypeAgy
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "22222222-2222-4222-8222-222222222222"
	rt.Tag(AgentActivity{CommandID: S(started.CommandID), SessionID: S(sid), State: S(StateIdle), HookEvent: S("Stop")})
	endCommand(t, fake.store, started.CommandID)

	// Seed a legacy annotation file and an isolated per-agent state dir.
	legacyAnn := agyAnnotationPath(fx.claudeMount, sid)
	if err := os.MkdirAll(filepath.Dir(legacyAnn), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyAnn, []byte(`title:"restarted"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentState := agyAgentStatePath(fx.claudeMount, "one")
	if err := os.MkdirAll(agentState, 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate daemon restart: in-memory map no longer holds the agent, only disk metadata remains.
	delete(rt.agents, "one")

	if refused, err := rt.Remove("one", true, nil); err != nil || refused != nil {
		t.Fatalf("Remove after restart: refused=%+v err=%v", refused, err)
	}

	raw, err := os.ReadFile(legacyAnn)
	if err != nil {
		t.Fatalf("expected legacy annotation archived on Remove: %v", err)
	}
	if !strings.Contains(string(raw), "archived:true") {
		t.Fatalf("expected archived:true in annotation, got:\n%s", string(raw))
	}
	if _, err := os.Stat(agentState); !os.IsNotExist(err) {
		t.Fatalf("expected per-agent AGY state dir removed after restart, stat err=%v", err)
	}
}

func TestStartingANewSessionArchivesPreviousAntigravityConversationWhileYieldDoesNot(t *testing.T) {
	rt, fake, fx := adhocRuntime(t)
	req := standingStart(apigen.AgentTypeAgy, "worker-1")
	started, err := rt.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	const sid1 = "33333333-3333-4333-8333-333333333333"
	const sid2 = "44444444-4444-4444-8444-444444444444"
	rt.Tag(AgentActivity{CommandID: S(started.CommandID), SessionID: S(sid1), State: S(StateIdle), HookEvent: S("Stop")})

	// Yielding a running agent pauses it for later resumption and must NOT archive its session.
	if _, err := rt.Yield("one"); err != nil {
		t.Fatalf("Yield: %v", err)
	}
	endCommand(t, fake.store, started.CommandID)
	if _, err := os.Stat(agyAgentAnnotationPath(fx.claudeMount, "one", sid1)); !os.IsNotExist(err) {
		t.Fatalf("Yield must not archive AGY session, stat err=%v", err)
	}

	// Rotating the standing agent with NewSession archives sid1 in the agent's isolated dir.
	freshReq := standingStart(apigen.AgentTypeAgy, "worker-1")
	freshReq.NewSession = true
	freshStarted, err := rt.Start(freshReq)
	if err != nil {
		t.Fatalf("Start(NewSession): %v", err)
	}
	raw, err := os.ReadFile(agyAgentAnnotationPath(fx.claudeMount, "one", sid1))
	if err != nil {
		t.Fatalf("expected sid1 archived on NewSession: %v", err)
	}
	if !strings.Contains(string(raw), "archived:true") {
		t.Fatalf("expected sid1 archived:true, got:\n%s", string(raw))
	}

	// Switching harness from AGY to CLAUDE with NewSession also archives sid2.
	rt.Tag(AgentActivity{CommandID: S(freshStarted.CommandID), SessionID: S(sid2), State: S(StateIdle), HookEvent: S("Stop")})
	endCommand(t, fake.store, freshStarted.CommandID)
	switchReq := standingStart(apigen.AgentTypeClaude, "worker-1")
	switchReq.NewSession = true
	if _, err := rt.Start(switchReq); err != nil {
		t.Fatalf("Start(NewSession, CLAUDE): %v", err)
	}
	raw2, err := os.ReadFile(agyAgentAnnotationPath(fx.claudeMount, "one", sid2))
	if err != nil {
		t.Fatalf("expected sid2 archived when switching from AGY to CLAUDE with NewSession: %v", err)
	}
	if !strings.Contains(string(raw2), "archived:true") {
		t.Fatalf("expected sid2 archived:true, got:\n%s", string(raw2))
	}
}

func TestRemovingAClaudeAgentDoesNotWriteAgyAnnotations(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	req := adhocStart("one")
	req.Harness = apigen.AgentTypeClaude
	if _, err := rt.Start(req); err != nil {
		t.Fatal(err)
	}
	if refused, err := rt.Remove("one", true, nil); err != nil || refused != nil {
		t.Fatalf("Remove: refused=%+v err=%v", refused, err)
	}
	if _, err := os.Stat(filepath.Join(fx.claudeMount, ".gemini", "antigravity-cli", "annotations")); !os.IsNotExist(err) {
		t.Fatalf("expected no AGY annotations dir when removing CLAUDE agent, stat err=%v", err)
	}
}
