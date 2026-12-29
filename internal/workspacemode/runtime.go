package workspacemode

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/follower"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/programs"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

const (
	workspaceChangeTopicCommands = "COMMANDS"
)

// RuntimeOptions allows tests and contract fixtures to inject seams into Runtime.
type RuntimeOptions struct {
	Logger *slog.Logger
	// Spans makes the spans of the coarse operations; none when nil.
	Spans *telemetry.Spans
	// Programs takes the telemetry of programs in the workspace; nobody does when nil.
	Programs     *programs.Relay
	WorkspaceDir string
	BaseDir      string
	AgentsDir    string
	AgentCfgDir  string
	CgroupDir    string
	Processes    codingagents.ProcessRunner
	// CheckoutBinary is the qits CLI the release checkout is followed with; qits when blank.
	CheckoutBinary string
	// OtherProjectsDir is where the checkouts of the other projects go; OtherProjectsDir when blank.
	OtherProjectsDir string
	SkipProvision    bool
	SkipLoops        bool
}

// Runtime owns the full workspace-mode daemon lifecycle:
// config materialization, self-provisioning, base-clone config reload,
// ControlSocket, HookWebhook, TranscriptShipper, AgentWorktrees, OriginSync,
// CommandService/CommandRegistry, AgentKillWatch, AgentRuntime, and WorkspaceAPI.
type Runtime struct {
	cfg          Config
	opts         RuntimeOptions
	logger       *slog.Logger
	workspaceDir string
	baseDir      string
	// filled: the checkouts were made before the start, and baseDir is this project's (filled.go).
	filled      bool
	agentsDir   string
	agentCfgDir string

	configState      *ConfigHolder
	api              *WorkspaceAPI
	memory           *MemoryFiles
	apiServer        *httpapi.Server
	controlSocket    *ControlSocket
	hooks            *HookWebhook
	shipper          *TranscriptShipper
	workLinkProjects *codingagents.WorkLinkProjects
	surfaces         *codingagents.AgentSurfaceConfigurations
	sessionStore     *codingagents.AgentSessionStore

	mu               sync.RWMutex
	worktrees        *AgentWorktrees
	projects         *ProjectWorktrees
	originSync       *OriginSync
	checkout         *follower.CheckoutFollower
	otherProjects    *OtherProjects
	agentConfigs     *AgentConfigCheckout
	commandsStore    *commands.CommandStore
	commandsRegistry *commands.CommandRegistry
	agents           *AgentRuntime
	transcriptTail   *codingagents.AgentTranscriptTailService
	harnessAuth      *HarnessAuthOverlay
	harnessCaps      []codingagents.HarnessCapabilities
	provisionStarted atomic.Bool
	stopCh           chan struct{}
	closed           atomic.Bool
	bgWG             sync.WaitGroup
}

