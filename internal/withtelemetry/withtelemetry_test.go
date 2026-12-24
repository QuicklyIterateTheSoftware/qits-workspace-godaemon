package withtelemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/programs"
)

const address = "http://127.0.0.1:41234/0123456789abcdef0123456789abcdef/observability/api/otel"

// call is what one run of the command did.
type call struct {
	code           int
	stdout, stderr string
	path           string
	args, environ  []string
	asked          programs.LaunchRequest
}

// run calls the command against a daemon that answers with answer.
func run(t *testing.T, answer any, environ []string, args ...string) (c call) {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/telemetry/launches" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&c.asked)
		if answer == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer daemon.Close()
	var stdout, stderr bytes.Buffer
	port := daemon.URL[strings.LastIndex(daemon.URL, ":")+1:]
	c.code = Command{
		Args: args, Environ: append([]string{"QITS_WORKSPACE_DAEMON_HOOKS_PORT=" + port}, environ...), Directory: t.TempDir(),
		Stdout: &stdout, Stderr: &stderr,
		Exec: func(path string, args, environ []string) error {
			c.path, c.args, c.environ = path, args, environ[1:]
			return nil
		},
	}.Run()
	c.stdout, c.stderr = stdout.String(), stderr.String()
	return c
}

var good = programs.LaunchAnswer{Address: address, Launch: "ab12", Source: "_workspace/a/b/ws-7/programs", Workspace: "ws-7"}

func TestTheVariables(t *testing.T) {
	c := run(t, good, []string{"KEEP=x", "QITS_AGENT_ID=agent-1", "QITS_WORK_ID=qits-1", "QITS_TELEMETRY_ENDPOINT=https://elsewhere.test"},
		"--service", "shop", "sh", "-c", "secret argument")
	want := []string{"KEEP=x", "QITS_AGENT_ID=agent-1", "QITS_WORK_ID=qits-1",
		"OTEL_EXPORTER_OTLP_ENDPOINT=" + address, "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf", "OTEL_METRICS_EXPORTER=none",
		"QUARKUS_OTEL_EXPORTER_OTLP_ENDPOINT=" + address, "QUARKUS_OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
		"QITS_TELEMETRY_ENDPOINT=" + address, "QITS_OBSERVABILITY_URL=http://127.0.0.1:41234/0123456789abcdef0123456789abcdef",
		"QITS_TELEMETRY_BEARER_ENABLED=false", "OTEL_SERVICE_NAME=shop"}
	if !slices.Equal(c.environ, want) {
		t.Errorf("variables\n%s", strings.Join(c.environ, "\n"))
	}
	if !strings.HasSuffix(c.path, "/sh") || !slices.Equal(c.args, []string{"sh", "-c", "secret argument"}) {
		t.Errorf("%s %q", c.path, c.args)
	}
	if c.asked != (programs.LaunchRequest{Service: "shop", Program: "sh", AgentID: "agent-1", WorkID: "qits-1"}) {
		t.Errorf("%+v", c.asked)
	}
	if c.stderr != "qits-with-telemetry: telemetry on (redacted, but may still hold secrets): "+
		"qits observe query --source _workspace/a/b/ws-7/programs --filter 'resource.qits.program.launch=ab12'\n" {
		t.Error(c.stderr)
	}
}

