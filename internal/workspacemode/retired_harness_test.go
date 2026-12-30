package workspacemode

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// Kimi is gone (qits-5828). This daemon runs every workspace, so what still names it must stop nothing.

func surfacesDocument(harness string) string {
	return `{"version":2,"surfaces":[` +
		`{"configuration":{"surface":"project.work","harness":"` + harness + `","model":"k2","effort":"high","permissionMode":"PROMPT"}},` +
		`{"configuration":{"surface":"ticket.dispatch","harness":"` + harness + `","model":"k2","permissionMode":"SKIP_PERMISSIONS"}},` +
		`{"configuration":{"surface":"epic.chat","harness":"CLAUDE","model":"opus","permissionMode":"PROMPT"}}]}`
}

func TestADaemonWithAKimiSurfaceStarts(t *testing.T) {
	var log bytes.Buffer
	start := func(harness string) (*Runtime, error) {
		return NewRuntime(Config{
			AgentConfiguration:     surfacesDocument(harness),
			AgentConfigurationPath: filepath.Join(t.TempDir(), "surfaces.json"),
			AgentDefaultType:       "KIMI",
			APIBindAddress:         "127.0.0.1",
			APIPort:                -1,
			APIToken:               "retired-token",
			ClaudeMount:            t.TempDir(),
		}, RuntimeOptions{Logger: slog.New(slog.NewTextHandler(&log, nil)), WorkspaceDir: t.TempDir(), BaseDir: t.TempDir(), SkipLoops: true})
	}
	rt, err := start("KIMI")
	if err != nil {
		t.Fatalf("the daemon does not start: %v", err)
	}
	if got := log.String(); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "project.work ticket.dispatch") {
		t.Errorf("logged %s", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close(context.Background()) }()

	defaults := rt.defaultsFor("", "", nil)
	if got := defaults.DefaultAgentType(); got != apigen.AgentTypeClaude {
		t.Errorf("the default is %s", got)
	}
	for surface, model := range map[apigen.AgentSurface]string{
		apigen.AgentSurfaceProjectWork: "", apigen.AgentSurfaceTicketDispatch: "", apigen.AgentSurfaceEpicChat: "opus",
	} {
		cfg := defaults.SurfaceConfigurations().Resolve(surface, apigen.AgentTypeAgy, false)
		if cfg.Harness != apigen.AgentTypeClaude || cfg.Model != model || cfg.Effort != "" || cfg.Shipped {
			t.Errorf("%s: %+v", surface, cfg)
		}
	}
	if _, err := start("NOPE"); err == nil || !strings.Contains(err.Error(), "is not a known harness: NOPE") {
		t.Errorf("another unknown harness: %v", err)
	}
}

func TestAStoredKimiAgentStartsAnew(t *testing.T) {
	const session = "session_k1"
	for name, tc := range map[string]struct {
		req  AgentStartRequest
		want apigen.AgentType
	}{
		"as the default":         {AgentStartRequest{}, apigen.AgentTypeClaude},
		"with its session":       {AgentStartRequest{SessionID: session, Restorable: true}, apigen.AgentTypeClaude},
		"restorable":             {AgentStartRequest{Restorable: true}, apigen.AgentTypeClaude},
		"as Claude Code":         {AgentStartRequest{Harness: apigen.AgentTypeClaude, Restorable: true}, apigen.AgentTypeClaude},
		"as Antigravity":         {AgentStartRequest{Harness: apigen.AgentTypeAgy, AgyTermsAccepted: true}, apigen.AgentTypeAgy},
		"without its history":    {AgentStartRequest{NewSession: true}, apigen.AgentTypeClaude},
		"in a project's folder":  {AgentStartRequest{Project: "nodes"}, apigen.AgentTypeClaude},
		"told something at once": {AgentStartRequest{Instruction: "go", InstructionID: "m1"}, apigen.AgentTypeClaude},
	} {
		t.Run(name, func(t *testing.T) {
			x := newRooms(t)
			x.checkOut("nodes")
			file := filepath.Join(x.fx.agentsRoot, "room", AgentMetadataFile)
			writeTestFile(t, file, `{"agentId":"room","workId":null,"entityId":null,"wrapperBranch":null,"harness":"KIMI","sessionId":"`+session+
				`","standing":true,"lastTakenMessage":"m0","sessionName":"room 1/2","project":"nodes"}`)
			wire := filepath.Join(x.fx.claudeMount, ".kimi-code", "sessions", "wd_base_1", session, "agents", "main", "wire.jsonl")
			writeTestFile(t, wire, "{}\n")

			tc.req.AgentID, tc.req.Standing = "room", true
			started := x.start(tc.req)
			if !started.Launched || started.Resumed || V(started.SessionID) == session || strings.Contains(x.commands.lastScript, session) {
				t.Fatalf("%+v runs %s", started, x.commands.lastScript)
			}
			if got := x.rt.agents["room"].harness; got != tc.want {
				t.Fatalf("runs %s", got)
			}
			if got := x.log.String(); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "agentId=room") {
				t.Fatalf("logged %s", got)
			}
			if raw, err := os.ReadFile(file); err != nil || strings.Contains(string(raw), "KIMI") || strings.Contains(string(raw), session) {
				t.Fatalf("agent.json is %s (%v)", raw, err)
			}
			if raw, err := os.ReadFile(wire); err != nil || string(raw) != "{}\n" {
				t.Fatalf("Kimi's own file is %q (%v)", raw, err)
			}

			// From now on it is an ordinary agent, also for the next daemon.
			x.stop()
			x.newDaemon()
			x.log.Reset()
			x.start(AgentStartRequest{AgentID: "room", Standing: true})
			if got := x.rt.agents["room"].harness; got != tc.want {
				t.Fatalf("runs %s after a restart", got)
			}
			x.warned("")
		})
	}
}

// The host remembers the session, and the container with its agent.json is a new one.
func TestAKimiSessionThatOnlyTheHostRemembers(t *testing.T) {
	x := newRooms(t)
	started := x.start(AgentStartRequest{AgentID: "room", Standing: true, SessionID: "session_k1"})
	if !started.Launched || started.Resumed || V(started.SessionID) == "session_k1" {
		t.Fatalf("%+v", started)
	}
}

func TestARequestForKimiIsRefused(t *testing.T) {
	x := newRooms(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(x.rt.worktrees, nil)
	api.WireAgents(x.rt, nil, nil, nil, nil, nil, "", nil)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-worktrees", strings.NewReader(`{"agentId":"room","standing":true,"harness":"KIMI"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid harness: KIMI") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
