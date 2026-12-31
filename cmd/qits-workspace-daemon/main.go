package main

import (
	"context"
	"io"
	"log"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/arecordshim"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/editcheck"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/programs"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/signinmode"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/startup"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/withtelemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

const (
	envMode         = "QITS_AGENT_DAEMON_MODE"
	envWorkspaceURL = "QITS_WORKSPACE_DAEMON_URL"
	shutdownGrace   = 10 * time.Second
	modeWorkspace   = "workspace"
	modeSignIn      = "sign-in"
)

// startRoot is where the start times are read below; tests have their own.
var startRoot = "/"

// selectMode answers modeWorkspace, modeSignIn, or nothing for a daemon that idles: neither the mode nor the address is
// set. The project mode is gone (qits-4856), so its name and its variables count as nothing.
func selectMode(getenv func(string) string) string {
	switch strings.ToLower(strings.TrimSpace(getenv(envMode))) {
	case modeWorkspace, "workspaces":
		return modeWorkspace
	case modeSignIn:
		return modeSignIn
	}
	if strings.TrimSpace(getenv(envWorkspaceURL)) != "" {
		return modeWorkspace
	}
	return ""
}

type daemonRuntime interface {
	Run(ctx context.Context) error
	Close(ctx context.Context) error
}

func runRuntime(ctx context.Context, rt daemonRuntime, mode string, logger *slog.Logger) int {
	if err := rt.Run(ctx); err != nil {
		logger.Error("mode runtime stopped with error", "mode", mode, "reason", daemonlog.RuntimeFailed, "err", err)
		return 1
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	_ = rt.Close(closeCtx)
	return 0
}

// export is what a workspace's daemon has beside its log when it sends telemetry: what makes its spans,
// what takes the telemetry of programs, and what ends its own export. All but stop are nil otherwise.
type export struct {
	spans    *telemetry.Spans
	programs *programs.Relay
	stop     func()
}

// newLogger answers the process's log and its export. An idle daemon exports nothing.
func newLogger(mode string, getenv func(string) string) (*slog.Logger, export) {
	environ := os.Environ()
	on := mode == modeWorkspace && getenv(telemetry.Switch) == "true"
	// No program that the daemon starts inherits the switch, so a daemon among them does not export.
	_ = os.Unsetenv(telemetry.Switch)
	stdout := daemonlog.New(os.Stdout, environ)
	if !on {
		return stdout, export{stop: func() {}}
	}
	cfg := workspacemode.LoadConfig(getenv)
	token := func() string { return workspacemode.LoadConfig(getenv).Token }
	workspace := map[string]string{
		"qits.workspace.id":    cfg.WorkspaceID,
		"qits.repository.name": cfg.RepoName,
		"qits.project.id":      cfg.ProjectID,
	}
	own := maps.Clone(workspace)
	own["service.version"] = buildinfo.Version
	handler, spans, stop := telemetry.Start(telemetry.Config{Domain: cfg.Domain, Token: token, Attributes: own, Stdout: stdout})
	if handler == nil {
		return stdout, export{stop: stop}
	}
	relay := programs.New(programs.Config{Domain: cfg.Domain, Token: token, Attributes: workspace, Environ: environ, Stdout: stdout})
	return daemonlog.New(os.Stdout, environ, handler), export{spans, relay, stop}
}

func run(ctx context.Context, getenv func(string) string, logger *slog.Logger) int {
	mode := selectMode(getenv)
	if mode == modeSignIn {
		return runSignIn(ctx, getenv, logger)
	}
	var out export
	// qits-5438: read and removed before newLogger takes the environment, so nothing started inherits it.
	var start startup.Times
	if mode != "" {
		start = startup.Read(startRoot, getenv(startup.Variable))
		_ = os.Unsetenv(startup.Variable)
	}
	if logger == nil {
		logger, out = newLogger(mode, getenv)
		defer out.stop()
		slog.SetDefault(logger)
		log.SetFlags(0)
		log.SetOutput(daemonlog.LibraryWriter(logger))
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if mode == "" {
		logger.Info("no daemon url configured — qits-workspace-daemon is idle",
			"version", buildinfo.Version, "buildTime", buildinfo.BuildTime)
		<-ctx.Done()
		return 0
	}

	logger.Info("starting unified agent daemon",
		"mode", mode, "version", buildinfo.Version, "buildTime", buildinfo.BuildTime)
	if start.Known {
		logger.Info("container start times", "sinceInitMs", start.SinceInit, "entrypointAfterMs", start.EntrypointAfter,
			"steps", start.Steps, "ioSomeMs", start.IOSome, "ioFullMs", start.IOFull, "cpuSomeMs", start.CPUSome,
			"cpuFullMs", start.CPUFull, "memorySomeMs", start.MemorySome, "memoryFullMs", start.MemoryFull)
	}

	cfg := workspacemode.LoadConfigFromEnv()
	rt, err := workspacemode.NewRuntime(cfg, workspacemode.RuntimeOptions{Logger: logger, Spans: out.spans, Programs: out.programs})
	if err != nil {
		logger.Error("failed to initialize workspace mode runtime", "reason", daemonlog.RuntimeFailed, "err", err)
		return 1
	}
	return runRuntime(ctx, rt, modeWorkspace, logger)
}

// runSignIn has nothing of a workspace: no runtime, no telemetry, no start times, and it does not touch the credential
// volume (qits-5828).
func runSignIn(ctx context.Context, getenv func(string) string, logger *slog.Logger) int {
	environ := os.Environ() // from before the token is gone, so that the log masks it
	cfg, wrong := signinmode.Load(getenv, os.Unsetenv)
	if logger == nil {
		logger = daemonlog.New(os.Stdout, environ)
		slog.SetDefault(logger)
		log.SetOutput(io.Discard) // net/http can quote what a server sent
	}
	logger.Info("starting unified agent daemon",
		"mode", modeSignIn, "version", buildinfo.Version, "buildTime", buildinfo.BuildTime)
	if len(wrong) > 0 {
		logger.Error("the variables of the sign-in mode are missing or wrong", "reason", daemonlog.ConfigInvalid, "configKeys", wrong)
		return 2
	}
	// Whatever would end the daemon at once has to leave it the time to clear up: a closed stdout too.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	return signinmode.Run(ctx, cfg, logger)
}

func main() {
	if filepath.Base(os.Args[0]) == withtelemetry.Name {
		directory, _ := os.Getwd()
		os.Exit(withtelemetry.Command{Args: os.Args[1:], Environ: os.Environ(), Directory: directory,
			Stdout: os.Stdout, Stderr: os.Stderr, Exec: syscall.Exec}.Run())
	}
	if filepath.Base(os.Args[0]) == editcheck.Name {
		// The hook runs in the folder of hooks.json, which is the launch's own.
		os.Exit(editcheck.Command{Args: os.Args[1:], Dir: ".", Stdin: os.Stdin, Stdout: os.Stdout}.Run(context.Background()))
	}
	if filepath.Base(os.Args[0]) == arecordshim.Name {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		signal.Ignore(syscall.SIGPIPE)
		os.Exit(arecordshim.Command{
			Args:   os.Args[1:],
			Getenv: os.Getenv,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
		}.Run(ctx))
	}
	os.Exit(run(context.Background(), os.Getenv, nil))
}