// NewRuntime constructs a workspace-mode Runtime, materializing and parsing any
// injected agent configuration document up front (fail-fast).
func NewRuntime(cfg Config, opts ...RuntimeOptions) (*Runtime, error) {
	var opt RuntimeOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if err := cfg.ValidateAgentConfiguration(); err != nil {
		return nil, err
	}
	surfaces := codingagents.ShippedSurfaceConfigurations()
	if target, err := MaterializeAgentConfigFile(cfg.AgentConfiguration, cfg.AgentConfigurationPath); err != nil {
		return nil, err
	} else if target != "" {
		loaded, err := codingagents.ReadAgentSurfaceConfigurations(target)
		if err != nil {
			return nil, err
		}
		surfaces = loaded
		logger.Info("agent configuration document materialized", "path", target)
	} else {
		logger.Info("no agent configuration document injected; using shipped defaults")
	}

	wsDir := opt.WorkspaceDir
	if wsDir == "" {
		wsDir = ProvisionWorkspaceDir
	}
	baseDir := opt.BaseDir
	if baseDir == "" {
		baseDir = ProvisionBaseDir
		if cfg.ReleaseCheckout {
			// Claude keeps a session under the directory it ran in, and the desk's ran in /workspace.
			baseDir = wsDir
		}
	}
	// A filled workspace has every wrapper side by side below base (qits-5400), the desk's too.
	config, filled := NewCheckoutConfigHolder(), ""
	if opt.BaseDir == "" && !hasGit(wsDir) {
		filled = filledCheckout(filepath.Join(wsDir, "base"), cfg.ProvisionEnv())
	}
	if filled != "" {
		baseDir = filled
		config = NewConfigHolder(func() ConfigState {
			return ReadConfigFiles(filepath.Join(filled, DefaultConfigRelPath), filepath.Join(filled, LegacyConfigRelPath))
		})
	}
	agentsDir := opt.AgentsDir
	if agentsDir == "" {
		agentsDir = filepath.Join(wsDir, "agents")
		if cfg.ReleaseCheckout {
			// Only the agents' records: inside .git, where they are no part of the checkout.
			agentsDir = filepath.Join(baseDir, ".git", "qits-agents")
		}
	}
	agentCfgDir := opt.AgentCfgDir
	if agentCfgDir == "" {
		agentCfgDir = filepath.Join(wsDir, "agent-config")
	}

	if cfg.BuildVersion == "" {
		cfg.BuildVersion = buildinfo.Version
	}
	if cfg.BuildTime == "" {
		cfg.BuildTime = buildinfo.BuildTime
	}

	r := &Runtime{
		cfg:          cfg,
		opts:         opt,
		logger:       logger,
		workspaceDir: wsDir,
		baseDir:      baseDir,
		agentsDir:    agentsDir,
		agentCfgDir:  agentCfgDir,
		configState:  config,
		filled:       filled != "",
		api:          NewWorkspaceAPI(logger),
		memory:       NewMemoryFiles(cfg.ClaudeMount, logger),
		surfaces:     surfaces,
		sessionStore: codingagents.NewAgentSessionStore(codingagents.DefaultMaxAgentSessions),
		stopCh:       make(chan struct{}),
	}
	r.configState.SetLogger(logger)
	r.api.WireMemoryFiles(r.memory)

	if strings.TrimSpace(cfg.APIToken) != "" {
		srv, err := httpapi.NewAPIServer(httpapi.APIConfig{
			BindAddress: cfg.APIBindAddress,
			Port:        cfg.APIPort,
			APIToken:    cfg.APIToken,
			BasePath:    cfg.APIBasePath,
		}, r.api)
		if err != nil {
			return nil, err
		}
		r.apiServer = srv
	}

	return r, nil
}

// API returns the underlying WorkspaceAPI handler (used by contract fixtures).
func (r *Runtime) API() *WorkspaceAPI {
	return r.api
}

// APIHandler returns the HTTP handler serving all REST and WebSocket routes.
func (r *Runtime) APIHandler() http.Handler {
	return r.api
}

