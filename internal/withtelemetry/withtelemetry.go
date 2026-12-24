// Package withtelemetry is the command qits-with-telemetry (qits-5126): it starts one program whose
// telemetry goes to the relay of the workspace's daemon, and becomes that program. It is the daemon's own
// binary under a second name, so command and relay are always of one version.
package withtelemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/programs"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

// Name is what the binary is called to be this command.
const Name = "qits-with-telemetry"

const (
	registerTimeout = 2 * time.Second
	gitTimeout      = 2 * time.Second

	exitUsage         = 2
	exitNotExecutable = 126
	exitNotFound      = 127
)

const help = `Usage: qits-with-telemetry [--service <name>] [--quiet] <program> [<argument>...]

Runs one program in a qits workspace and sends its traces and logs to qits-observability. It helps only
a program that has an OpenTelemetry SDK, and it speaks OTLP over HTTP, not gRPC. Metrics are left out.

  --service <name>  the program's service.name; by default OTEL_SERVICE_NAME, else the repository's name
  --quiet           do not print where the records are
  --help            this text

Everybody who may read this project's workspaces can read the records, for up to a day after the last one.
Known forms of secrets are masked, such as tokens, keys and "password=...". What cannot be told is not: a
password in a sentence, customer data, e-mail addresses, contents of files, a secret of an unknown form or
one that is split over two records. So do not use it with real customer data.

At most 600 records a minute are kept, of all programs together. A warning among the records says how many
were dropped. Do not put it in front of tests: some check the settings of telemetry.

An OTEL_ or QUARKUS_OTEL_ variable that is set already stays as it is. A Quarkus program that switches its
SDK off in dev mode needs QUARKUS_OTEL_SDK_DISABLED=false. Where the workspace sends no telemetry, the
program runs without.
`

// Command is one call. Exec replaces the process, and returns only when that failed.
type Command struct {
	Args      []string // without the command's own name
	Environ   []string
	Directory string
	Stdout    io.Writer
	Stderr    io.Writer
	Exec      func(path string, args, environ []string) error
}

// Run answers the exit code when the program did not start.
func (c Command) Run() int {
	service, quiet := "", false
	args := c.Args
options:
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		option, value, given := strings.Cut(args[0], "=")
		args = args[1:]
		switch {
		case option == "--" && !given:
			break options
		case (option == "--help" || option == "-h") && !given:
			fmt.Fprint(c.Stdout, help)
			return 0
		case option == "--quiet" && !given:
			quiet = true
		case option == "--service":
			if !given && len(args) > 0 {
				value, args = args[0], args[1:]
			}
			if value == "" {
				c.say("--service needs a name")
				return exitUsage
			}
			service = value
		default:
			// Its value could be meant for the program, so it is not repeated.
			c.say("unknown option; see --help")
			return exitUsage
		}
	}
	if len(args) == 0 {
		fmt.Fprint(c.Stderr, help)
		return exitUsage
	}
	file, err := exec.LookPath(args[0])
	if err != nil && !errors.Is(err, exec.ErrDot) {
		if errors.Is(err, fs.ErrPermission) {
			c.say("%s: not executable", args[0])
			return exitNotExecutable
		}
		c.say("%s: not found", args[0])
		return exitNotFound
	}

	env := newEnvironment(c.Environ)
	c.connect(env, args[0], service, quiet)
	if err := c.Exec(file, args, env.entries()); err != nil {
		c.say("%s: cannot be started", args[0])
		return exitNotExecutable
	}
	return 0
}

func (c Command) say(format string, args ...any) {
	fmt.Fprintf(c.Stderr, Name+": "+format+"\n", args...)
}

// connect switches telemetry on in env, or leaves env alone and says so.
func (c Command) connect(env *environment, program, service string, quiet bool) {
	name := service
	if name == "" {
		name = env.get("OTEL_SERVICE_NAME")
	}
	if name == "" {
		name = c.repository()
	}
	answer, err := register(env.get(workspacemode.EnvHooksPort), programs.LaunchRequest{
		Service: name, Program: filepath.Base(program),
		AgentID: env.get(workspacemode.AgentIDEnvVar), WorkID: env.get(workspacemode.WorkIDEnvVar),
	})
	if err != nil {
		c.say("no telemetry is sent from here; running without")
		return
	}
	kept := env.connect(answer.Address, name, service != "")
	if len(kept) > 0 {
		c.say("set already and left as they are: %s", strings.Join(kept, ", "))
	}
	if !quiet {
		c.say("telemetry on (redacted, but may still hold secrets): %s", query(answer))
	}
}

