package projectmode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/follower"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// TaskPromptBootstrap is the project-specific bootstrap turn seeded on deliverTaskPrompt launches.
const TaskPromptBootstrap = "Read the work item for this project with the qits MCP server's work_details tool, then implement what it describes."

// RuntimeOption customizes a Runtime (primarily for tests and contract fixtures).
type RuntimeOption func(*runtimeOptions)

type runtimeOptions struct {
	logger       *slog.Logger
	workspaceDir string
	processes    codingagents.ProcessRunner
	actions      commands.ActionResolver
	skipClone    bool
	skipProbe    bool
	clock        func() int64
}

// WithLogger sets the structured logger used by Runtime components.
func WithLogger(logger *slog.Logger) RuntimeOption {
	return func(o *runtimeOptions) { o.logger = logger }
}

// WithWorkspaceDir overrides the checkout directory (default /workspace).
func WithWorkspaceDir(dir string) RuntimeOption {
	return func(o *runtimeOptions) { o.workspaceDir = dir }
}

// WithProcessRunner overrides the subprocess runner used for auth/capability probes.
func WithProcessRunner(runner codingagents.ProcessRunner) RuntimeOption {
	return func(o *runtimeOptions) { o.processes = runner }
}

// WithActions supplies declared actions (default NoDeclaredActions).
func WithActions(actions commands.ActionResolver) RuntimeOption {
	return func(o *runtimeOptions) { o.actions = actions }
}

// WithSkipProvision skips the boot git clone and checkout follower (for tests/fixtures).
func WithSkipProvision(skip bool) RuntimeOption {
	return func(o *runtimeOptions) { o.skipClone = skip }
}

// WithSkipCapabilityProbe skips boot-time harness CLI probing (for tests/fixtures).
func WithSkipCapabilityProbe(skip bool) RuntimeOption {
	return func(o *runtimeOptions) { o.skipProbe = skip }
}

// WithClock overrides the millisecond epoch clock used by credential grace and keepers.
func WithClock(clock func() int64) RuntimeOption {
	return func(o *runtimeOptions) { o.clock = clock }
}

// Runtime owns the full project-mode daemon lifecycle:
// boot provision, checkout follower, hook webhook, control socket, reverse tunnel,
// session/front-desk keepers, named agents, and loopback HTTP/WS API.
type Runtime struct {
	cfg          Config
	logger       *slog.Logger
	workspaceDir string
	opts         runtimeOptions

	credentials    *SessionCredentialStore
	sessionStore   *codingagents.AgentSessionStore
	surfaces       *codingagents.AgentSurfaceConfigurations
	api            *ProjectsAPI
	hooks          *HookWebhook
	controlSocket  *ControlSocket
	apiServer      *httpapi.Server
	hooksServer    *httpapi.Server
	transcriptTail *codingagents.AgentTranscriptTailService
	store          *commands.CommandStore
	logs           *commands.CommandLogService
	lifecycle      *commands.CommandLifecycleService
	registry       *commands.CommandRegistry
	cmdService     *commands.CommandService
	projContext    *daemonProjectContext

	mu               sync.Mutex
	provisioned      atomic.Bool
	provisionStarted atomic.Bool
	started          bool
	closed           bool
	checkoutFollower *follower.CheckoutFollower
	frontDesk        *FrontDeskKeeper
	frontDeskInbox   *FrontDeskInbox
	sessionKeeper    *SessionKeeper
	namedAgents      *NamedAgentHost
	workLinks        *codingagents.WorkLinkProjects
}