// Start brings up background services, loopback listeners, self-provisioning,
// and the outbound control socket. Non-blocking; call Close to shut down.
func (r *Runtime) Start(ctx context.Context) error {
	r.workLinkProjects = codingagents.NewWorkLinkProjects(r.cfg.Domain, func() string {
		return r.cfg.Token
	}).Start()

	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		r.configState.WatchSIGHUP(ctx)
	}()

	if r.apiServer != nil {
		if err := r.apiServer.Start(); err != nil {
			r.logger.Error("workspace-daemon API failed to bind", "reason", daemonlog.BindFailed, "addr", r.apiServer.Addr(), "err", err)
		} else {
			r.logger.Info("workspace-daemon API listening", "addr", r.apiServer.Addr())
		}
	} else {
		r.logger.Warn("no API token configured; workspace API stays unbound", "reason", daemonlog.NotConfigured)
	}

	if r.opts.SkipLoops {
		return nil
	}

	if isJavaBlank(r.cfg.URL) {
		r.logger.Warn("no QITS_WORKSPACE_DAEMON_URL configured; workspace-daemon idle", "reason", daemonlog.NotConfigured)
		return nil
	}

	r.shipper = NewTranscriptShipper(
		func(chunk TranscriptChunk) bool {
			r.mu.RLock()
			cs := r.controlSocket
			r.mu.RUnlock()
			return cs != nil && sendTranscript(cs, chunk)
		},
		nil,
		[]string{r.cfg.ClaudeMount, r.agentCfgDir},
	)
	r.shipper.SetLogger(r.logger)
	r.shipper.SetRedactor(redact.FromEnviron(os.Environ()))

	if r.cfg.TranscriptShipPollMS > 0 {
		interval := time.Duration(r.cfg.TranscriptShipPollMS) * time.Millisecond
		r.bgWG.Add(1)
		go r.transcriptPollLoop(ctx, interval)
	}
	r.bgWG.Add(1)
	go r.memoryPollLoop(ctx)

	var launches http.HandlerFunc
	if r.opts.Programs != nil {
		r.opts.Programs.SetWorkspace(workspaceName(r.cfg.URL))
		launches = r.opts.Programs.Register
	}
	r.hooks = NewHookWebhook(HookWebhookOptions{
		Launches:             launches,
		Port:                 r.cfg.HooksPort,
		Send:                 r.sendTagged,
		OnHook:               r.observeHook,
		OnActivity:           r.forwardActivity,
		BackgroundShellGrace: r.cfg.BackgroundShellGrace,
		BackgroundWorkGrace:  r.cfg.BackgroundWorkGrace,
		StoppedByDaemon:      r.harnessStoppedByDaemon,
		IsClaude:             r.commandIsClaude,
		Logger:               r.logger,
	})
	if err := r.hooks.Start(); err != nil {
		r.logger.Error("workspace-daemon hook webhook failed to bind", "reason", daemonlog.BindFailed, "port", r.cfg.HooksPort, "err", err)
	}

	cs := NewControlSocket(r.cfg, ControlSocketHandlers{
		WorkspaceID:  r.cfg.WorkspaceID,
		RepoID:       r.cfg.RepoID,
		BuildVersion: r.cfg.BuildVersion,
		BuildTime:    r.cfg.BuildTime,
		LocalAPIAddr: func() string {
			if r.apiServer == nil {
				return ""
			}
			return r.apiServer.Addr()
		},
		ConfigState: func() ConfigState { return r.configState.State() },
		Describe: func() WorkspaceInfo {
			return DescribeWorkspaceDir(r.baseDir, r.cfg.WorkspaceID, r.cfg.RepoID, "", "")
		},
		OnPullBranch: func(string) {
			r.mu.RLock()
			sync := r.originSync
			r.mu.RUnlock()
			if sync != nil {
				sync.RequestFetch()
			}
		},
		OnResync: func(resync TranscriptResync) {
			if r.shipper != nil {
				r.shipper.Resync(resync)
				r.shipper.TakeAnswersSoon()
			}
		},
		OnUsageLimit: r.takeUsageLimit,
		OnReportHooks: func() {
			if r.hooks != nil {
				r.hooks.ReportCurrent()
			}
		},
		OnShipConnect: func() {
			if r.shipper != nil {
				r.shipper.Connected()
				r.shipTranscripts()
			}
		},
		OnQueueEmpty: func() {
			if r.shipper != nil {
				r.shipper.QueueEmpty()
			}
		},
		Spans: r.opts.Spans,
	}, r.logger)
	r.mu.Lock()
	r.controlSocket = cs
	r.mu.Unlock()
	cs.Start(ctx)

	if !r.opts.SkipProvision {
		r.startProvisioning()
	}
	return nil
}

// Run starts the Runtime and blocks until ctx is canceled, then calls Close.
func (r *Runtime) Run(ctx context.Context) error {
	if err := r.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.Close(closeCtx)
}

// Close tears down live harnesses first (so claude --remote-control archives on SIGTERM),
// flushes transcripts, then stops hooks, agents, configs, tunnels, tailer, origin sync,
// API server, and control socket.
func (r *Runtime) Close(ctx context.Context) error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(r.stopCh)

	r.mu.RLock()
	cmdReg := r.commandsRegistry
	agents := r.agents
	configs := r.agentConfigs
	tail := r.transcriptTail
	originSync := r.originSync
	checkout := r.checkout
	others := r.otherProjects
	cs := r.controlSocket
	r.mu.RUnlock()

	if cmdReg != nil {
		grace := time.Duration(r.cfg.TermGraceMS) * time.Millisecond
		cmdReg.Shutdown(grace)
	}
	if r.shipper != nil {
		r.shipper.Poll()
	}
	if r.hooks != nil {
		r.hooks.Close()
	}
	if r.opts.Programs != nil {
		r.opts.Programs.Close()
	}
	if agents != nil {
		agents.Close()
	}
	if configs != nil {
		configs.Close()
	}
	if tail != nil {
		tail.Close()
	}
	if originSync != nil {
		originSync.Close()
	}
	if checkout != nil {
		checkout.Stop()
	}
	if others != nil {
		others.Stop()
	}
	if r.apiServer != nil {
		_ = r.apiServer.Close(ctx)
	}
	if cs != nil {
		cs.Close()
	}
	r.bgWG.Wait()
	return nil
}

