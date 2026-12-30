package workspacemode

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func TestParseStartRequestModelAndEffort(t *testing.T) {
	decode := func(body string) (AgentStartRequest, error) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &obj); err != nil {
			t.Fatal(err)
		}
		return parseStartRequest(obj)
	}

	req, err := decode(`{"agentId":"desk","standing":true,"harness":"AGY","model":" gemini-4-neon ","effort":" medium "}`)
	if err != nil {
		t.Fatalf("valid model/effort: %v", err)
	}
	if req.Model != "gemini-4-neon" || req.Effort != "medium" {
		t.Fatalf("got (%q, %q), want (gemini-4-neon, medium)", req.Model, req.Effort)
	}

	for _, body := range []string{
		`{"agentId":"desk","standing":true}`,
		`{"agentId":"desk","standing":true,"model":null,"effort":null}`,
		`{"agentId":"desk","standing":true,"model":"  ","effort":""}`,
	} {
		req, err := decode(body)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if req.Model != "" || req.Effort != "" {
			t.Fatalf("%s: got (%q, %q), want empty", body, req.Model, req.Effort)
		}
	}

	for _, body := range []string{
		`{"agentId":"desk","standing":true,"model":123}`,
		`{"agentId":"desk","standing":true,"effort":true}`,
	} {
		if _, err := decode(body); err == nil {
			t.Fatalf("%s: expected error, got nil", body)
		}
	}
}

func TestAgentRuntimePassesAndClearsModelAndEffort(t *testing.T) {
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})

	stop := func() {
		t.Helper()
		s.rt.registry.TerminateAll()
		s.await("the harness has ended", func() bool {
			s.rt.mu.Lock()
			defer s.rt.mu.Unlock()
			return s.rt.runningLocked(s.rt.agents["desk"]) == nil
		})
	}

	// 1. AGY with explicit model and effort.
	if _, err := s.rt.Start(AgentStartRequest{
		AgentID:          "desk",
		Standing:         true,
		Mode:             apigen.AgentLaunchModeInteractive,
		Harness:          apigen.AgentTypeAgy,
		Model:            "gemini-4-neon",
		Effort:           "medium",
		AgyTermsAccepted: true,
	}); err != nil {
		t.Fatalf("start AGY: %v", err)
	}
	if !strings.Contains(s.pty.script, "--model 'gemini-4-neon'") || !strings.Contains(s.pty.script, "--effort 'medium'") {
		t.Fatalf("AGY script missing model/effort: %s", s.pty.script)
	}
	stop()

	// 2. Switch to CLAUDE with effort only: previous AGY model must not leak.
	if _, err := s.rt.Start(AgentStartRequest{
		AgentID:  "desk",
		Standing: true,
		Mode:     apigen.AgentLaunchModeInteractive,
		Harness:  apigen.AgentTypeClaude,
		Effort:   "medium",
	}); err != nil {
		t.Fatalf("start CLAUDE effort only: %v", err)
	}
	if strings.Contains(s.pty.script, "--model ") {
		t.Fatalf("CLAUDE script leaked --model: %s", s.pty.script)
	}
	if !strings.Contains(s.pty.script, "--effort 'medium'") {
		t.Fatalf("CLAUDE script missing --effort medium: %s", s.pty.script)
	}
	stop()

	// 3. Clear back to harness defaults: neither --model nor --effort is passed.
	if _, err := s.rt.Start(AgentStartRequest{
		AgentID:  "desk",
		Standing: true,
		Mode:     apigen.AgentLaunchModeInteractive,
		Harness:  apigen.AgentTypeClaude,
	}); err != nil {
		t.Fatalf("start CLAUDE defaults: %v", err)
	}
	if strings.Contains(s.pty.script, "--model ") || strings.Contains(s.pty.script, "--effort ") {
		t.Fatalf("CLAUDE default script unexpectedly set model/effort: %s", s.pty.script)
	}
}
