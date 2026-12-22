package projectmode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

const goldenMastersDir = "../../golden-masters"

func readGolden(t *testing.T, rel string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenMastersDir, rel))
	if err != nil {
		t.Fatalf("read golden %s: %v", rel, err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode golden %s: %v", rel, err)
	}
	return out
}

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode body %q: %v", string(body), err)
	}
	return out
}

func assertMatchesGolden(t *testing.T, name string, gotRaw []byte, goldenRel string) {
	t.Helper()
	got := decodeBody(t, gotRaw)
	want := readGolden(t, goldenRel)
	if !reflect.DeepEqual(got, want) {
		gotB, _ := json.MarshalIndent(got, "", "  ")
		wantB, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("%s mismatch against %s\ngot:\n%s\nwant:\n%s", name, goldenRel, gotB, wantB)
	}
}

type fixtureActions struct{}

func (fixtureActions) Resolve(id string) (commands.ResolvedAction, bool) {
	if id == "check" {
		return commands.ResolvedAction{ID: "check", Name: "Check", ExecuteScript: "echo ok", Interactive: false}, true
	}
	return commands.ResolvedAction{}, false
}

func (fixtureActions) Actions() []commands.ResolvedAction {
	return []commands.ResolvedAction{{ID: "check", Name: "Check", Interactive: false}}
}