// workspaceName is ws-<id>, by which qits-observability finds this workspace's records, or empty. The id
// comes from the address of the control socket: the variable for it may hold another name.
func workspaceName(url string) string {
	id := url[strings.LastIndex(url, "/")+1:]
	if id == "" || strings.Trim(id, "0123456789") != "" {
		return ""
	}
	return "ws-" + id
}

func (r *Runtime) startProvisioning() {
	if !r.provisionStarted.CompareAndSwap(false, true) {
		return
	}
	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		var ok bool
		if r.filled {
			ok = provisionFilled(context.Background(), r.opts.Spans, r.baseDir, !r.cfg.ReleaseCheckout, r.cfg.ProvisionEnv(), r.sendControl)
		} else {
			ok = provisionDir(context.Background(), r.opts.Spans, r.baseDir, r.cfg.ProvisionEnv(), r.sendControl)
		}
		r.configState.Reload()
		if ok && !r.closed.Load() {
			r.startWorkspace()
		}
	}()
}

func (r *Runtime) startWorkspace() {
	worktrees := NewAgentWorktrees(r.baseDir, r.agentsDir, r.wrapperName())
	worktrees.SetLogger(r.logger)
	if r.filled {
		worktrees.Filled()
	}
	worktrees.InstallGuards()

	projects := NewProjectWorktrees(worktrees, r.ownSlug(), r.projectBases(), r.cfg.GitBaseURL, r.logger)

	var sync *OriginSync
	if r.cfg.ReleaseCheckout {
		r.followReleases()
		r.checkOutOtherProjects(worktrees.GuardOthers)
	} else {
		sync = r.syncOrigin(worktrees, projects)
	}

	r.mu.Lock()
	r.worktrees = worktrees
	r.projects = projects
	r.originSync = sync
	r.mu.Unlock()

	r.api.WireWorktrees(worktrees, func() []detection.DeclaredFramework {
		cfg := r.configState.Config()
		out := make([]detection.DeclaredFramework, 0, len(cfg.Frameworks))
		for _, f := range cfg.Frameworks {
			out = append(out, detection.DeclaredFramework{Kind: f.Kind, Root: V(f.Root)})
		}
		return out
	})
	r.wireCommands(worktrees)
}

// followReleases keeps the checkout at the wrapper's newest released version. Nothing else moves
// it, and nothing is pushed from it.
func (r *Runtime) followReleases() {
	checkout := follower.NewCheckoutFollower(follower.CheckoutFollowerConfig{
		Enabled:      true,
		Binary:       r.opts.CheckoutBinary,
		CheckoutPath: r.baseDir,
		GitBase:      r.cfg.GitBaseURL,
		RunReset:     follower.DefaultFollowerRunReset,
		TermGrace:    time.Duration(r.cfg.TermGraceMS) * time.Millisecond,
		Emit:         func(level, message string) { r.sendControl(DaemonLog{Level: S(level), Message: S(message)}) },
	})
	r.mu.Lock()
	r.checkout = checkout
	r.mu.Unlock()
	if r.closed.Load() {
		return
	}
	checkout.Start()
}

// checkOutOtherProjects keeps a checkout of every other project beside the platform's own, for the
// one delivery desk (qits-5058). No other project's workspace has them.
func (r *Runtime) checkOutOtherProjects(passed func()) {
	if r.cfg.RepoName != PlatformProject+"-"+PlatformProject || r.cfg.ProjectID == "" || r.cfg.GitBaseURL == "" {
		return
	}
	others := NewOtherProjects(OtherProjectsConfig{
		Dir: r.otherProjectsDir(), OwnProjectID: r.cfg.ProjectID, GitBaseURL: r.cfg.GitBaseURL, Binary: r.opts.CheckoutBinary,
		TermGrace: time.Duration(r.cfg.TermGraceMS) * time.Millisecond,
		Log:       func(level, message string) { r.sendControl(DaemonLog{Level: S(level), Message: S(message)}) },
		Passed:    passed,
	})
	r.mu.Lock()
	r.otherProjects = others
	r.mu.Unlock()
	if r.closed.Load() {
		return
	}
	others.Start()
}