// query is the call that shows the launch's records.
func query(a programs.LaunchAnswer) string {
	launch := "resource.qits.program.launch=" + a.Launch
	switch {
	case a.Source != "":
		return "qits observe query --source " + a.Source + " --filter '" + launch + "'"
	case a.Workspace != "":
		return "qits observe query --filter 'resource.qits.workspace.id=" + a.Workspace + " " + launch + "'"
	}
	return "launch " + a.Launch
}

var (
	launchAddress = regexp.MustCompile(`^http://127\.0\.0\.1:\d{1,5}/[0-9a-f]{32}` + regexp.QuoteMeta(programs.IngestPath) + `$`)
	// words are the other values of an answer. They are printed, and meant to be pasted into a shell.
	words = regexp.MustCompile(`^[\w./:@+-]*$`)
)

// register asks the daemon for an address. Whoever else listens there gets no secret and cannot send the
// program's records to another host.
func register(port string, asked programs.LaunchRequest) (answer programs.LaunchAnswer, err error) {
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		port = strconv.Itoa(workspacemode.DefaultHooksPort)
	}
	body, err := json.Marshal(asked)
	if err != nil {
		return answer, err
	}
	to := url.URL{Scheme: "http", Host: httpapi.DefaultBindAddress + ":" + port, Path: httpapi.LaunchesPath}
	client := http.Client{Timeout: registerTimeout, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Post(to.String(), "application/json", bytes.NewReader(body))
	if err != nil {
		return answer, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return answer, errors.New("refused")
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&answer); err != nil {
		return answer, err
	}
	if !launchAddress.MatchString(answer.Address) || !words.MatchString(answer.Launch+answer.Source+answer.Workspace) {
		return answer, errors.New("no address")
	}
	return answer, nil
}

var repositoryName = regexp.MustCompile(`^\w[\w.-]{0,99}$`)

// repository is the name of the git repository around the directory, or that of the directory. An agent's
// worktree has the agent's name, so the remote's address comes first.
func (c Command) repository() string {
	git := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = c.Directory, c.Environ
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}
	remote := strings.ReplaceAll(git("config", "--get", "remote.origin.url"), ":", "/")
	for _, name := range []string{strings.TrimSuffix(path.Base(remote), ".git"), filepath.Base(git("rev-parse", "--show-toplevel")), filepath.Base(c.Directory)} {
		if repositoryName.MatchString(name) {
			return name
		}
	}
	return ""
}

// environment is a list of variables that keeps its order.
type environment struct{ list []string }

func newEnvironment(entries []string) *environment { return &environment{slices.Clone(entries)} }

func (e *environment) entries() []string { return e.list }

func (e *environment) get(name string) string {
	for _, entry := range slices.Backward(e.list) {
		if value, ok := strings.CutPrefix(entry, name+"="); ok {
			return value
		}
	}
	return ""
}

func (e *environment) set(name, value string) {
	e.list = slices.DeleteFunc(e.list, func(entry string) bool { return strings.HasPrefix(entry, name+"=") })
	e.list = append(e.list, name+"="+value)
}

// connect sets the variables that lead a program to address. It answers the names that were set already
// and stay; those of a launch around this one do not.
func (e *environment) connect(address, service string, serviceGiven bool) (kept []string) {
	const protocol = "http/protobuf"
	for _, v := range [][2]string{
		{"OTEL_EXPORTER_OTLP_ENDPOINT", address},
		{"OTEL_EXPORTER_OTLP_PROTOCOL", protocol},
		{"OTEL_METRICS_EXPORTER", "none"},
		{"QUARKUS_OTEL_EXPORTER_OTLP_ENDPOINT", address},
		{"QUARKUS_OTEL_EXPORTER_OTLP_PROTOCOL", protocol},
	} {
		if old := e.get(v[0]); old != "" && old != v[1] && !launchAddress.MatchString(old) {
			kept = append(kept, v[0])
			continue
		}
		e.set(v[0], v[1])
	}
	// These win over the ones above in the SDKs.
	for _, prefix := range []string{"OTEL_", "QUARKUS_OTEL_"} {
		for _, kind := range []string{"TRACES", "LOGS"} {
			for _, setting := range []string{"ENDPOINT", "PROTOCOL"} {
				if name := prefix + "EXPORTER_OTLP_" + kind + "_" + setting; e.get(name) != "" {
					kept = append(kept, name)
				}
			}
		}
	}
	e.set("QITS_TELEMETRY_ENDPOINT", address)
	e.set("QITS_OBSERVABILITY_URL", strings.TrimSuffix(address, programs.IngestPath))
	e.set("QITS_TELEMETRY_BEARER_ENABLED", "false")
	if service != "" && (serviceGiven || e.get("OTEL_SERVICE_NAME") == "") {
		e.set("OTEL_SERVICE_NAME", service)
	}
	return kept
}