// NewRuntime constructs a project-mode Runtime from cfg, validating any injected
// agent configuration document up front (matching AgentConfigurationBoot.materialize).
func NewRuntime(cfg Config, opts ...RuntimeOption) (*Runtime, error) {
	var o runtimeOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	if strings.TrimSpace(o.workspaceDir) == "" {
		o.workspaceDir = DefaultWorkspaceDir
	}
	if o.clock == nil {
		o.clock = func() int64 { return time.Now().UnixMilli() }
	}
	if cfg.BuildVersion == "" && buildinfo.Version != "" {
		cfg.BuildVersion = buildinfo.Version
	}
	if cfg.BuildTime == "" && buildinfo.BuildTime != "" {
		cfg.BuildTime = buildinfo.BuildTime
	}

	surfaces, err := materializeAgentConfiguration(cfg.AgentConfiguration, cfg.AgentConfigurationPath, o.logger)
	if err != nil {
		return nil, err
	}

	for _, warn := range cfg.Warnings {
		o.logger.Warn("project mode setting ignored", "reason", daemonlog.ConfigInvalid, "warning", warn)
	}

	rawToken := func() string { return strings.TrimSpace(cfg.Token) }
	tokenSubject := func() string { return strings.TrimSpace(cfg.TokenSubject) }
	creds := NewSessionCredentialStore(rawToken, tokenSubject, o.clock)
	creds.OpenWindow(cfg.SessionCredentialsGrace)

	api := NewProjectsAPI(o.logger)
	api.WireSessions(creds)

	rt := &Runtime{
		cfg:          cfg,
		logger:       o.logger,
		workspaceDir: o.workspaceDir,
		opts:         o,
		credentials:  creds,
		sessionStore: codingagents.NewAgentSessionStore(codingagents.DefaultMaxAgentSessions),
		surfaces:     surfaces,
		api:          api,
	}

	rt.hooks = NewHookWebhookWithOptions(func(msg Message) {
		if rt.controlSocket != nil {
			rt.controlSocket.Send(msg)
		}
	}, func() time.Time { return time.UnixMilli(o.clock()) }, o.logger)

	rt.controlSocket = NewControlSocket(ControlSocketConfig{
		URL:                 cfg.URL,
		Token:               cfg.Token,
		ProjectID:           cfg.ProjectID,
		RepoName:            cfg.RepoName,
		BuildVersion:        cfg.BuildVersion,
		BuildTime:           cfg.BuildTime,
		HeartbeatInterval:   cfg.HeartbeatInterval,
		ReconnectMaxBackoff: cfg.ReconnectMaxBackoff,
		APIPort:             cfg.APIPort,
		APIPortFunc: func() int {
			if rt.apiServer != nil {
				if p := rt.apiServer.Port(); p > 0 {
					return p
				}
			}
			return cfg.APIPort
		},
		WorkspaceDir: o.workspaceDir,
		Logger:       o.logger,
		Hooks:        rt.hooks,
		Credentials:  creds,
		OnSessions: func(frame Sessions) {
			rt.mu.Lock()
			sk := rt.sessionKeeper
			rt.mu.Unlock()
			if sk != nil {
				sk.Apply(frame)
			}
		},
	})

	hooksSrv, err := httpapi.NewHooksServer(httpapi.HooksConfig{
		Port: cfg.HooksPort,
	}, rt.hooks.HandleHTTP)
	if err != nil {
		return nil, fmt.Errorf("projectmode: create hooks server: %w", err)
	}
	rt.hooksServer = hooksSrv

	if strings.TrimSpace(cfg.APIToken) != "" {
		apiSrv, err := httpapi.NewAPIServer(httpapi.APIConfig{
			BindAddress: cfg.APIBindAddress,
			Port:        cfg.APIPort,
			APIToken:    cfg.APIToken,
			BasePath:    cfg.APIBasePath,
		}, rt.api)
		if err != nil {
			return nil, fmt.Errorf("projectmode: create API server: %w", err)
		}
		rt.apiServer = apiSrv
	}

	return rt, nil
}

// NewFixtureRuntime builds a Runtime wired with in-memory commands/store/registry/API
// without starting listeners, dial loops, git clone, or capability probes.
// Intended for contract verification against qits-projects-daemon golden masters.
func NewFixtureRuntime(cfg Config, opts ...RuntimeOption) (*Runtime, error) {
	baseOpts := append([]RuntimeOption{
		WithSkipProvision(true),
		WithSkipCapabilityProbe(true),
	}, opts...)
	rt, err := NewRuntime(cfg, baseOpts...)
	if err != nil {
		return nil, err
	}
	rt.provisioned.Store(true)
	rt.wireCapabilities()
	return rt, nil
}

// Start begins serving hooks, running boot provision (async), wiring capabilities,
// starting the checkout follower and keepers, binding the API server, and dialing home.
func (r *Runtime) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	r.mu.Unlock()

	if strings.TrimSpace(r.cfg.URL) == "" {
		r.logger.Warn("No qits.projects-daemon.url configured — projects-daemon is idle.", "reason", daemonlog.NotConfigured)
		return nil
	}

	if err := r.hooksServer.Start(); err != nil {
		r.logger.Error("projects-daemon hook webhook failed to bind", "reason", daemonlog.BindFailed, "port", r.cfg.HooksPort, "err", err)
	}

	if r.opts.skipClone {
		r.provisioned.Store(true)
		r.wireCapabilities()
		r.startAPI()
	} else {
		r.startProvisioning()
	}

	r.controlSocket.Start(ctx)
	return nil
}