// otherProjectsDir is where checkOutOtherProjects keeps the checkouts.
func (r *Runtime) otherProjectsDir() string {
	switch {
	case r.opts.OtherProjectsDir != "":
		return r.opts.OtherProjectsDir
	case r.filled:
		return filepath.Dir(r.baseDir)
	}
	return OtherProjectsDir
}

// syncOrigin keeps the base clone current and pushes what the agents commit.
func (r *Runtime) syncOrigin(worktrees *AgentWorktrees, projects *ProjectWorktrees) *OriginSync {
	sync := NewOriginSync(OriginSyncConfig{
		Worktrees: worktrees,
		Projects:  projects,
		AgentEnvironment: func(agentID string) (map[string]string, bool) {
			r.mu.RLock()
			ag := r.agents
			r.mu.RUnlock()
			if ag == nil {
				return nil, false
			}
			return ag.Environment(agentID)
		},
		Emit:           r.sendControl,
		AutoPush:       r.cfg.AutoPushEnabled,
		FetchInterval:  time.Duration(r.cfg.BaseSyncIntervalMS) * time.Millisecond,
		PushPoll:       time.Duration(r.cfg.AutoPushPollMS) * time.Millisecond,
		Coalesce:       time.Duration(r.cfg.AutoPushCoalesceMS) * time.Millisecond,
		MaxAttempts:    r.cfg.AutoPushMaxAttempts,
		BackoffInitial: time.Duration(r.cfg.AutoPushBackoffInitialMS) * time.Millisecond,
		BackoffMax:     time.Duration(r.cfg.AutoPushBackoffMaxMS) * time.Millisecond,
		Logger:         r.logger,
		Spans:          r.opts.Spans,
		ProvisionEnv:   r.cfg.ProvisionEnv(),
	})
	sync.SetStandingAgents(func() []string {
		r.mu.RLock()
		ag := r.agents
		r.mu.RUnlock()
		if ag == nil {
			return nil
		}
		return ag.StandingAgentIDs()
	})
	sync.Start()
	return sync
}

func (r *Runtime) wireCommands(worktrees *AgentWorktrees) {
	wsCtx := NewDaemonWorkspaceContext(r.cfg.WorkspaceID, nil, nil)
	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	logs.SetRedactor(redact.FromEnviron(os.Environ()))
	cgroupDir := r.opts.CgroupDir
	if cgroupDir == "" {
		cgroupDir = ContainerCgroupDir
	}
	kills := NewAgentKillWatch(
		store,
		NewCgroupMemory(cgroupDir),
		r.reportKill,
		r.exitOwner,
		r.harnessExited,
		filepath.Join(r.cfg.ClaudeMount, ".claude"),
	)
	kills.SetLogger(r.logger)

	lifecycle := commands.NewCommandLifecycleService(store, func() {
		r.nudge(workspaceChangeTopicCommands)
		kills.CommandsChanged()
		r.api.CommandsChanged()
		r.mu.RLock()
		auth := r.harnessAuth
		r.mu.RUnlock()
		if auth != nil {
			auth.Invalidate()
		}
	})
	grace := time.Duration(r.cfg.TermGraceMS) * time.Millisecond
	cmdReg := commands.NewCommandRegistry(r.workspaceDir, grace)
	cmdSvc := commands.NewCommandService(store, cmdReg, lifecycle, logs, wsCtx, noActions{})

	r.mu.Lock()
	r.commandsStore = store
	r.commandsRegistry = cmdReg
	r.mu.Unlock()

	r.api.WireCommands(cmdSvc, cmdReg, wsCtx)
	r.logger.Info("workspace-daemon commands API wired", "workspaceId", r.cfg.WorkspaceID)
	r.wireAgents(worktrees, store, logs, cmdSvc, cmdReg, wsCtx)
}

