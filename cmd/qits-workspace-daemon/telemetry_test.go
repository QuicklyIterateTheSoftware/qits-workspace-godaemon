package main

import (
	"context"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

// runOnce runs the daemon with its own logger until while returns, and answers its stdout.
func runOnce(t *testing.T, mode, value string, while func()) string {
	t.Helper()
	return runWith(t, mode, value, nil, "daemon idle", while)
}

// runWith is runOnce with more variables; while begins when the log has ready.
func runWith(t *testing.T, mode, value string, environment map[string]string, ready string, while func()) string {
	t.Helper()
	for _, name := range []string{"QITS_WORKSPACE_DAEMON_URL", "QITS_PROJECTS_DAEMON_URL",
		"QITS_WORKSPACE_DAEMON_API_TOKEN", "QITS_PROJECTS_DAEMON_API_TOKEN",
		"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION", "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH",
		"QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION", "QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION_PATH"} {
		t.Setenv(name, "")
	}
	t.Setenv(envMode, mode)
	t.Setenv("QITS_WORKSPACE_DAEMON_WORKSPACE_ID", "ws-7")
	for name, value := range environment {
		t.Setenv(name, value)
	}
	t.Setenv(telemetry.Switch, value)
	if value == "" {
		os.Unsetenv(telemetry.Switch)
	}

	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	stdout, logger, flags, writer := os.Stdout, slog.Default(), log.Flags(), log.Writer()
	os.Stdout = out
	defer func() {
		os.Stdout = stdout
		slog.SetDefault(logger)
		log.SetFlags(flags)
		log.SetOutput(writer)
		out.Close()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int)
	go func() { done <- run(ctx, os.Getenv, nil) }()
	if while != nil {
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if text, _ := os.ReadFile(out.Name()); strings.Contains(string(text), ready) {
				break
			}
			if time.Now().After(end) {
				t.Error("the daemon did not start")
				break
			}
		}
		while()
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("exit code %d", code)
	}
	text, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestTheSwitch(t *testing.T) {
	varying := regexp.MustCompile(`"time":"[^"]*"`)
	r := receiver.New(t, nil)
	off := varying.ReplaceAllString(runOnce(t, modeWorkspace, "", nil), "")
	if !strings.Contains(off, "starting unified agent daemon") {
		t.Fatal(off)
	}
	for _, value := range []string{"false", "1", "TRUE", " true"} {
		if got := varying.ReplaceAllString(runOnce(t, modeWorkspace, value, nil), ""); got != off {
			t.Errorf("%q: the log is\n%s, not\n%s", value, got, off)
		}
	}
	runOnce(t, modeProject, "true", nil)
	runOnce(t, "", "true", nil)
	if r.Requests() != 0 {
		t.Fatalf("%d requests while it is off", r.Requests())
	}

	if got := varying.ReplaceAllString(runOnce(t, modeWorkspace, "true", nil), ""); got != off {
		t.Errorf("on: the log is\n%s, not\n%s", got, off)
	}
	r.Without(receiver.Token)
	records := r.Records()
	if len(records) != strings.Count(off, "\n") {
		t.Errorf("%d records for %d lines", len(records), strings.Count(off, "\n"))
	}
	if records[0].Message != "starting unified agent daemon" || records[0].Resource["qits.workspace.id"] != "ws-7" {
		t.Errorf("first %v", records[0])
	}
	if got := r.Bearers(); !slices.Equal(got, []string{"Bearer " + receiver.Token}) {
		t.Errorf("%d requests, or another bearer", len(got))
	}
}

func TestTheSwitchOfTheSpans(t *testing.T) {
	r := receiver.New(t, nil)
	// No git host is configured, so no checkout is touched, and no one answers at the control socket.
	environment := map[string]string{"QITS_WORKSPACE_DAEMON_URL": "ws://user:planted-secret@127.0.0.1:1/x",
		"QITS_WORKSPACE_DAEMON_GIT_BASE_URL": "", "QITS_WORKSPACE_DAEMON_REPO_NAME": "repo-a",
		"QITS_WORKSPACE_DAEMON_HOOKS_PORT": "0", "QITS_WORKSPACE_CLAUDE_MOUNT": t.TempDir()}
	once := func(value string) string {
		return runWith(t, modeWorkspace, value, environment, "initial dial failed", func() {})
	}
	off := once("")
	if n := r.Requests(); n != 0 {
		t.Fatalf("%d requests while it is off", n)
	}
	for _, mode := range []string{modeProject, ""} {
		t.Setenv(telemetry.Switch, "true")
		_, out := newLogger(mode, os.Getenv)
		out.stop()
		if out.spans != nil || out.programs != nil {
			t.Errorf("mode %q makes spans", mode)
		}
	}
	if n := r.Requests(); n != 0 {
		t.Fatalf("%d requests without the workspace mode", n)
	}
	on := once("true")
	first := func(log string) string {
		line, _, _ := strings.Cut(log, "\n")
		return regexp.MustCompile(`"time":"[^"]*"`).ReplaceAllString(line, "")
	}
	if strings.Contains(on, "telemetry") || first(on) != first(off) {
		t.Errorf("the log is\n%s, not\n%s", on, off)
	}
	r.Without("planted-secret", receiver.Token, "127.0.0.1")
	reasons := map[string]string{}
	for _, span := range r.Spans() {
		reasons[span.Name] = span.Reason
		if span.Resource["qits.workspace.id"] != "ws-7" || span.Resource["service.name"] != "qits-workspace-godaemon" {
			t.Errorf("sent by %v", span.Resource)
		}
	}
	if len(reasons) != 2 || reasons["provision"] != "not_configured" || reasons["control.connect"] != "connection_failed" {
		t.Errorf("spans %v", reasons)
	}
}

// Whatever the daemon starts sees what it saw before: neither the switch nor a setting of OpenTelemetry.
func TestProgramsSeeNothingOfIt(t *testing.T) {
	receiver.New(t, nil)
	const script = `for v in $(compgen -e); do case $v in OTEL_*|TRACE*|BAGGAGE|` + telemetry.Switch + `) echo "sees $v";; esac; done; echo done`
	outside := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return !strings.HasPrefix(entry, "OTEL_") && !strings.HasPrefix(entry, "TRACE") && !strings.HasPrefix(entry, "BAGGAGE=")
	})
	if len(outside) != 0 {
		t.Skip("this environment has such settings already")
	}
	said := map[string]string{}
	runOnce(t, modeWorkspace, "true", func() {
		said["git"] = workspacemode.GitRun(t.TempDir(), nil, time.Minute, "-c", "alias.x=!bash -c '"+script+"'", "x").Stdout

		agent, err := codingagents.NewLocalProcessExecutor().Exec([]string{"bash", "-c", script}, "", map[string]string{"A": "b"}, time.Minute)
		if err != nil {
			t.Error(err)
		}
		said["agent"] = agent.Stdout

		for name, env := range map[string][]workspacemode.EnvVar{"command": nil, "command with a variable": {{Name: "A", Value: workspacemode.S("b")}}} {
			workspacemode.ExecuteRunCommand(workspacemode.RunCommand{Argv: []string{"bash", "-c", script}, Env: env}, func(m workspacemode.Message) {
				if chunk, ok := m.(workspacemode.CommandChunk); ok {
					said[name] += workspacemode.V(chunk.Text)
				}
			})
		}

		file := filepath.Join(t.TempDir(), "said")
		exited := make(chan struct{})
		if err := commands.NewCommandRegistry(t.TempDir(), time.Second).Spawn("c-1", "{ "+script+"; } > "+file, nil,
			func(string, int, bool) { close(exited) }, nil); err != nil {
			t.Error(err)
			return
		}
		<-exited
		text, _ := os.ReadFile(file)
		said["terminal"] = string(text)
	})
	if len(said) != 5 {
		t.Errorf("only %d programs ran", len(said))
	}
	for name, text := range said {
		if strings.TrimSpace(text) != "done" {
			t.Errorf("%s: %q", name, text)
		}
	}
}

func TestTheDaemonStopsWithAHangingReceiver(t *testing.T) {
	receiver.Dial(t, func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() })
	begin := time.Now()
	out := runOnce(t, modeWorkspace, "true", nil)
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("start and stop took %s", took)
	}
	if !strings.Contains(out, "telemetry failed") {
		t.Error(out)
	}
}
