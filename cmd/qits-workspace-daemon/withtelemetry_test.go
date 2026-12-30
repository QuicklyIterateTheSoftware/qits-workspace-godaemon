package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/startup"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/withtelemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

// testProgram makes the test binary one of the programs that the tests start.
const testProgram = "QITS_TEST_PROGRAM"

// testHome is the home of every test here, and callersHome the one from before, for the go command.
var testHome, callersHome string

// leaveTheRealHome keeps the tests off the credential volume: in an agent's container the environment names the real one
// and qits-egress, so a daemon that a test runs would work on the logins of all agents of the node (qits-5828).
func leaveTheRealHome() (tidy func(), err error) {
	dir, err := os.MkdirTemp("", "qits-workspace-daemon-test-")
	if err != nil {
		return nil, err
	}
	testHome, callersHome = dir, os.Getenv("HOME")
	for name, value := range map[string]string{workspacemode.EnvEgressProxy: "", workspacemode.EnvClaudeMount: dir,
		"HOME": dir, "CLAUDE_CONFIG_DIR": filepath.Join(dir, ".claude")} {
		if err := os.Setenv(name, value); err != nil {
			return nil, err
		}
	}
	return func() { _ = os.RemoveAll(dir) }, nil
}

// It looks at the variables only, so that it is harmless without leaveTheRealHome.
func TestTheTestsLeaveTheRealHome(t *testing.T) {
	cfg := workspacemode.LoadConfigFromEnv()
	if cfg.EgressProxy != "" {
		t.Error("the tests reach qits-egress")
	}
	for name, dir := range map[string]string{workspacemode.EnvClaudeMount: cfg.ClaudeMount, "HOME": os.Getenv("HOME"),
		"CLAUDE_CONFIG_DIR": os.Getenv("CLAUDE_CONFIG_DIR")} {
		if testHome == "" || (dir != testHome && filepath.Dir(dir) != testHome) {
			t.Errorf("%s is %q", name, dir)
		}
	}
}

// TestMain makes the test binary the command, or a program, as it is called.
func TestMain(m *testing.M) {
	if os.Getenv(asDaemon) == "1" {
		main()
	}
	if filepath.Base(os.Args[0]) == withtelemetry.Name {
		main()
		return
	}
	switch os.Getenv(testProgram) {
	case "":
		startRoot = "/nonexistent" // qits-5438: no line of start times, whose numbers differ from run to run
		os.Unsetenv(startup.Variable)
		tidy, err := leaveTheRealHome()
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		code := m.Run()
		tidy()
		os.Exit(code)
	case "service": // telemetry as our Go services have it
		ctx := context.Background()
		stop, err := telemetry.Setup(ctx, telemetry.Options{Tokens: serviceToken{}})
		if err != nil {
			os.Exit(4)
		}
		telemetry.Logger("x").Info("a service's log", "note", "password=planted-secret")
		_, span := otel.Tracer("x").Start(ctx, "service")
		span.End()
		if err := stop(ctx); err != nil {
			fmt.Println(err)
			os.Exit(5)
		}
	case "variables":
		for _, name := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "QITS_TELEMETRY_ENDPOINT", "OTEL_SERVICE_NAME", "KEEP"} {
			fmt.Printf("%s=%s\n", name, os.Getenv(name))
		}
	}
}

type serviceToken struct{}

func (serviceToken) Token(context.Context) (string, error) { return "planted-secret-of-a-service", nil }

// workspace runs a workspace's daemon, with a hook port of its own, until while returns.
func workspace(t *testing.T, value string, while func(port string)) (stdout string) {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(free.Addr().(*net.TCPAddr).Port)
	free.Close()
	return runWith(t, modeWorkspace, value, map[string]string{"QITS_WORKSPACE_DAEMON_URL": "ws://127.0.0.1:1/workspaces/daemon/7",
		"QITS_WORKSPACE_DAEMON_GIT_BASE_URL": "", "QITS_WORKSPACE_DAEMON_PROJECT_ID": "p-1", "QITS_WORKSPACE_DAEMON_REPO_NAME": "repo-a",
		"QITS_WORKSPACE_DAEMON_HOOKS_PORT": port, "QITS_WORKSPACE_CLAUDE_MOUNT": t.TempDir()},
		"hook webhook listening", func() { while(port) })
}

// command is qits-with-telemetry in an environment that has nothing of this process's.
func command(t *testing.T, port string, environ []string, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, withtelemetry.Name)
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(link, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + dir, "GIT_CEILING_DIRECTORIES=/",
		"GOCOVERDIR=" + t.TempDir(), // or a test binary built for coverage warns on stderr
		"QITS_WORKSPACE_DAEMON_HOOKS_PORT=" + port, "QITS_AGENT_ID=agent-1", "QITS_WORK_ID=qits-5126"}, environ...)
	return cmd
}

// listening are the ports on which this process listens.
func listening(t *testing.T) (ports []int) {
	t.Helper()
	mine := map[string]bool{}
	files, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc")
	}
	for _, file := range files {
		to, _ := os.Readlink("/proc/self/fd/" + file.Name())
		if inode, ok := strings.CutPrefix(to, "socket:["); ok {
			mine[strings.TrimSuffix(inode, "]")] = true
		}
	}
	for _, table := range []string{"/proc/self/net/tcp", "/proc/self/net/tcp6"} {
		text, _ := os.ReadFile(table)
		for _, line := range strings.Split(string(text), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "0A" || !mine[fields[9]] {
				continue
			}
			port, _ := strconv.ParseInt(fields[1][strings.LastIndex(fields[1], ":")+1:], 16, 32)
			ports = append(ports, int(port))
		}
	}
	return ports
}