func (r *Runtime) wireAgents(
	worktrees *AgentWorktrees,
	store *commands.CommandStore,
	logs *commands.CommandLogService,
	cmdSvc *commands.CommandService,
	cmdReg *commands.CommandRegistry,
	wsCtx *DaemonWorkspaceContext,
) {
	defaults := r.defaultsFor("", "", nil)
	processes := r.opts.Processes
	if processes == nil {
		processes = codingagents.NewLocalProcessExecutor()
	}
	transcripts := codingagents.NewAgentTranscriptService(
		store, logs, r.sessionStore, r.cfg.ClaudeMount,
		func() { r.nudge(workspaceChangeTopicCommands) },
	)
	tailPoll := time.Duration(r.cfg.TranscriptTailPollMS) * time.Millisecond
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, tailPoll)
	tail.Start()

	authStatus := codingagents.NewAgentAuthStatus(processes, r.cfg.ClaudeMount, r.workspaceDir)
	harnessAuth := NewHarnessAuthOverlay(func() []codingagents.HarnessCapabilities {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.harnessCaps
	}, authStatus)

	mcpServers := agentMCPServersAdapter{inner: NewWorkspaceMCPServers(r.cfg.PlatformMCPURL, "")}
	shared := codingagents.NewCommandsAgentCommands(cmdSvc, cmdReg, store)
	plugins := codingagents.NewAgentPluginService(processes, r.cfg.ClaudeMount, r.workspaceDir, defaults)
	agentConfigs := NewAgentConfigCheckout(r.agentCfgDir, r.cfg.GitBaseURL, r.sendControl)
	agentConfigs.SetLogger(r.logger)
	agentConfigs.SetProject(r.cfg.ProjectID, r.ownSlug())

	otherProjects := ""
	if r.otherProjects != nil {
		otherProjects = r.otherProjectsDir()
	}
	agents := NewAgentRuntime(AgentRuntimeConfig{
		OtherProjectsDir: otherProjects,
		ServiceLink:      r.serviceLink,

		Worktrees:       worktrees,
		Projects:        r.projects,
		ReadOnly:        r.cfg.ReleaseCheckout,
		Store:           store,
		Registry:        cmdReg,
		Commands:        shared,
		ClaudeMount:     r.cfg.ClaudeMount,
		FormerBase:      r.formerBase(),
		Memory:          r.memory,
		ReadyTimeout:    r.cfg.AgentReadyTimeout,
		InFlight:        r.harnessInFlight,
		BusySeq:         r.harnessBusySeq,
		OnInterruptIdle: r.harnessInterruptIdle,
		OnAgyReady:      r.synthesizeAgySessionStart,
		OnDialog:        r.reportDialog,
		Configs:         agentConfigs,
		Plugins:         pluginServiceCache{svc: plugins},
		Logger:          r.logger,
		Spans:           r.opts.Spans,
		Factory: func(seat AgentSeat) *codingagents.AgentLaunchService {
			return codingagents.NewAgentLaunchService(
				seat.Commands,
				authStatus,
				transcripts,
				tail,
				r.defaultsFor(seat.WrapperBranch, seat.EntityID, seat.Entity),
				agentMCPServersAdapter{inner: NewWorkspaceMCPServers(r.cfg.PlatformMCPURL, seat.Credential)},
				NewDaemonWorkspaceContext(r.cfg.WorkspaceID,
					func() string { return seat.WrapperBranch },
					func() string { return repoHead(seat.Directory) }),
				r.cfg.ClaudeMount,
				r.cfg.HooksPort,
				"",
			)
		},
	})

	r.mu.Lock()
	r.transcriptTail = tail
	r.harnessAuth = harnessAuth
	r.agentConfigs = agentConfigs
	r.agents = agents
	r.mu.Unlock()

	workspaceLaunch := codingagents.NewAgentLaunchService(
		shared, authStatus, transcripts, tail, defaults, mcpServers, wsCtx,
		r.cfg.ClaudeMount, r.cfg.HooksPort, "",
	)
	r.api.WireAgents(
		agents,
		workspaceLaunch,
		codingagents.NewAgentSessionQueryService(store, r.sessionStore),
		plugins,
		codingagents.NewPromptRefinementService(processes, wsCtx, defaults, r.cfg.ClaudeMount, r.workspaceDir),
		defaults,
		r.imageVersion(),
		harnessAuth.Get,
	)

	capSvc := codingagents.NewHarnessCapabilityService(processes, authStatus, r.cfg.ClaudeMount, r.workspaceDir)
	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		caps := capSvc.ReportAll()
		r.mu.Lock()
		r.harnessCaps = caps
		r.mu.Unlock()
		r.logger.Info("harness capabilities reported", "count", len(caps), "imageVersion", r.imageVersion())
	}()
	r.logger.Info("workspace-daemon coding-agents API wired", "workspaceId", r.cfg.WorkspaceID)
}

