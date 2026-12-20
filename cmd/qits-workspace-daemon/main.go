package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/projectmode"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

const (
	envMode            = "QITS_AGENT_DAEMON_MODE"
	envProjectsURL     = "QITS_PROJECTS_DAEMON_URL"
	envWorkspaceURL    = "QITS_WORKSPACE_DAEMON_URL"
	shutdownGrace      = 10 * time.Second
	modeProject        = "project"
	modeWorkspace      = "workspace"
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

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	mode := selectMode(os.Getenv)
	if mode == "" {
		logger.Info("no daemon url configured — qits-workspace-daemon is idle",
			"version", buildinfo.Version, "buildTime", buildinfo.BuildTime)
		<-ctx.Done()
		return
	}

	logger.Info("starting unified agent daemon",
		"mode", mode, "version", buildinfo.Version, "buildTime", buildinfo.BuildTime)

	switch mode {
	case modeProject:
		cfg := projectmode.LoadConfigFromEnv()
		for _, w := range cfg.Warnings {
			logger.Warn("projectmode config warning", "warning", w)
		}
		rt, err := projectmode.NewRuntime(cfg, projectmode.WithLogger(logger))
		if err != nil {
			logger.Error("failed to initialize project mode runtime", "error", err)
			os.Exit(1)
		}
		if err := rt.Run(ctx); err != nil {
			logger.Error("project mode runtime stopped with error", "error", err)
			os.Exit(1)
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = rt.Close(closeCtx)

	case modeWorkspace:
		cfg := workspacemode.LoadConfigFromEnv()
		rt, err := workspacemode.NewRuntime(cfg, workspacemode.RuntimeOptions{Logger: logger})
		if err != nil {
			logger.Error("failed to initialize workspace mode runtime", "error", err)
			os.Exit(1)
		}
		if err := rt.Run(ctx); err != nil {
			logger.Error("workspace mode runtime stopped with error", "error", err)
			os.Exit(1)
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = rt.Close(closeCtx)
	}
}