func TestAPIGoldenMastersAllRoutes(t *testing.T) {
	const (
		projectID = "00000000-0000-4000-8000-000000000001"
		cmdID     = "00000000-0000-4000-8000-00000000c001"
		apiToken  = "daemon-api-token"
		basePath  = "/projects/container/" + projectID
	)

	wsDir := t.TempDir()
	cfg := Config{
		ProjectID:               projectID,
		RepoName:                "qits-qits",
		APIToken:                apiToken,
		APIBasePath:             basePath,
		SessionCredentialsGrace: 20 * time.Second,
		ImageVersion:            "2026.1001.120000",
	}

	rt, err := NewFixtureRuntime(cfg, WithWorkspaceDir(wsDir), WithActions(fixtureActions{}))
	if err != nil {
		t.Fatalf("NewFixtureRuntime: %v", err)
	}
	defer func() { _ = rt.Close(context.Background()) }()

	// Seed command + logs matching "a-daemon-that-ran-one-command".
	launchedAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	finishedAt := time.Date(2026, 10, 1, 12, 0, 3, 0, time.UTC)
	exitZero := 0
	cmd := commands.Command{
		ID:            cmdID,
		Kind:          commands.CommandKindTerminal,
		Branch:        "main",
		CommitHash:    "0123456",
		ActionID:      "check",
		ActionName:    "Check",
		Status:        commands.CommandStatusExited,
		ExitCode:      &exitZero,
		Interactive:   false,
		LaunchedAt:    launchedAt,
		FinishedAt:    &finishedAt,
		AgentSessions: []commands.AgentSessionRef{},
	}
	rt.Store().Put(cmd)
	logBuf := rt.Store().Log(cmdID)
	logBuf.Append(commands.CommandLogLine{Sequence: 1, Channel: commands.LogChannelOutput, Content: "Checking qits-qits", Timestamp: time.Date(2026, 10, 1, 12, 0, 1, 0, time.UTC)})
	logBuf.Append(commands.CommandLogLine{Sequence: 2, Channel: commands.LogChannelOutput, Content: "All checks passed", Timestamp: time.Date(2026, 10, 1, 12, 0, 2, 0, time.UTC)})
	logBuf.Append(commands.CommandLogLine{Sequence: 3, Channel: commands.LogChannelOutput, Content: "Done", Timestamp: time.Date(2026, 10, 1, 12, 0, 3, 0, time.UTC)})

	// Seed agent session matching "a-daemon-that-drove-one-agent-session".
	agentCmdID := "00000000-0000-4000-8000-00000000a001"
	agentSessID := "00000000-0000-4000-8000-00000000a002"
	agentCmd := commands.NewRunningCommand(agentCmdID, commands.CommandKindChat, "main", "0123456", "", "Claude", "", false, "CLAUDE", "project.work", "", time.Date(2026, 10, 1, 11, 59, 0, 0, time.UTC))
	agentCmd = agentCmd.WithSession(commands.AgentSessionRef{SessionID: agentSessID, Source: commands.AgentSessionSourcePinned, RecordedAt: time.Date(2026, 10, 1, 12, 0, 1, 0, time.UTC)})
	rt.Store().Put(agentCmd)
	rt.SessionStore().Replace([]string{agentSessID}, []codingagents.SessionStat{{CommandID: agentCmdID, SessionID: agentSessID, MessageCount: 12}})

	// Seed capabilities matching "a-daemon-whose-harnesses-were-probed".
	rt.WireFixtureCapabilities([]codingagents.HarnessCapabilities{
		{
			Harness:          codingagents.AgentTypeClaude,
			HarnessVersion:   "2.1.0 (Claude Code)",
			Models:           []string{"opus", "sonnet", "haiku", "fable"},
			ModelsEnumerated: false,
			EffortSupported:  true,
			EffortLevels:     []string{"low", "medium", "high", "xhigh", "max"},
			Authenticated:    true,
			AuthDetail:       "Signed in.",
			ProbeFailed:      false,
			ProbeDetail:      "",
		},
		{
			Harness:          codingagents.AgentTypeKimi,
			HarnessVersion:   "",
			Models:           []string{},
			ModelsEnumerated: false,
			EffortSupported:  false,
			EffortLevels:     []string{},
			Authenticated:    false,
			AuthDetail:       "Nobody has checked whether this harness is signed in.",
			ProbeFailed:      true,
			ProbeDetail:      "kimi is not installed in this image",
		},
	}, "2026.1001.120000", "project-agent/"+projectID)

	// Seed front desk matching "a-daemon-whose-front-desk-is-running".
	fdCmdID := "00000000-0000-4000-8000-00000000fd01"
	fdSess := newFakeDeskSession()
	fdSess.running[fdCmdID] = true
	fdSess.states[fdCmdID] = AgentStateIdle
	fdTranscript := []string{
		`{"type":"user","timestamp":"2026-10-01T12:00:00.000Z","sessionId":"00000000-0000-4000-8000-00000000fd02","message":{"content":"desk trigger 00000000-0000-4000-8000-00000000fd03"}}`,
		`{"type":"assistant","timestamp":"2026-10-01T12:00:05.000Z","sessionId":"00000000-0000-4000-8000-00000000fd02","message":{"stop_reason":"end_turn","content":[{"type":"text","text":"Two tickets are ready for dev: qits-1 and qits-2."}]}}`,
	}
	rt.WireFixtureFrontDesk(NewFrontDeskInbox(
		func() (string, bool) { return fdCmdID, true },
		fdSess,
		func(string) []string { return fdTranscript },
		&syncScheduler{},
		func() int64 { return 1_700_000_000_000 },
	))

	// Seed named agent matching "a-daemon-whose-named-agent-is-running".
	naCmdID := "00000000-0000-4000-8000-00000000ab01"
	naSessID := "00000000-0000-4000-8000-00000000ab02"
	naSurface := "project.ui-builder"
	naSess := newFakeDeskSession()
	naSess.running[naCmdID] = true
	naSess.states[naCmdID] = AgentStateIdle
	naTranscript := []string{
		`{"type":"user","timestamp":"2026-11-13T12:00:00.000Z","sessionId":"00000000-0000-4000-8000-00000000ab02","message":{"content":"Pitch a calmer header."}}`,
		`{"type":"assistant","timestamp":"2026-11-13T12:00:07.000Z","sessionId":"00000000-0000-4000-8000-00000000ab02","message":{"content":[{"type":"text","text":"Pitched one snapshot: the header without its banner."}]}}`,
	}
	rt.SeedSessions(
		Sessions{Sessions: []Session{{Key: "agent:ui-builder", Surface: &naSurface, State: DesiredRunning}}},
		[]ReportedSession{{Key: "agent:ui-builder", State: ReportedRunning, CommandID: &naCmdID, SessionID: &naSessID}},
	)
	rt.WireFixtureNamedAgents(NewNamedAgentHost(
		rt.SessionKeeper().NamedAgents,
		naSess,
		func(string) []string { return naTranscript },
		&syncScheduler{},
		func() int64 { return 1_700_000_000_000 },
	))

	// Test BOTH direct handler (no prefix) AND BasePath-stripped via httpapi.NewAPIServer.
	doReq := func(handler http.Handler, method, target, body, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	wrapped := rt.APIServer().Handler()
	direct := rt.APIHandler()

	// Auth check via httpapi.NewAPIServer.
	if rec := doReq(wrapped, http.MethodGet, basePath+"/commands", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	for _, tc := range []struct {
		name    string
		handler http.Handler
		prefix  string
	}{
		{"direct", direct, ""},
		{"basePath", wrapped, basePath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := "Bearer " + apiToken

			// GET /commands?status=EXITED (filters out the running agent command).
			rec := doReq(tc.handler, http.MethodGet, tc.prefix+"/commands?status=EXITED", "", auth)
			if rec.Code != 200 {
				t.Fatalf("GET /commands: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "listCommands", rec.Body.Bytes(), "a-daemon-that-ran-one-command/listCommands.json")

			// GET /commands/actions
			rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/commands/actions", "", auth)
			if rec.Code != 200 {
				t.Fatalf("GET /commands/actions: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "listCommandActions", rec.Body.Bytes(), "a-daemon-that-ran-one-command/listCommandActions.json")

			// GET /commands/{id}
			rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/commands/"+cmdID, "", auth)
			if rec.Code != 200 {
				t.Fatalf("GET /commands/{id}: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "getCommand", rec.Body.Bytes(), "a-daemon-that-ran-one-command/getCommand.json")

			// GET /commands/{id}/log
			rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/commands/"+cmdID+"/log", "", auth)
			if rec.Code != 200 {
				t.Fatalf("GET /commands/{id}/log: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "getCommandLog", rec.Body.Bytes(), "a-daemon-that-ran-one-command/getCommandLog.json")

			// POST /commands/{id}/terminate
			rec = doReq(tc.handler, http.MethodPost, tc.prefix+"/commands/"+cmdID+"/terminate", "{}", auth)
			if rec.Code != 200 {
				t.Fatalf("POST /commands/{id}/terminate: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "terminateCommand", rec.Body.Bytes(), "a-daemon-that-ran-one-command/terminateCommand.json")

			// GET /agents/available
			rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/agents/available", "", auth)
			if rec.Code != 200 {
				t.Fatalf("GET /agents/available: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "listAvailableAgents", rec.Body.Bytes(), "a-daemon-whose-harnesses-were-probed/listAvailableAgents.json")

			// GET /agent-sessions
			rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/agent-sessions", "", auth)
			if rec.Code != 200 {
				t.Fatalf("GET /agent-sessions: %d %s", rec.Code, rec.Body.String())
			}
			assertMatchesGolden(t, "listAgentSessions", rec.Body.Bytes(), "a-daemon-that-drove-one-agent-session/listAgentSessions.json")

			// POST /agents while waiting for session credentials -> 503 + Retry-After: 5
			rec = doReq(tc.handler, http.MethodPost, tc.prefix+"/agents", `{"scope":"REPOSITORY","surface":"project.work"}`, auth)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("POST /agents awaiting creds: expected 503, got %d %s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Retry-After") != "5" {
				t.Fatalf("expected Retry-After: 5, got %q", rec.Header().Get("Retry-After"))
			}
			assertMatchesGolden(t, "launchAgent awaiting", rec.Body.Bytes(), "a-daemon-waiting-for-session-credentials/launchAgent.json")

			// Front desk routes (only run on direct so prompt/awaiting state stays clean for both subtests)
			if tc.name == "direct" {
				rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/front-desk/last-answer", "", auth)
				assertMatchesGolden(t, "getFrontDeskLastAnswer", rec.Body.Bytes(), "a-daemon-whose-front-desk-is-running/getFrontDeskLastAnswer.json")

				rec = doReq(tc.handler, http.MethodPost, tc.prefix+"/front-desk/turn", `{"marker":"desk trigger 00000000-0000-4000-8000-00000000fd03"}`, auth)
				assertMatchesGolden(t, "getFrontDeskTurn", rec.Body.Bytes(), "a-daemon-whose-front-desk-is-running/getFrontDeskTurn.json")

				rec = doReq(tc.handler, http.MethodPost, tc.prefix+"/front-desk/submit", `{}`, auth)
				assertMatchesGolden(t, "submitFrontDesk", rec.Body.Bytes(), "a-daemon-whose-front-desk-is-running/submitFrontDesk.json")

				rec = doReq(tc.handler, http.MethodPost, tc.prefix+"/front-desk/prompt", `{"text":"What is ready for dev?"}`, auth)
				assertMatchesGolden(t, "promptFrontDesk", rec.Body.Bytes(), "a-daemon-whose-front-desk-is-running/promptFrontDesk.json")

				// Named agents routes
				rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/named-agents", "", auth)
				assertMatchesGolden(t, "listNamedAgents", rec.Body.Bytes(), "a-daemon-whose-named-agent-is-running/listNamedAgents.json")

				rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/named-agents/ui-builder/last-answer", "", auth)
				assertMatchesGolden(t, "getNamedAgentLastAnswer", rec.Body.Bytes(), "a-daemon-whose-named-agent-is-running/getNamedAgentLastAnswer.json")

				rec = doReq(tc.handler, http.MethodPost, tc.prefix+"/named-agents/ui-builder/prompt", `{"text":"Pitch a calmer header."}`, auth)
				assertMatchesGolden(t, "promptNamedAgent", rec.Body.Bytes(), "a-daemon-whose-named-agent-is-running/promptNamedAgent.json")

				// Named agent validation errors
				rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/named-agents/BAD_NAME/last-answer", "", auth)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("expected 400 for invalid named agent name, got %d", rec.Code)
				}
				rec = doReq(tc.handler, http.MethodGet, tc.prefix+"/named-agents/missing/last-answer", "", auth)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("expected 404 for unknown named agent, got %d", rec.Code)
				}
			}
		})
	}
}

func TestAPIUnwiredAgentsAndCommandWebSockets(t *testing.T) {
	api := NewProjectsAPI(nil)

	// Unwired agents match golden masters verbatim.
	for _, tc := range []struct {
		method, path, body, golden string
	}{
		{http.MethodPost, "/agents", `{"scope":"REPOSITORY","surface":"project.work"}`, "a-daemon-whose-agents-are-not-wired-yet/launchAgent.json"},
		{http.MethodGet, "/agents/available", "", "a-daemon-whose-agents-are-not-wired-yet/listAvailableAgents.json"},
		{http.MethodPost, "/agents/sign-in", `{"agentType":"CLAUDE"}`, "a-daemon-whose-agents-are-not-wired-yet/openAgentSignIn.json"},
	} {
		// Wire commands only, leaving agents nil.
		reg := commands.NewCommandRegistry(t.TempDir(), time.Second)
		store := commands.NewCommandStore()
		svc := commands.NewCommandService(store, reg, commands.NewCommandLifecycleService(store, nil), commands.NewCommandLogService(store, nil), &daemonProjectContext{projectID: "p", repoName: "r"}, noDeclaredActions{})
		api.WireCommands(svc, reg, &daemonProjectContext{projectID: "p", repoName: "r"})

		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: expected 503, got %d", tc.method, tc.path, rec.Code)
		}
		assertMatchesGolden(t, tc.path, rec.Body.Bytes(), tc.golden)
	}

	// WS /terminal/commands/{id} and WS /chat/commands/{id} delegate to CommandSockets.
	srv := httptest.NewServer(api)
	defer srv.Close()

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/terminal/commands/not-running", commands.TerminalGone},
		{"/chat/commands/not-running", commands.ChatGone},
	} {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + tc.path
		conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
		if err != nil {
			t.Fatalf("dial %s: %v", wsURL, err)
		}
		_, data, err := conn.Read(context.Background())
		_ = conn.Close(websocket.StatusNormalClosure, "")
		if err != nil {
			t.Fatalf("read %s: %v", wsURL, err)
		}
		if string(data) != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.path, string(data), tc.want)
		}
	}
}

func TestAPIErrorPathsAndEdgeCases(t *testing.T) {
	doReq := func(handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Completely unwired API returns 503 on commands, ws, front-desk, named-agents, and 404 elsewhere.
	unwired := NewProjectsAPI(nil)
	unwired.WireSessions(nil)
	unwired.WireSessionKeys(nil)
	unwired.CommandsChanged()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/terminal/commands/abc", http.StatusServiceUnavailable},
		{http.MethodGet, "/commands", http.StatusServiceUnavailable},
		{http.MethodGet, "/agents", http.StatusServiceUnavailable},
		{http.MethodGet, "/front-desk/last-answer", http.StatusServiceUnavailable},
		{http.MethodGet, "/named-agents", http.StatusServiceUnavailable},
		{http.MethodGet, "/nope", http.StatusNotFound},
	} {
		if rec := doReq(unwired, tc.method, tc.path, ""); rec.Code != tc.want {
			t.Fatalf("unwired %s %s: got %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}

	// Wire front-desk and named-agents without commands -> 503 commands not available.
	fdOnly := NewProjectsAPI(nil)
	fdOnly.WireFrontDesk(NewFrontDeskInbox(nil, newFakeDeskSession(), nil, &syncScheduler{}, nil))
	fdOnly.WireNamedAgents(NewNamedAgentHost(nil, newFakeDeskSession(), nil, &syncScheduler{}, nil))
	if rec := doReq(fdOnly, http.MethodGet, "/front-desk/last-answer", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for front-desk without commands, got %d", rec.Code)
	}
	if rec := doReq(fdOnly, http.MethodGet, "/named-agents", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for named-agents without commands, got %d", rec.Code)
	}

	// Full fixture runtime for all route error branches.
	rt, err := NewFixtureRuntime(Config{
		ProjectID:               "proj-err",
		RepoName:                "repo-err",
		SessionCredentialsGrace: 0,
	}, WithWorkspaceDir(t.TempDir()), WithActions(fixtureActions{}))
	if err != nil {
		t.Fatalf("NewFixtureRuntime: %v", err)
	}
	defer func() { _ = rt.Close(context.Background()) }()
	rt.Credentials().Replace(SessionCredentials{Credentials: []Credential{}}) // per-session mode, missing DeskAgentsKey
	rt.api.WireAgents(rt.api.agentLaunch, rt.api.agentSessions, nil, nil, "v1", "by")
	h := rt.APIHandler()

	// Seed a command with AgentLaunchRecord (valid JSON) and FinishedAt.
	now := time.Now().UTC()
	fin := now.Add(time.Second)
	exitZero := 0
	rt.Store().Put(commands.Command{
		ID:                "cmd-rec",
		Kind:              commands.CommandKindTerminal,
		Status:            commands.CommandStatusExited,
		ExitCode:          &exitZero,
		LaunchedAt:        now,
		FinishedAt:        &fin,
		AgentLaunchRecord: `{"model":"sonnet"}`,
		AgentSessions: []commands.AgentSessionRef{
			{SessionID: "s1", Source: commands.AgentSessionSourcePinned, RecordedAt: now},
		},
	})
	rt.SessionStore().Replace([]string{"s1"}, []codingagents.SessionStat{{CommandID: "cmd-rec", SessionID: "s1", MessageCount: 3}})
	rt.api.WireSessionKeys(func(id string) string {
		if id == "cmd-rec" {
			return "agent:helper"
		}
		return ""
	})
	rt.api.CommandsChanged()

	for _, tc := range []struct {
		name, method, path, body string
		want                     int
	}{
		// /commands
		{"cmd delete 405", http.MethodDelete, "/commands", "", http.StatusMethodNotAllowed},
		{"cmd launch bad json", http.MethodPost, "/commands", "{bad", http.StatusBadRequest},
		{"cmd launch missing actionId", http.MethodPost, "/commands", `{}`, http.StatusBadRequest},
		{"cmd launch unknown action", http.MethodPost, "/commands", `{"actionId":"nope"}`, http.StatusBadRequest},
		{"cmd launch ok", http.MethodPost, "/commands", `{"actionId":"check"}`, http.StatusOK},
		{"cmd list bad status", http.MethodGet, "/commands?status=BOGUS", "", http.StatusBadRequest},
		{"cmd actions 405", http.MethodPost, "/commands/actions", "{}", http.StatusMethodNotAllowed},
		{"cmd get 405", http.MethodPost, "/commands/cmd-rec", "{}", http.StatusMethodNotAllowed},
		{"cmd get not found", http.MethodGet, "/commands/missing", "", http.StatusNotFound},
		{"cmd get ok with record", http.MethodGet, "/commands/cmd-rec", "", http.StatusOK},
		{"cmd log 405", http.MethodPost, "/commands/cmd-rec/log", "{}", http.StatusMethodNotAllowed},
		{"cmd log bad sev", http.MethodGet, "/commands/cmd-rec/log?severity=NOPE", "", http.StatusBadRequest},
		{"cmd log bad chan", http.MethodGet, "/commands/cmd-rec/log?channel=NOPE", "", http.StatusBadRequest},
		{"cmd log not found", http.MethodGet, "/commands/missing/log", "", http.StatusNotFound},
		{"cmd term 405", http.MethodGet, "/commands/cmd-rec/terminate", "", http.StatusMethodNotAllowed},
		{"cmd term not found", http.MethodPost, "/commands/missing/terminate", "{}", http.StatusNotFound},
		{"cmd unknown verb", http.MethodGet, "/commands/cmd-rec/bogus", "", http.StatusNotFound},

		// /agents
		{"agents delete 405", http.MethodDelete, "/agents", "", http.StatusMethodNotAllowed},
		{"agents available 405", http.MethodPost, "/agents/available", "{}", http.StatusMethodNotAllowed},
		{"agents available nil defaults", http.MethodGet, "/agents/available", "", http.StatusOK},
		{"agents get 405", http.MethodGet, "/agents", "", http.StatusMethodNotAllowed},
		{"agents bad json", http.MethodPost, "/agents", "{bad", http.StatusBadRequest},
		{"agents bad scope", http.MethodPost, "/agents", `{"scope":"NOPE"}`, http.StatusBadRequest},
		{"agents bad surface", http.MethodPost, "/agents", `{"surface":"no.such.surface"}`, http.StatusBadRequest},
		{"agents bad mode", http.MethodPost, "/agents", `{"mode":"NOPE"}`, http.StatusBadRequest},
		{"agents bad type", http.MethodPost, "/agents", `{"agentType":"NOPE"}`, http.StatusBadRequest},
		{"agents missing cred", http.MethodPost, "/agents", `{"scope":"REPOSITORY","mode":"INTERACTIVE","surface":"project.work","agentType":"CLAUDE"}`, http.StatusServiceUnavailable},
		{"agents sign-in 405", http.MethodGet, "/agents/sign-in", "", http.StatusMethodNotAllowed},
		{"agents sign-in bad json", http.MethodPost, "/agents/sign-in", "{bad", http.StatusBadRequest},
		{"agents sign-in bad type", http.MethodPost, "/agents/sign-in", `{"agentType":"NOPE"}`, http.StatusBadRequest},
		{"agents sign-in ok or conflict", http.MethodPost, "/agents/sign-in", `{"agentType":"CLAUDE"}`, http.StatusOK},
		{"agent-sessions 405", http.MethodPost, "/agent-sessions", "{}", http.StatusMethodNotAllowed},
		{"agent-sessions ok", http.MethodGet, "/agent-sessions", "", http.StatusOK},

		// /front-desk/* (no desk kept)
		{"fd last-answer 405", http.MethodPost, "/front-desk/last-answer", "", http.StatusMethodNotAllowed},
		{"fd last-answer 404", http.MethodGet, "/front-desk/last-answer", "", http.StatusNotFound},
		{"fd submit 405", http.MethodGet, "/front-desk/submit", "", http.StatusMethodNotAllowed},
		{"fd submit 409", http.MethodPost, "/front-desk/submit", "{}", http.StatusConflict},
		{"fd turn 405", http.MethodGet, "/front-desk/turn", "", http.StatusMethodNotAllowed},
		{"fd turn bad json", http.MethodPost, "/front-desk/turn", "{bad", http.StatusBadRequest},
		{"fd turn missing marker", http.MethodPost, "/front-desk/turn", `{}`, http.StatusBadRequest},
		{"fd turn 404", http.MethodPost, "/front-desk/turn", `{"marker":"m"}`, http.StatusNotFound},
		{"fd prompt 405", http.MethodGet, "/front-desk/prompt", "", http.StatusMethodNotAllowed},
		{"fd prompt bad json", http.MethodPost, "/front-desk/prompt", "{bad", http.StatusBadRequest},
		{"fd prompt missing text", http.MethodPost, "/front-desk/prompt", `{}`, http.StatusBadRequest},
		{"fd prompt 409", http.MethodPost, "/front-desk/prompt", `{"text":"hi"}`, http.StatusConflict},

		// /named-agents/*
		{"na list 405", http.MethodPost, "/named-agents", "", http.StatusMethodNotAllowed},
		{"na prompt 405", http.MethodGet, "/named-agents/ui/prompt", "", http.StatusMethodNotAllowed},
		{"na last-answer 405", http.MethodPost, "/named-agents/ui/last-answer", "", http.StatusMethodNotAllowed},
		{"na prompt bad json", http.MethodPost, "/named-agents/ui/prompt", "{bad", http.StatusBadRequest},
		{"na prompt missing text", http.MethodPost, "/named-agents/ui/prompt", `{}`, http.StatusBadRequest},
		{"na prompt 404", http.MethodPost, "/named-agents/ui/prompt", `{"text":"hi"}`, http.StatusNotFound},
	} {
		rec := doReq(h, tc.method, tc.path, tc.body)
		if tc.name == "agents sign-in ok or conflict" {
			// Accept 200 or 409 depending on whether claude binary is installed/signed in.
			if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
				t.Fatalf("%s: got %d (%s)", tc.name, rec.Code, rec.Body.String())
			}
			continue
		}
		if rec.Code != tc.want {
			t.Fatalf("%s (%s %s): got %d, want %d (body=%s)", tc.name, tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}

	// writeDomainError branches.
	for _, tc := range []struct {
		err  error
		want int
	}{
		{&AwaitingSessionCredentialsError{Key: "k"}, http.StatusServiceUnavailable},
		{&MissingSessionCredentialError{Key: "k"}, http.StatusServiceUnavailable},
		{codingagents.NewAgentNotSignedInError(codingagents.AgentTypeClaude), http.StatusConflict},
		{commands.ErrCommandNotFound, http.StatusNotFound},
		{commands.NewInvalidCommandRequestError("bad"), http.StatusBadRequest},
		{commands.ErrCheckoutUnavailable, http.StatusServiceUnavailable},
		{errors.New("boom"), http.StatusInternalServerError},
	} {
		rec := httptest.NewRecorder()
		rt.api.writeDomainError(rec, "/test", tc.err)
		if rec.Code != tc.want {
			t.Fatalf("writeDomainError(%v): got %d, want %d", tc.err, rec.Code, tc.want)
		}
	}

	// writePromptOutcome PromptFull -> 429.
	rec := httptest.NewRecorder()
	writePromptOutcome(rec, PromptOutcome{Kind: PromptFull}, "not running", "full")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for PromptFull, got %d", rec.Code)
	}

	// readJSONObject edge cases: nil body, empty body, read error, too large.
	if obj, err := readJSONObject(&http.Request{Body: nil}); err != nil || len(obj) != 0 {
		t.Fatalf("nil body: got %v, %v", obj, err)
	}
	if obj, err := readJSONObject(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("   "))); err != nil || len(obj) != 0 {
		t.Fatalf("blank body: got %v, %v", obj, err)
	}
	reqErr := httptest.NewRequest(http.MethodPost, "/", iotest.ErrReader(errors.New("read fail")))
	if _, err := readJSONObject(reqErr); err == nil {
		t.Fatalf("expected read error")
	}
	big := strings.NewReader(strings.Repeat("a", int(httpapi.DefaultMaxBodyBytes)+2))
	if _, err := readJSONObject(httptest.NewRequest(http.MethodPost, "/", big)); err == nil {
		t.Fatalf("expected too large error")
	}

	// parseAgentLaunchRequest valid values for all scopes/modes.
	for _, scope := range []string{"ACTIONS", "REPOSITORY", "PROJECT"} {
		for _, mode := range []string{"CHAT", "INTERACTIVE"} {
			if _, err := parseAgentLaunchRequest(map[string]any{"scope": scope, "mode": mode}); err != nil {
				t.Fatalf("unexpected error for %s/%s: %v", scope, mode, err)
			}
		}
	}
	// formatInstant zero value.
	if formatInstant(time.Time{}) != "" {
		t.Fatalf("expected empty string for zero time")
	}
	// parseNamedAgentPath edge cases.
	if _, _, ok := parseNamedAgentPath("/named-agents/no-slash"); ok {
		t.Fatalf("expected false without trailing slash")
	}
	if _, _, ok := parseNamedAgentPath("/other/foo/prompt"); ok {
		t.Fatalf("expected false for wrong prefix")
	}
	// toProjectAgentSessionNode with nested child and nil subagents.
	node := toProjectAgentSessionNode(codingagents.AgentSessionNodeDTO{
		SessionID:       "parent",
		NewestCommandID: "cmd-rec",
		Children:        []codingagents.AgentSessionNodeDTO{{SessionID: "child"}},
	}, func(string) string { return "k1" })
	if len(node.Children) != 1 || node.Children[0].SessionKey != "" || node.SessionKey != "k1" || node.Subagents == nil {
		t.Fatalf("unexpected session node conversion: %+v", node)
	}
	// parseOptionalSeverity / parseOptionalChannel with valid values.
	if _, err := parseOptionalSeverity("INFO"); err != nil {
		t.Fatalf("unexpected severity error: %v", err)
	}
	if _, err := parseOptionalChannel("OUTPUT"); err != nil {
		t.Fatalf("unexpected channel error: %v", err)
	}
}