func (r *Runtime) defaultsFor(wrapperBranch, entityID string, entity *codingagents.EntityFacts) *DaemonAgentDefaults {
	defaultType, _ := codingagents.ParseAgentType(r.cfg.AgentDefaultType)
	if defaultType.IsZero() {
		defaultType = apigen.AgentTypeClaude
	}
	blocked := false
	title := ""
	status := ""
	if entity != nil {
		blocked = entity.Blocked
		title = entity.Title
		status = entity.Status
	}
	return &DaemonAgentDefaults{
		configFn:         r.configState.Config,
		daemonDefault:    defaultType,
		activityTracking: r.cfg.AgentActivityTrackingEnabled,
		refinementModel:  r.cfg.RefinementModel,
		surfaces:         r.surfaces,
		ambientFacts:     AmbientFactsOf(r.cfg.ProjectID, r.cfg.RepoName, r.cfg.RepoID, r.cfg.WorkspaceID, wrapperBranch),
		entityID:         entityID,
		entityBlocked:    blocked,
		entityTitle:      title,
		entityStatus:     status,
		platformDomain:   r.cfg.Domain,
		workLinkProjects: r.workLinkProjects,
	}
}

func (r *Runtime) wrapperName() string {
	if !isJavaBlank(r.cfg.RepoName) && ValidAgentID(r.cfg.RepoName) {
		return r.cfg.RepoName
	}
	if isJavaBlank(r.cfg.RepoID) {
		return "wrapper"
	}
	return r.cfg.RepoID
}

// ownSlug is the slug of the workspace's own project, "" when it cannot be told.
func (r *Runtime) ownSlug() string {
	if slug := slugOfWrapper(r.cfg.RepoName); slug != "" || !r.filled {
		return slug
	}
	return filepath.Base(r.baseDir)
}

// projectBases is where the checkouts of all projects are for the agents to have worktrees of, "" where agents
// have none: in a workspace that was not filled, and in the desk's, whose agents only read.
func (r *Runtime) projectBases() string {
	if !r.filled || r.cfg.ReleaseCheckout {
		return ""
	}
	return filepath.Dir(r.baseDir)
}

func (r *Runtime) imageVersion() string {
	if !isJavaBlank(r.cfg.WorkspaceImageVersion) {
		return r.cfg.WorkspaceImageVersion
	}
	if !isJavaBlank(r.cfg.BuildVersion) {
		return r.cfg.BuildVersion
	}
	return "unknown"
}

func (r *Runtime) sendControl(msg Message) {
	r.mu.RLock()
	cs := r.controlSocket
	r.mu.RUnlock()
	if cs != nil {
		cs.Send(msg)
	}
}

func (r *Runtime) observeHook(commandID string, hook HarnessHook) HookAnswer {
	r.mu.RLock()
	ag := r.agents
	r.mu.RUnlock()
	if ag == nil {
		return HookAnswer{}
	}
	return ag.ObserveHook(commandID, hook)
}

func (r *Runtime) serviceLink() (up bool, since time.Time) {
	r.mu.RLock()
	cs := r.controlSocket
	r.mu.RUnlock()
	if cs == nil {
		return false, time.Time{}
	}
	return cs.Link()
}

// takeUsageLimit is qits-workspaces' word that the harness waits for the reset of a usage limit.
func (r *Runtime) takeUsageLimit(m AgentUsageLimit) {
	r.mu.RLock()
	ag := r.agents
	r.mu.RUnlock()
	if ag != nil && r.hooks != nil && r.hooks.takeLimit(V(m.CommandID), m.UsageLimit) {
		ag.LimitTold(V(m.CommandID), r.hooks.limitedNow)
	}
}

func (r *Runtime) sendTagged(msg Message) {
	r.mu.RLock()
	ag := r.agents
	r.mu.RUnlock()
	tagged := msg
	if ag != nil {
		tagged = ag.Tag(msg)
	}
	r.sendControl(tagged)
	if r.shipper != nil {
		if activity, ok := tagged.(AgentActivity); ok {
			go func() {
				if r.shipper.Observe(activity) {
					r.shipTranscripts()
				}
			}()
		}
	}
}

func (r *Runtime) forwardActivity(commandID, state string) {
	r.mu.RLock()
	ag := r.agents
	sync := r.originSync
	r.mu.RUnlock()
	if ag != nil {
		ag.OnActivity(commandID, state)
	}
	if sync != nil {
		sync.Nudge()
	}
}

