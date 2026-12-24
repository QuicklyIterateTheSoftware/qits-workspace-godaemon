package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/projectmode"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

const (
	envMode         = "QITS_AGENT_DAEMON_MODE"
	envProjectsURL  = "QITS_PROJECTS_DAEMON_URL"
	envWorkspaceURL = "QITS_WORKSPACE_DAEMON_URL"
	shutdownGrace   = 10 * time.Second
	modeProject     = "project"
	modeWorkspace   = "workspace"
)

func selectMode(getenv func(string) string) string {
	switch strings.ToLower(strings.TrimSpace(getenv(envMode))) {
	case modeProject, "projects":
		return modeProject
	case modeWorkspace, "workspaces":
		return modeWorkspace
	}
	if strings.TrimSpace(getenv(envProjectsURL)) != "" {
		return modeProject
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

// newLogger answers the process's log, what makes its spans, and what ends the export of both. Only a workspace's daemon exports: the
// project mode runs in containers of qits-projects, which are not to send.
func newLogger(mode string, getenv func(string) string) (*slog.Logger, *telemetry.Spans, func()) {
	environ := os.Environ()
	on := mode == modeWorkspace && getenv(telemetry.Switch) == "true"
	// No program that the daemon starts inherits the switch, so a daemon among them does not export.
	_ = os.Unsetenv(telemetry.Switch)
	stdout := daemonlog.New(os.Stdout, environ)
	if !on {
		return stdout, nil, func() {}
	}
	cfg := workspacemode.LoadConfig(getenv)
	export, spans, stop := telemetry.Start(telemetry.Config{
		Domain: cfg.Domain,
		Token:  func() string { return workspacemode.LoadConfig(getenv).Token },
		Attributes: map[string]string{
			"service.version":      buildinfo.Version,
			"qits.workspace.id":    cfg.WorkspaceID,
			"qits.repository.name": cfg.RepoName,
			"qits.project.id":      cfg.ProjectID,
		},
		Stdout: stdout,
	})
	if export == nil {
		return stdout, nil, stop
	}
	return daemonlog.New(os.Stdout, environ, export), spans, stop
}

func run(ctx context.Context, getenv func(string) string, logger *slog.Logger) int {
	mode := selectMode(getenv)
	var spans *telemetry.Spans
	if logger == nil {
		var stopExport func()
		logger, spans, stopExport = newLogger(mode, getenv)
		defer stopExport()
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

	switch mode {
	case modeProject:
		cfg := projectmode.LoadConfigFromEnv()
		rt, err := projectmode.NewRuntime(cfg, projectmode.WithLogger(logger))
		if err != nil {
			logger.Error("failed to initialize project mode runtime", "reason", daemonlog.RuntimeFailed, "err", err)
			return 1
		}
		return runRuntime(ctx, rt, modeProject, logger)

	case modeWorkspace:
		cfg := workspacemode.LoadConfigFromEnv()
		rt, err := workspacemode.NewRuntime(cfg, workspacemode.RuntimeOptions{Logger: logger, Spans: spans})
		if err != nil {
			logger.Error("failed to initialize workspace mode runtime", "reason", daemonlog.RuntimeFailed, "err", err)
			return 1
		}
		return runRuntime(ctx, rt, modeWorkspace, logger)
	}
	return 0
}

func main() {
	os.Exit(run(context.Background(), os.Getenv, nil))
}