func TestWhatIsSetStays(t *testing.T) {
	c := run(t, good, []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://user:planted@mine.test", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=grpc",
		"OTEL_SERVICE_NAME=mine", "OTEL_SDK_DISABLED=true", "OTEL_RESOURCE_ATTRIBUTES=a=b", "OTEL_METRICS_EXPORTER=none"}, "sh")
	for _, entry := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://user:planted@mine.test", "OTEL_SERVICE_NAME=mine", "OTEL_SDK_DISABLED=true", "OTEL_RESOURCE_ATTRIBUTES=a=b"} {
		if !slices.Contains(c.environ, entry) {
			t.Errorf("%s is gone", entry)
		}
	}
	if !strings.HasPrefix(c.stderr, "qits-with-telemetry: set already and left as they are: OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_EXPORTER_OTLP_LOGS_PROTOCOL\n") ||
		strings.Contains(c.stderr, "planted") || c.asked.Service != "mine" {
		t.Error(c.stderr, c.asked)
	}
	// A launch within a launch is one of its own.
	c = run(t, good, []string{"OTEL_EXPORTER_OTLP_ENDPOINT=" + strings.ReplaceAll(address, "abcdef", "bbbbbb")}, "--quiet", "sh")
	if !slices.Contains(c.environ, "OTEL_EXPORTER_OTLP_ENDPOINT="+address) || c.stderr != "" {
		t.Error(c.environ, c.stderr)
	}
}

func TestWithoutARelayNothingChanges(t *testing.T) {
	for name, answer := range map[string]any{
		"no relay": nil, "nonsense": "x", "empty": programs.LaunchAnswer{},
		"another host": programs.LaunchAnswer{Address: strings.Replace(address, "127.0.0.1", "evil.test", 1)},
		"a shell":      programs.LaunchAnswer{Address: address, Launch: "'; rm x"},
	} {
		c := run(t, answer, []string{"KEEP=x"}, "sh")
		if c.code != 0 || !slices.Equal(c.environ, []string{"KEEP=x"}) || c.stderr != "qits-with-telemetry: no telemetry is sent from here; running without\n" {
			t.Errorf("%s: %d %q %s", name, c.code, c.environ, c.stderr)
		}
	}
}

func TestTheOptions(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		code int
		says string
	}{
		{nil, 2, "Usage"}, {[]string{"--service"}, 2, "needs a name"}, {[]string{"--servise=planted", "sh"}, 2, "unknown option"},
		{[]string{"no-such-program"}, 127, "not found"}, {[]string{file}, 126, "not executable"}, {[]string{"--quiet=no", "sh"}, 2, "unknown option"},
	} {
		got := run(t, good, nil, c.args...)
		if got.code != c.code || !strings.Contains(got.stderr, c.says) || strings.Contains(got.stderr, "planted") || got.path != "" {
			t.Errorf("%q: %d %s", c.args, got.code, got.stderr)
		}
	}
	if got := run(t, good, nil, "--help"); got.code != 0 || !strings.Contains(got.stdout, "customer data") || got.path != "" {
		t.Errorf("%+v", got)
	}
	if got := run(t, good, nil, "--quiet", "--", "sh", "--service", "x"); !slices.Equal(got.args, []string{"sh", "--service", "x"}) {
		t.Errorf("%q", got.args)
	}
	broken := Command{Args: []string{"sh"}, Environ: []string{"QITS_WORKSPACE_DAEMON_HOOKS_PORT=1"}, Directory: t.TempDir(),
		Stderr: &bytes.Buffer{}, Exec: func(string, []string, []string) error { return errors.New("x") }}
	if got := broken.Run(); got != 126 {
		t.Error(got)
	}
}

func TestTheNameOfTheService(t *testing.T) {
	path := "PATH=" + "/usr/local/bin:/usr/bin:/bin"
	dir := filepath.Join(t.TempDir(), "worktree-of-agent")
	c := Command{Environ: []string{path, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}, Directory: dir}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = c.Environ
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	git("init", "-q", dir)
	if got := c.repository(); got != "worktree-of-agent" {
		t.Errorf("without a remote: %q", got)
	}
	git("-C", dir, "remote", "add", "origin", "https://user:planted@host.test/git/shop-service.git")
	if got := c.repository(); got != "shop-service" {
		t.Errorf("with a remote: %q", got)
	}
	git("-C", dir, "remote", "set-url", "origin", "git@host.test:other.git")
	if got := c.repository(); got != "other" {
		t.Errorf("with a short address: %q", got)
	}
	c.Directory = t.TempDir()
	if got := c.repository(); got != filepath.Base(c.Directory) {
		t.Errorf("without a repository: %q", got)
	}
}
