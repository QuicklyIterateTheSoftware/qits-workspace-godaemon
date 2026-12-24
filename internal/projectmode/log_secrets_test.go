package projectmode

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

// plantedSecret stands for a secret, or for a prompt, where a line of the daemon's log could take it up
// (qits-5124).
const plantedSecret = "hunter2-fake"

type panickingRefresh struct{ *fakeDesk }

func (panickingRefresh) RefreshCredentials() { panic(plantedSecret) }

func TestTheLogHoldsNoPlantedSecret(t *testing.T) {
	var logs bytes.Buffer
	redacted := daemonlog.New(&logs, nil)
	// This mode exports nothing. Its lines are held to the same list all the same, without the redaction.
	observability := receiver.New(t, nil)
	export, _, stop := telemetry.Start(telemetry.Config{Domain: receiver.Domain, Stdout: redacted,
		Token: func() string { return receiver.Token }})
	logger := slog.New(slog.NewMultiHandler(redacted.Handler(), export))
	badURL := "http://user:" + plantedSecret + "@127.0.0.1:1/x"

	// A start that fails, after a preflight that panics.
	store := NewSessionCredentialStore(func() string { return "" }, func() string { return "" }, nil)
	store.logger = logger
	store.Replace(SessionCredentials{Credentials: []Credential{{Key: "agent:ui", Token: "t-" + plantedSecret, Subject: plantedSecret}}})
	desk := newFakeDesk()
	_, desk.nextErr = codingagents.NewLocalProcessExecutor().Exec([]string{"/no/such/claude", "-p", plantedSecret}, "", nil, time.Second)
	if desk.nextErr == nil {
		t.Fatal("started")
	}
	sched := &syncScheduler{}
	keeper := NewSessionKeeper(nil, store, panickingRefresh{desk}, SessionTiming{}, sched, nil, nil, nil)
	keeper.logger = logger
	surface := "project.ui-builder"
	keeper.Apply(Sessions{Sessions: []Session{{Key: "agent:ui", Surface: &surface, State: DesiredRunning}}})
	keeper.Start()
	sched.drainImmediate()

	record := &FrontDeskSessionRecord{path: "/x", owner: "front desk", logger: logger}
	record.warnOnce("read", errors.New(badURL))
	NewProjectsAPI(logger).failed(httptest.NewRequest("GET", "/x", nil), errors.New(badURL))
	NewClaudeTokenPreflight(func() (string, bool) { return "", false },
		func(context.Context, []string, string, map[string]string, time.Duration) TokenExecResult {
			return TokenExecResult{Err: errors.New(plantedSecret)}
		}, "", nil, nil, logger).EnsureFresh(context.Background())
	if _, err := NewRuntime(Config{Warnings: []string{"invalid URL " + badURL}}, WithLogger(logger)); err != nil {
		t.Fatal(err)
	}

	stop()
	observability.Without(plantedSecret, "127.0.0.1", "/no/such/claude")
	if strings.Contains(logs.String(), plantedSecret) {
		t.Errorf("the secret is in the log: %s", &logs)
	}
	for _, want := range []string{"session credentials replaced", "agent:ui", "token preflight panicked", "did not launch session", "/no/such/claude",
		"could not use session record", "API failed", "still stale", "setting ignored"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in the log: %s", want, &logs)
		}
	}
}
