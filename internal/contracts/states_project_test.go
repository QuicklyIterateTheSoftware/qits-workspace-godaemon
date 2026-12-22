package contracts_test

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/projectmode"
)

// Project provider state names matching qits-projects-daemon's ProviderStates.java.
const (
	pjHarnessesProbed       = "a daemon whose harnesses were probed"
	pjAgentsNotWiredYet     = "a daemon whose agents are not wired yet"
	pjFrontDeskRunning      = "a daemon whose front desk is running"
	pjNamedAgentRunning     = "a daemon whose named agent is running"
	pjRanOneCommand         = "a daemon that ran one command"
	pjDroveOneAgentSession  = "a daemon that drove one agent session"
	pjWaitingForCredentials = "a daemon waiting for session credentials"
)

// Project state constants matching qits-projects-daemon's ProviderStates.java.
const (
	pjProjectID          = "00000000-0000-4000-8000-000000000001"
	pjAPIToken           = "daemon-api-token"
	pjImageVersion       = "2026.1001.120000"
	pjRepoName           = "qits-qits"
	pjRanCommandID       = "00000000-0000-4000-8000-00000000c001"
	pjAgentCommandID     = "00000000-0000-4000-8000-00000000a001"
	pjAgentSessionID     = "00000000-0000-4000-8000-00000000a002"
	pjFrontDeskCommandID = "00000000-0000-4000-8000-00000000fd01"
	pjFrontDeskSessionID = "00000000-0000-4000-8000-00000000fd02"
	pjNamedAgentName     = "ui-builder"
	pjNamedAgentSurface  = "project.ui-builder"
	pjNamedAgentCmdID    = "00000000-0000-4000-8000-00000000ab01"
	pjNamedAgentSessID   = "00000000-0000-4000-8000-00000000ab02"
)

var pjFrontDeskTranscript = []string{
	`{"type":"user","sessionId":"` + pjFrontDeskSessionID + `","timestamp":"2026-10-01T12:00:00.000Z","message":{"role":"user","content":"What is ready for dev? (desk trigger 00000000-0000-4000-8000-00000000fd03, a to b)"}}`,
	`{"type":"assistant","sessionId":"` + pjFrontDeskSessionID + `","timestamp":"2026-10-01T12:00:05.000Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Two tickets are ready for dev: qits-1 and qits-2."}]}}`,
}

var pjNamedAgentTranscript = []string{
	`{"type":"user","sessionId":"` + pjNamedAgentSessID + `","timestamp":"2026-11-13T12:00:00.000Z","message":{"role":"user","content":"Pitch a calmer header."}}`,
	`{"type":"assistant","sessionId":"` + pjNamedAgentSessID + `","timestamp":"2026-11-13T12:00:07.000Z","message":{"role":"assistant","content":[{"type":"text","text":"Pitched one snapshot: the header without its banner."}]}}`,
}

var projectStateNames = map[string]bool{
	pjHarnessesProbed:       true,
	pjAgentsNotWiredYet:     true,
	pjFrontDeskRunning:      true,
	pjNamedAgentRunning:     true,
	pjRanOneCommand:         true,
	pjDroveOneAgentSession:  true,
	pjWaitingForCredentials: true,
}

func isProjectState(name string) bool { return projectStateNames[name] }

func pjBaseParams() map[string]string {
	return map[string]string{
		"projectId": pjProjectID,
		"apiToken":  pjAPIToken,
	}
}

func pjProbedHarnesses() []codingagents.HarnessCapabilities {
	return []codingagents.HarnessCapabilities{
		{
			Harness:          codingagents.AgentTypeClaude,
			HarnessVersion:   "2.1.0 (Claude Code)",
			Models:           append([]string(nil), codingagents.ClaudeModels...),
			ModelsEnumerated: false,
			EffortSupported:  true,
			EffortLevels:     append([]string(nil), codingagents.ClaudeEffortLevels...),
			Authenticated:    true,
			AuthDetail:       "Signed in.",
			ProbeFailed:      false,
			ProbeDetail:      "",
		},
		codingagents.ShippedHarnessCapabilities(codingagents.AgentTypeKimi, "kimi is not installed in this image"),
	}
}

type pjDeclaredActions struct {
	actions []commands.ResolvedAction
}