func (r *Runtime) harnessStoppedByDaemon(commandID string) bool {
	r.mu.RLock()
	ag := r.agents
	r.mu.RUnlock()
	return ag != nil && ag.StoppedByDaemon(commandID)
}

func (r *Runtime) commandIsClaude(commandID string) bool {
	r.mu.RLock()
	store := r.commandsStore
	r.mu.RUnlock()
	if store == nil {
		return true
	}
	cmd, ok := store.Find(commandID)
	if !ok {
		return true
	}
	return isClaude(cmd)
}

func (r *Runtime) synthesizeAgySessionStart(commandID, sessionID string) {
	if r.hooks != nil {
		r.hooks.SyntheticSessionStart(commandID, sessionID)
	}
}

func (r *Runtime) reportDialog(commandID string) {
	if r.hooks != nil {
		r.hooks.Report(commandID)
	}
}

func (r *Runtime) harnessInFlight(commandID string) bool {
	return r.hooks != nil && r.hooks.InFlight(commandID)
}

func (r *Runtime) harnessBusySeq(commandID string) (uint64, bool) {
	if r.hooks == nil {
		return 0, false
	}
	return r.hooks.BusySeq(commandID)
}

func (r *Runtime) harnessInterruptIdle(commandID string, expectedHookSeq uint64) bool {
	return r.hooks != nil && r.hooks.InterruptIdle(commandID, expectedHookSeq)
}

func (r *Runtime) reportKill(commandID, hookEvent string, exitCode int, message string) {
	if r.hooks != nil {
		r.hooks.Killed(commandID, hookEvent, exitCode, message)
	}
}

func (r *Runtime) exitOwner(commandID string) *KillWatchOwner {
	r.mu.RLock()
	ag := r.agents
	r.mu.RUnlock()
	if ag == nil {
		return nil
	}
	return ag.ExitOwner(commandID)
}

func (r *Runtime) harnessExited(exit AgentHarnessExit) {
	r.sendControl(exit)
	if r.shipper != nil {
		r.shipper.CommandEnded(V(exit.CommandID))
		r.shipTranscripts()
	}
}

func (r *Runtime) nudge(topic string) {
	if isJavaBlank(r.cfg.WorkspaceID) {
		return
	}
	r.sendControl(WorkspaceChanged{
		WorkspaceID: S(r.cfg.WorkspaceID),
		Topic:       S(topic),
	})
}

// transcriptQueueFrames is how many frames may wait for a slow line before no more transcript data is
// added: the rest stays in its file, not in memory, and other frames do not wait behind it.
const transcriptQueueFrames = 16

// sendTranscript refuses data while transcriptQueueFrames wait. A question is small and always goes.
func sendTranscript(cs interface {
	QueueLen() int
	SendIfConnected(Message) bool
}, chunk TranscriptChunk) bool {
	if chunk.Data != "" && cs.QueueLen() >= transcriptQueueFrames {
		return false
	}
	return cs.SendIfConnected(chunk)
}

func (r *Runtime) shipTranscripts() {
	if r.shipper != nil {
		r.shipper.PollSoon()
	}
}

func (r *Runtime) transcriptPollLoop(ctx context.Context, interval time.Duration) {
	defer r.bgWG.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.shipTranscripts()
		}
	}
}

// memoryPollLoop tells qits-workspaces when the memory files have changed (qits-5408).
func (r *Runtime) memoryPollLoop(ctx context.Context) {
	defer r.bgWG.Done()
	watch := memoryWatch{stats: r.memory.Stats, nudge: r.nudgeMemory}
	ticker := time.NewTicker(memoryPollEvery)
	defer ticker.Stop()
	for {
		watch.poll()
		select {
		case <-ctx.Done():
			return
		case <-r.stopCh:
			return
		case <-ticker.C:
		}
	}
}

// nudgeMemory is nudge for a topic whose watch keeps what could not be sent.
func (r *Runtime) nudgeMemory() bool {
	r.mu.RLock()
	cs := r.controlSocket
	r.mu.RUnlock()
	return cs != nil && !isJavaBlank(r.cfg.WorkspaceID) &&
		cs.SendIfConnected(WorkspaceChanged{WorkspaceID: S(r.cfg.WorkspaceID), Topic: S(workspaceChangeTopicMemory)})
}

var _ = os.Getenv