func TestRealProgramsArrive(t *testing.T) {
	r := receiver.New(t, nil)
	program := filepath.Join(t.TempDir(), "program")
	build := exec.Command("go", "build", "-o", program, "./testdata/program")
	build.Env = append(os.Environ(), "HOME="+callersHome) // its caches
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	self, _ := os.Executable()
	said, addresses := "", regexp.MustCompile(`/[0-9a-f]{32}`)
	log := workspace(t, "true", func(port string) {
		before := listening(t)
		if len(before) != 2 { // the receiver's and the hooks'
			t.Errorf("listens on %v before a program is registered", before)
		}
		for _, cmd := range []*exec.Cmd{
			command(t, port, nil, "--service", "plain", program),
			command(t, port, []string{testProgram + "=service", "QITS_DOMAIN=" + receiver.Domain}, "--service=ours", self),
		} {
			out, err := cmd.CombinedOutput()
			said += string(out)
			if err != nil {
				t.Errorf("%v: %s", err, out)
			}
		}
		if after := listening(t); len(after) != 3 || slices.Contains(after, 4317) || slices.Contains(after, 4318) {
			t.Errorf("listens on %v", after)
		}
	})
	r.Without("planted-secret", receiver.Token)
	services := map[string]string{}
	for _, span := range r.Spans() {
		if span.Resource["qits.workspace.program"] == "true" {
			services[span.Name] = span.Resource["service.name"]
			if len(span.TraceID) != 32 || len(span.SpanID) != 16 || span.Resource["qits.agent.id"] != "agent-1" || span.Resource["qits.work.id"] != "qits-5126" {
				t.Errorf("%+v", span)
			}
			if span.Name == "standard" && (span.Reason != "token: ***" || span.Extras != 1 || span.Resource["qits.program.command"] != "program") {
				t.Errorf("%+v", span)
			}
		}
	}
	if len(services) != 2 || services["standard"] != "plain" || services["service"] != "ours" {
		t.Errorf("spans of %v", services)
	}
	logs := 0
	for _, record := range r.Records() {
		if record.Resource["qits.workspace.program"] == "true" {
			logs++
			if record.Message != "a service's log" || record.Attributes["note"] != "password=***" {
				t.Errorf("%+v", record)
			}
		} else if addresses.MatchString(fmt.Sprint(record)) {
			t.Error("the daemon's export has an address")
		}
	}
	if logs != 1 {
		t.Errorf("%d logs", logs)
	}
	if addresses.MatchString(log) || strings.Contains(log, "planted") {
		t.Errorf("the daemon's log tells it: %s", log)
	}
	if strings.Count(said, "\n") != 2 || strings.Count(said, "resource.qits.workspace.id=ws-7 resource.qits.program.launch=") != 2 || addresses.MatchString(said) {
		t.Errorf("the command said %q", said)
	}
}

func TestWithoutTelemetryTheProgramRunsAsItIs(t *testing.T) {
	r := receiver.New(t, nil)
	self, _ := os.Executable()
	workspace(t, "", func(port string) {
		out, err := command(t, port, []string{testProgram + "=variables", "KEEP=x"}, self).CombinedOutput()
		want := "qits-with-telemetry: no telemetry is sent from here; running without\n" +
			"OTEL_EXPORTER_OTLP_ENDPOINT=\nQITS_TELEMETRY_ENDPOINT=\nOTEL_SERVICE_NAME=\nKEEP=x\n"
		if err != nil || string(out) != want {
			t.Errorf("%v %q", err, out)
		}
		if ports := listening(t); len(ports) != 2 {
			t.Errorf("listens on %v", ports)
		}
	})
	if r.Requests() != 0 {
		t.Error("something was sent")
	}
}

// Nothing answers behind the relay, and the program does not notice.
func TestAProgramEndsWithoutTheReceiver(t *testing.T) {
	receiver.Dial(t, func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() })
	self, _ := os.Executable()
	workspace(t, "true", func(port string) {
		begin := time.Now()
		out, err := command(t, port, []string{testProgram + "=service", "QITS_DOMAIN=" + receiver.Domain}, "--quiet", self).CombinedOutput()
		if took := time.Since(begin); err != nil || len(out) != 0 || took > 3*time.Second {
			t.Errorf("%v after %s: %s", err, took, out)
		}
	})
}

func TestTheCommandBecomesTheProgram(t *testing.T) {
	receiver.New(t, nil)
	workspace(t, "true", func(port string) {
		cmd := command(t, port, nil, "--quiet", "sh", "-c", `read line; echo "$line/$1"; exit 42`, "sh", "--quiet")
		cmd.Stdin = strings.NewReader("typed\n")
		out, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 42 || string(out) != "typed/--quiet\n" {
			t.Errorf("%v %q", err, out)
		}

		cmd = command(t, port, nil, "--quiet", "sh", "-c", `trap 'echo interrupted; exit 7' INT; echo $$; while :; do sleep 0.05; done`)
		pipe, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewReader(pipe)
		if pid, _ := lines.ReadString('\n'); strings.TrimSpace(pid) != strconv.Itoa(cmd.Process.Pid) {
			t.Errorf("the program is process %q, not %d", pid, cmd.Process.Pid)
		}
		_ = cmd.Process.Signal(syscall.SIGINT)
		rest, _ := io.ReadAll(lines)
		if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 7 || string(rest) != "interrupted\n" {
			t.Errorf("%v %q", err, rest)
		}
	})
}