func (a pjDeclaredActions) Resolve(id string) (commands.ResolvedAction, bool) {
	for _, act := range a.actions {
		if act.ID == id {
			return act, true
		}
	}
	return commands.ResolvedAction{}, false
}

func (a pjDeclaredActions) Actions() []commands.ResolvedAction {
	return append([]commands.ResolvedAction(nil), a.actions...)
}

type pjProjectContext struct {
	projectID string
	repoName  string
}

func (c pjProjectContext) ProjectID() string  { return c.projectID }
func (c pjProjectContext) RepoName() string   { return c.repoName }
func (c pjProjectContext) Branch() string     { return "main" }
func (c pjProjectContext) CommitHash() string { return "0123456" }

type pjFakeDeskSession struct {
	running map[string]bool
	states  map[string]string
}

func (s pjFakeDeskSession) Running(commandID string) bool { return s.running[commandID] }
func (s pjFakeDeskSession) ActivityState(commandID string) (string, bool) {
	st, ok := s.states[commandID]
	return st, ok
}
func (s pjFakeDeskSession) Send(commandID, _ string) commands.GuardedInput {
	if s.running[commandID] {
		return commands.GuardedInputWritten
	}
	return commands.GuardedInputNotRunning
}
func (s pjFakeDeskSession) Submit(commandID string) bool   { return s.running[commandID] }
func (s pjFakeDeskSession) HasDraft(string) bool           { return false }

type pjNoopScheduler struct{}

func (pjNoopScheduler) Schedule(func(), time.Duration) {}
func (pjNoopScheduler) Shutdown()                      {}