// Run starts the runtime and blocks until ctx is canceled, then closes gracefully.
func (r *Runtime) Run(ctx context.Context) error {
	if err := r.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.Close(shutdownCtx)
}

// Close tears down keepers, live agents, checkout follower, servers, and control socket
// in the same shutdown ordering as ControlSocket.stop().
func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	fk := r.frontDesk
	sk := r.sessionKeeper
	inbox := r.frontDeskInbox
	named := r.namedAgents
	follower := r.checkoutFollower
	tail := r.transcriptTail
	reg := r.registry
	r.mu.Unlock()

	if fk != nil {
		fk.Stop()
	}
	if sk != nil {
		sk.Stop()
	}
	if inbox != nil {
		inbox.Stop()
	}
	if named != nil {
		named.Stop()
	}
	if reg != nil {
		reg.Shutdown(r.cfg.TermGrace)
	}
	if follower != nil {
		follower.Stop()
	}
	var errs []error
	if r.apiServer != nil {
		if err := r.apiServer.Close(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	if r.hooksServer != nil {
		if err := r.hooksServer.Close(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	if tail != nil {
		tail.Close()
	}
	if r.controlSocket != nil {
		if err := r.controlSocket.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// APIHandler returns the ProjectsAPI http.Handler (without bearer middleware).
func (r *Runtime) APIHandler() http.Handler { return r.api }

// API returns the underlying *ProjectsAPI.
func (r *Runtime) API() *ProjectsAPI { return r.api }

// ControlSocket returns the runtime's ControlSocket.
func (r *Runtime) ControlSocket() *ControlSocket { return r.controlSocket }

// Hooks returns the runtime's HookWebhook.
func (r *Runtime) Hooks() *HookWebhook { return r.hooks }

// Credentials returns the runtime's SessionCredentialStore.
func (r *Runtime) Credentials() *SessionCredentialStore { return r.credentials }

// Store returns the runtime's CommandStore (nil until wired).
func (r *Runtime) Store() *commands.CommandStore { return r.store }

// Registry returns the runtime's CommandRegistry (nil until wired).
func (r *Runtime) Registry() *commands.CommandRegistry { return r.registry }

// SessionStore returns the runtime's AgentSessionStore.
func (r *Runtime) SessionStore() *codingagents.AgentSessionStore { return r.sessionStore }

// CommandService returns the runtime's CommandService (nil until wired).
func (r *Runtime) CommandService() *commands.CommandService { return r.cmdService }

// SessionKeeper returns the runtime's SessionKeeper (nil until wired).
func (r *Runtime) SessionKeeper() *SessionKeeper {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionKeeper
}

// FrontDeskKeeper returns the runtime's FrontDeskKeeper (nil until wired).
func (r *Runtime) FrontDeskKeeper() *FrontDeskKeeper {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frontDesk
}

// FrontDeskInbox returns the runtime's FrontDeskInbox (nil until wired).
func (r *Runtime) FrontDeskInbox() *FrontDeskInbox {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frontDeskInbox
}

// NamedAgents returns the runtime's NamedAgentHost (nil until wired).
func (r *Runtime) NamedAgents() *NamedAgentHost {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.namedAgents
}

// APIServer returns the bearer-authenticated loopback API server (nil if APIToken empty).
func (r *Runtime) APIServer() *httpapi.Server { return r.apiServer }

// HooksServer returns the loopback hook webhook server.
func (r *Runtime) HooksServer() *httpapi.Server { return r.hooksServer }

// SeedSessions seeds desired sessions and reported states into SessionKeeper (for contract fixtures).
func (r *Runtime) SeedSessions(frame Sessions, reports []ReportedSession) {
	r.mu.Lock()
	sk := r.sessionKeeper
	r.mu.Unlock()
	if sk != nil {
		sk.seedFixture(frame, reports)
	}
}

// WireFixtureFrontDesk replaces the front desk inbox (for contract fixtures).
func (r *Runtime) WireFixtureFrontDesk(inbox *FrontDeskInbox) {
	r.mu.Lock()
	r.frontDeskInbox = inbox
	r.mu.Unlock()
	r.api.WireFrontDesk(inbox)
}

// WireFixtureNamedAgents replaces the named agent host (for contract fixtures).
func (r *Runtime) WireFixtureNamedAgents(host *NamedAgentHost) {
	r.mu.Lock()
	r.namedAgents = host
	r.mu.Unlock()
	r.api.WireNamedAgents(host)
}

// WireFixtureCapabilities updates the capabilities reported by GET /agents/available.
func (r *Runtime) WireFixtureCapabilities(caps []codingagents.HarnessCapabilities, imageVersion, reportedBy string) {
	r.api.mu.Lock()
	defer r.api.mu.Unlock()
	r.api.agentCapabilities = append([]codingagents.HarnessCapabilities(nil), caps...)
	r.api.imageVersion = imageVersion
	r.api.reportedBy = reportedBy
}

func (r *Runtime) startProvisioning() {
	if !r.provisionStarted.CompareAndSwap(false, true) {
		return
	}
	go func() {
		gitAuth := ""
		if t := strings.TrimSpace(r.cfg.Token); t != "" {
			gitAuth = "Bearer " + t
		}
		env := ProvisionEnv{
			ProjectID:        r.cfg.ProjectID,
			RepoName:         r.cfg.RepoName,
			GitBaseURL:       r.cfg.GitBase,
			GitAuthorization: gitAuth,
		}
		ok := ProvisionInto(r.workspaceDir, env, r.controlSocket.Send)
		r.provisioned.Store(ok)
		r.wireCapabilities()
		r.startAPI()
		r.followCheckout()
		r.keepFrontDesk()
	}()
}

func (r *Runtime) startAPI() {
	if r.apiServer == nil {
		r.logger.Warn("No qits.projects-daemon.api-token configured — the API stays unbound.", "reason", daemonlog.NotConfigured)
		return
	}
	if err := r.apiServer.Start(); err != nil {
		r.logger.Error("projects-daemon API failed to bind", "reason", daemonlog.BindFailed, "addr", r.apiServer.Addr(), "err", err)
		return
	}
	r.logger.Info("projects-daemon API listening", "addr", r.apiServer.Addr())
}

func (r *Runtime) followCheckout() {
	if !r.provisioned.Load() {
		return
	}
	checkout := follower.NewCheckoutFollower(follower.CheckoutFollowerConfig{
		Enabled:        r.cfg.CheckoutFollow,
		Binary:         follower.DefaultCheckoutBinary,
		CheckoutPath:   r.workspaceDir,
		GitBase:        r.cfg.GitBase,
		BackoffInitial: follower.DefaultFollowerBackoffInitial,
		BackoffMax:     follower.DefaultFollowerBackoffMax,
		RunReset:       follower.DefaultFollowerRunReset,
		MaxRuns:        follower.DefaultFollowerMaxRuns,
		TermGrace:      r.cfg.TermGrace,
		Emit:           func(level, message string) { r.controlSocket.Send(DaemonLog{Level: level, Message: message}) },
	})
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.checkoutFollower = checkout
	r.mu.Unlock()
	checkout.Start()
}

func (r *Runtime) keepFrontDesk() {
	r.mu.Lock()
	sk := r.sessionKeeper
	fk := r.frontDesk
	r.mu.Unlock()

	if !r.provisioned.Load() {
		if sk != nil {
			sk.Refuse("the boot provision failed: there is no checkout to run a session in")
		}
		return
	}
	if fk != nil {
		fk.Start()
	}
	if sk != nil {
		sk.Start()
	}
}

func (r *Runtime) wireCapabilities() {
	projCtx := &daemonProjectContext{
		projectID: r.cfg.ProjectID,
		repoName:  r.cfg.RepoName,
		branch:    func() string { return "" },
		commitHash: func() string {
			if !r.provisioned.Load() {
				return ""
			}
			return HeadIn(r.workspaceDir)
		},
	}
	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	// The daemon's own environment holds the credentials its children must not echo (qits-4720).
	logs.SetRedactor(redact.FromEnviron(os.Environ()))
	nudge := func() {
		r.api.CommandsChanged()
		if strings.TrimSpace(r.cfg.ProjectID) != "" {
			r.controlSocket.Send(ProjectChanged{ProjectID: r.cfg.ProjectID, Topic: "COMMANDS"})
		}
	}
	lifecycle := commands.NewCommandLifecycleService(store, nudge)
	registry := commands.NewCommandRegistry(r.workspaceDir, r.cfg.TermGrace)

	actions := r.opts.actions
	if actions == nil {
		actions = noDeclaredActions{}
	}
	cmdService := commands.NewCommandService(
		store,
		registry,
		lifecycle,
		logs,
		projCtx,
		ScrubActionResolver(actions),
	)

	r.store = store
	r.logs = logs
	r.lifecycle = lifecycle
	r.registry = registry
	r.cmdService = cmdService
	r.projContext = projCtx
	r.api.WireCommands(cmdService, registry, projCtx)

	r.wireAgents(store, logs, cmdService, registry, projCtx, nudge)
	r.logger.Info("projects-daemon API wired", "projectId", r.cfg.ProjectID)
}

func (r *Runtime) wireAgents(
	store *commands.CommandStore,
	logs *commands.CommandLogService,
	cmdService *commands.CommandService,
	registry *commands.CommandRegistry,
	projCtx *daemonProjectContext,
	nudge func(),
) {
	workLinks := codingagents.NewWorkLinkProjects(r.cfg.Domain, func() string {
		return strings.TrimSpace(r.cfg.Token)
	})
	if !r.opts.skipProbe {
		workLinks.Start()
	}
	r.workLinks = workLinks

	defaults := &daemonAgentDefaults{
		defaultType:      r.cfg.AgentDefaultType,
		activityTracking: r.cfg.AgentActivityTrackingEnabled,
		surfaces:         r.surfaces,
		ambientFacts:     ambientFactsOf(r.cfg.ProjectID, r.cfg.RepoName),
		platformDomain:   strings.TrimSpace(r.cfg.Domain),
		workLinks:        workLinks,
	}

	rawProcesses := r.opts.processes
	if rawProcesses == nil {
		rawProcesses = codingagents.NewLocalProcessExecutor()
	}
	processes := ScrubProcessRunner(rawProcesses)

	transcripts := codingagents.NewAgentTranscriptService(store, logs, r.sessionStore, r.cfg.ClaudeMount, nudge)
	tail := codingagents.NewAgentTranscriptTailService(transcripts, logs, r.cfg.TranscriptTailPollInterval)
	if !r.opts.skipProbe {
		tail.Start()
	}
	r.transcriptTail = tail

	authStatus := codingagents.NewAgentAuthStatus(processes, r.cfg.ClaudeMount, r.workspaceDir)
	agentCommands := ScrubAgentCommands(codingagents.NewCommandsAgentCommands(cmdService, registry, store))
	mcpAdapter := projectMcpAdapter{
		servers: NewProjectMcpServers(r.cfg.PlatformMCPURL, r.cfg.Token),
	}

	launch := codingagents.NewAgentLaunchService(
		agentCommands,
		authStatus,
		transcripts,
		tail,
		defaults,
		mcpAdapter,
		projCtx,
		r.cfg.ClaudeMount,
		r.cfg.HooksPort,
		TaskPromptBootstrap,
	)
	r.hooks.SetAgentLaunch(launch)

	preflight := DefaultClaudeTokenPreflight(
		r.cfg.ClaudeMount,
		r.cfg.ClaudeConfigDir,
		os.TempDir(),
		r.logger,
	)
	deliverySettings := DeliverySettings{
		Enabled:      r.cfg.Delivery,
		Token:        r.cfg.DeliveryToken,
		TokenSubject: r.cfg.DeliveryTokenSubject,
	}
	frontDeskCred := NewFrontDeskCredential(deliverySettings, r.credentials, r.cfg.ProjectID)
	fk := NewFrontDeskKeeper(
		r.cfg.Lifecycle,
		frontDeskCred,
		NewProductionFrontDeskDesk(launch, store, registry, r.cfg.ClaudeMount, preflight),
		DefaultSessionTiming,
		NewWorkerScheduler(),
		r.opts.clock,
		r.controlSocket.Send,
		NewFrontDeskSessionRecord(r.cfg.ClaudeMount, r.cfg.ProjectID),
	)
	sk := NewSessionKeeper(
		fk,
		r.credentials,
		NewProductionKeeperDesk(launch, store, registry, r.cfg.ClaudeMount, preflight),
		DefaultSessionTiming,
		NewWorkerScheduler(),
		r.opts.clock,
		r.controlSocket.Send,
		func(key string) *FrontDeskSessionRecord {
			return SessionRecordForKey(r.cfg.ClaudeMount, r.cfg.ProjectID, key)
		},
	)
	r.controlSocket.cfg.Sessions = sk

	if held := r.controlSocket.LastSessions(); held != nil {
		sk.Apply(*held)
	}

	deskSession := newProductionDeskSession(store, registry, agentCommands, r.hooks.LastState)
	transcriptLines := func(commandID string) []string {
		lines := logs.Log(commandID, "", commands.LogChannelTranscript)
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = l.Content
		}
		return out
	}

	inbox := NewFrontDeskInbox(
		fk.KeptCommandID,
		deskSession,
		transcriptLines,
		NewWorkerScheduler(),
		r.opts.clock,
	)
	fk.PromptResumesTo(func(text string) {
		inbox.Prompt(text)
	})
	named := NewNamedAgentHost(
		sk.NamedAgents,
		deskSession,
		transcriptLines,
		NewWorkerScheduler(),
		r.opts.clock,
	)
	r.hooks.SetActivityListener(func(commandID, state string) {
		inbox.OnActivity(commandID, state)
		named.OnActivity(commandID, state)
	})

	r.mu.Lock()
	r.frontDesk = fk
	r.sessionKeeper = sk
	r.frontDeskInbox = inbox
	r.namedAgents = named
	r.mu.Unlock()

	r.api.WireFrontDesk(inbox)
	r.api.WireNamedAgents(named)
	r.api.WireSessionKeys(sk.SessionKeyOf)

	var caps []codingagents.HarnessCapabilities
	if !r.opts.skipProbe {
		caps = codingagents.NewHarnessCapabilityService(processes, authStatus, r.cfg.ClaudeMount, r.workspaceDir).ReportAll()
	}
	reportedBy := ""
	if strings.TrimSpace(r.cfg.ProjectID) != "" {
		reportedBy = "project-agent/" + r.cfg.ProjectID
	}
	r.api.WireAgents(
		launch,
		codingagents.NewAgentSessionQueryService(store, r.sessionStore),
		defaults,
		caps,
		strings.TrimSpace(r.cfg.ImageVersion),
		reportedBy,
	)
}

// --- Supporting adapters ---

type productionDeskSession struct {
	store    *commands.CommandStore
	registry *commands.CommandRegistry
	commands codingagents.AgentCommands
	activity func(commandID string) (string, bool)
}

func newProductionDeskSession(
	store *commands.CommandStore,
	registry *commands.CommandRegistry,
	agentCmds codingagents.AgentCommands,
	activity func(commandID string) (string, bool),
) DeskSession {
	return &productionDeskSession{
		store:    store,
		registry: registry,
		commands: agentCmds,
		activity: activity,
	}
}

func (s *productionDeskSession) Running(commandID string) bool {
	cmd, ok := s.store.Find(commandID)
	return ok && cmd.IsRunning() && s.registry.IsRunning(commandID)
}

func (s *productionDeskSession) ActivityState(commandID string) (string, bool) {
	if s.activity == nil {
		return "", false
	}
	return s.activity(commandID)
}

func (s *productionDeskSession) Send(commandID, text string) commands.GuardedInput {
	return s.commands.SendKeystrokesUnlessDraft(commandID, text)
}

func (s *productionDeskSession) Submit(commandID string) bool {
	return s.registry.Input(commandID, codingagents.TurnEnter())
}

func (s *productionDeskSession) HasDraft(commandID string) bool {
	return s.registry.HasDraft(commandID)
}

type daemonProjectContext struct {
	projectID  string
	repoName   string
	branch     func() string
	commitHash func() string
}

func (c *daemonProjectContext) ProjectID() string { return c.projectID }
func (c *daemonProjectContext) RepoName() string  { return c.repoName }
func (c *daemonProjectContext) Branch() string {
	if c.branch == nil {
		return ""
	}
	return c.branch()
}
func (c *daemonProjectContext) CommitHash() string {
	if c.commitHash == nil {
		return ""
	}
	return c.commitHash()
}

type noDeclaredActions struct{}

func (noDeclaredActions) Resolve(string) (commands.ResolvedAction, bool) {
	return commands.ResolvedAction{}, false
}

func (noDeclaredActions) Actions() []commands.ResolvedAction {
	return []commands.ResolvedAction{}
}

type daemonAgentDefaults struct {
	defaultType      string
	activityTracking bool
	surfaces         *codingagents.AgentSurfaceConfigurations
	ambientFacts     map[string]string
	platformDomain   string
	workLinks        *codingagents.WorkLinkProjects
}

func (d *daemonAgentDefaults) DefaultAgentType() codingagents.AgentType {
	if parsed, ok := codingagents.ParseAgentType(d.defaultType); ok {
		return parsed
	}
	return codingagents.AgentTypeClaude
}

func (d *daemonAgentDefaults) ActivityTrackingEnabled() bool { return d.activityTracking }
func (d *daemonAgentDefaults) RefinementModel() string       { return "" }

func (d *daemonAgentDefaults) Resolve(requested codingagents.AgentType) codingagents.AgentType {
	if requested != "" {
		return requested
	}
	return d.DefaultAgentType()
}

func (d *daemonAgentDefaults) SurfaceConfigurations() *codingagents.AgentSurfaceConfigurations {
	if d.surfaces == nil {
		return codingagents.ShippedSurfaceConfigurations()
	}
	return d.surfaces
}

func (d *daemonAgentDefaults) AmbientFacts() map[string]string { return d.ambientFacts }
func (d *daemonAgentDefaults) EntityID() string                { return "" }
func (d *daemonAgentDefaults) EntityBlocked() bool             { return false }
func (d *daemonAgentDefaults) EntityTitle() string             { return "" }
func (d *daemonAgentDefaults) EntityStatus() string            { return "" }
func (d *daemonAgentDefaults) WorkLinksEnabled() bool          { return true }
func (d *daemonAgentDefaults) PlatformDomain() string          { return d.platformDomain }

func (d *daemonAgentDefaults) WorkLinkProjects() []string {
	set := make(map[string]struct{})
	for _, s := range codingagents.DefaultWorkLinkProjects(d.EntityID()) {
		set[s] = struct{}{}
	}
	if d.workLinks != nil {
		for _, s := range d.workLinks.Slugs() {
			set[s] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func ambientFactsOf(projectID, repoName string) map[string]string {
	facts := make(map[string]string)
	if strings.TrimSpace(projectID) != "" {
		facts["project"] = projectID
	}
	if strings.TrimSpace(repoName) != "" {
		facts["repository"] = repoName
	}
	return facts
}

type projectMcpAdapter struct {
	servers *ProjectMcpServers
}

func (a projectMcpAdapter) ServersFor(scope codingagents.AgentMcpScope) []codingagents.ScopedMcp {
	if a.servers == nil {
		return nil
	}
	specs := a.servers.ServersFor(string(scope))
	out := make([]codingagents.ScopedMcp, len(specs))
	for i, s := range specs {
		out[i] = codingagents.ScopedMcp{
			Key:          s.Name,
			URL:          s.URL,
			AllowedTools: s.AllowedTools,
			Headers:      s.Headers,
		}
	}
	return out
}

func (a projectMcpAdapter) ServerFor(key string, scope codingagents.AgentMcpScope) (codingagents.ScopedMcp, bool) {
	for _, s := range a.ServersFor(scope) {
		if s.Key == key {
			return s, true
		}
	}
	return codingagents.ScopedMcp{}, false
}

func (a projectMcpAdapter) LocalServers() []codingagents.LocalMcp { return nil }

func (a projectMcpAdapter) PlatformHeaders() map[string]string {
	if a.servers == nil {
		return map[string]string{}
	}
	return a.servers.PlatformHeaders()
}

func materializeAgentConfiguration(document, target string, logger *slog.Logger) (*codingagents.AgentSurfaceConfigurations, error) {
	doc := strings.TrimSpace(document)
	path := strings.TrimSpace(target)
	if doc == "" && path == "" {
		logger.Info("No agent configuration injected — every surface launches on shipped constants.")
		return codingagents.ShippedSurfaceConfigurations(), nil
	}
	if doc == "" {
		return nil, fmt.Errorf("agent configuration path %s was set but QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION is empty", path)
	}
	if path == "" {
		return nil, errors.New("an agent configuration document was injected with no path (QITS_PROJECTS_DAEMON_AGENT_CONFIGURATION_PATH is empty)")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("could not create agent configuration directory for %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		return nil, fmt.Errorf("could not write agent configuration to %s: %w", path, err)
	}
	cfgs, err := codingagents.ReadAgentSurfaceConfigurations(path)
	if err != nil {
		return nil, err
	}
	logger.Info("Agent configuration materialized", "path", path)
	return cfgs, nil
}