func startProjectState(t testing.TB, state string) (http.Handler, map[string]string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "qits-pj-contract-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if state == pjAgentsNotWiredYet {
		api := projectmode.NewProjectsAPI(nil)
		store := commands.NewCommandStore()
		reg := commands.NewCommandRegistry(dir, 2*time.Second)
		pctx := pjProjectContext{projectID: pjProjectID, repoName: pjRepoName}
		svc := commands.NewCommandService(
			store,
			reg,
			commands.NewCommandLifecycleService(store, nil),
			commands.NewCommandLogService(store, nil),
			pctx,
			pjDeclaredActions{},
		)
		api.WireCommands(svc, reg, pctx)
		t.Cleanup(reg.TerminateAll)
		return api, pjBaseParams()
	}

	cfg := projectmode.Config{
		ProjectID:               pjProjectID,
		RepoName:                pjRepoName,
		APIToken:                pjAPIToken,
		APIBasePath:             "/projects/container/" + pjProjectID,
		ImageVersion:            pjImageVersion,
		SessionCredentialsGrace: 5 * time.Minute,
	}
	opts := []projectmode.RuntimeOption{
		projectmode.WithWorkspaceDir(dir),
		projectmode.WithClock(func() int64 { return 0 }),
	}
	if state == pjRanOneCommand {
		opts = append(opts, projectmode.WithActions(pjDeclaredActions{
			actions: []commands.ResolvedAction{{
				ID:            "check",
				Name:          "Check",
				ExecuteScript: "true",
				Interactive:   false,
			}},
		}))
	}
	rt, err := projectmode.NewFixtureRuntime(cfg, opts...)
	if err != nil {
		t.Fatalf("NewFixtureRuntime(%s): %v", state, err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	rt.WireFixtureCapabilities(pjProbedHarnesses(), pjImageVersion, "project-agent/"+pjProjectID)

	params := pjBaseParams()
	switch state {
	case pjHarnessesProbed, pjWaitingForCredentials:
		return rt.APIHandler(), params

	case pjFrontDeskRunning:
		sess := pjFakeDeskSession{
			running: map[string]bool{pjFrontDeskCommandID: true},
			states:  map[string]string{pjFrontDeskCommandID: projectmode.AgentStateIdle},
		}
		rt.WireFixtureFrontDesk(projectmode.NewFrontDeskInbox(
			func() (string, bool) { return pjFrontDeskCommandID, true },
			sess,
			func(id string) []string {
				if id == pjFrontDeskCommandID {
					return pjFrontDeskTranscript
				}
				return nil
			},
			pjNoopScheduler{},
			func() int64 { return 0 },
		))
		return rt.APIHandler(), params

	case pjNamedAgentRunning:
		params["name"] = pjNamedAgentName
		cmdID := pjNamedAgentCmdID
		sessID := pjNamedAgentSessID
		surface := pjNamedAgentSurface
		sess := pjFakeDeskSession{
			running: map[string]bool{cmdID: true},
			states:  map[string]string{cmdID: projectmode.AgentStateIdle},
		}
		rt.SeedSessions(
			projectmode.Sessions{Sessions: []projectmode.Session{{
				Key:     "agent:" + pjNamedAgentName,
				Surface: &surface,
				State:   projectmode.DesiredRunning,
			}}},
			[]projectmode.ReportedSession{{
				Key:       "agent:" + pjNamedAgentName,
				State:     projectmode.ReportedRunning,
				CommandID: &cmdID,
				SessionID: &sessID,
			}},
		)
		rt.WireFixtureNamedAgents(projectmode.NewNamedAgentHost(
			rt.SessionKeeper().NamedAgents,
			sess,
			func(id string) []string {
				if id == cmdID {
					return pjNamedAgentTranscript
				}
				return nil
			},
			pjNoopScheduler{},
			func() int64 { return 0 },
		))
		return rt.APIHandler(), params

	case pjRanOneCommand:
		params["commandId"] = pjRanCommandID
		launchedAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
		finishedAt := time.Date(2026, 10, 1, 12, 0, 3, 0, time.UTC)
		exitZero := 0
		ran := commands.Command{
			ID:            pjRanCommandID,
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
		// Wire ProjectsAPI directly with pjProjectContext (branch="main", commitHash="0123456")
		// to match qits-projects-daemon's ContractSeams.startApiWithCommands.
		api := projectmode.NewProjectsAPI(nil)
		store := commands.NewCommandStore()
		store.Put(ran)
		logBuf := store.Log(pjRanCommandID)
		logBuf.Append(commands.CommandLogLine{Sequence: 1, Channel: commands.LogChannelOutput, Content: "Checking qits-qits", Timestamp: launchedAt.Add(1 * time.Second)})
		logBuf.Append(commands.CommandLogLine{Sequence: 2, Channel: commands.LogChannelOutput, Content: "All checks passed", Timestamp: launchedAt.Add(2 * time.Second)})
		logBuf.Append(commands.CommandLogLine{Sequence: 3, Channel: commands.LogChannelOutput, Content: "Done", Timestamp: launchedAt.Add(3 * time.Second)})
		reg := commands.NewCommandRegistry(dir, 2*time.Second)
		pctx := pjProjectContext{projectID: pjProjectID, repoName: pjRepoName}
		actions := pjDeclaredActions{
			actions: []commands.ResolvedAction{{
				ID:            "check",
				Name:          "Check",
				ExecuteScript: "true",
				Interactive:   false,
			}},
		}
		svc := commands.NewCommandService(
			store,
			reg,
			commands.NewCommandLifecycleService(store, nil),
			commands.NewCommandLogService(store, nil),
			pctx,
			actions,
		)
		api.WireCommands(svc, reg, pctx)
		t.Cleanup(reg.TerminateAll)
		return api, params

	case pjDroveOneAgentSession:
		launchedAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
		finishedAt := time.Date(2026, 10, 1, 12, 30, 0, 0, time.UTC)
		exitZero := 0
		agent := commands.Command{
			ID:           pjAgentCommandID,
			Kind:         commands.CommandKindTerminal,
			Branch:       "main",
			CommitHash:   "0123456",
			ActionName:   "Claude",
			Status:       commands.CommandStatusExited,
			ExitCode:     &exitZero,
			Interactive:  true,
			AgentType:    string(codingagents.AgentTypeClaude),
			AgentSurface: "project.work",
			LaunchedAt:   launchedAt,
			FinishedAt:   &finishedAt,
			AgentSessions: []commands.AgentSessionRef{{
				SessionID:  pjAgentSessionID,
				Source:     commands.AgentSessionSourcePinned,
				RecordedAt: launchedAt.Add(1 * time.Second),
			}},
		}
		rt.Store().Put(agent)
		rt.SessionStore().Replace([]string{pjAgentSessionID}, []codingagents.SessionStat{{
			CommandID:       pjAgentCommandID,
			SessionID:       pjAgentSessionID,
			MessageCount:    12,
			FirstTimestamp:  launchedAt,
		}})
		return rt.APIHandler(), params

	default:
		t.Fatalf("unknown project provider state %q", state)
		return nil, nil
	}
}
