package workspacemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// Constants matching Java's AgentRuntime.
const (
	AgentMetadataFile      = "agent.json"
	AgentIDEnvVar          = "QITS_AGENT_ID"
	WorkIDEnvVar           = "QITS_WORK_ID"
	WorktreeCheckoutEnvVar = "QITS_WORKTREE_CHECKOUT"
	WorktreeWrapperEnvVar  = "QITS_WORKTREE_WRAPPER"
	// WorktreeCommandsEnvVar switches the `qits worktree` commands off when "false".
	WorktreeCommandsEnvVar = "QITS_WORKTREE_COMMANDS"
	// DefaultAgyReadySettle is how long after an interactive Antigravity terminal's first PTY output
	// the daemon waits before synthesizing an IDLE SessionStart when no hook has arrived yet.
	DefaultAgyReadySettle = 2 * time.Second
	runCommandBufSize     = 4096
)

var runtimeSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// AgentStartRequest is the input for POST /agent-worktrees.
type AgentStartRequest struct {
	AgentID       string
	WorkID        string
	EntityID      string
	WrapperBranch string
	Harness       apigen.AgentType
	// Model overrides the surface or harness default model when non-empty.
	Model string
	// Effort overrides the surface or harness default reasoning effort when non-empty.
	Effort    string
	SessionID string
	// NewSession starts an empty session, whatever the agent had (qits-5513). A harness that runs stays.
	NewSession  bool
	Env         map[string]string
	Instruction string
	Surface     apigen.AgentSurface
	Mode        apigen.AgentLaunchMode
	Entity      *codingagents.EntityFacts
	Restorable  bool
	Standing    bool
	// Adhoc is an agent a person leads (qits-4756): a worktree of its own as a work agent has, but
	// WorkID may be blank, now or for good.
	Adhoc bool
	// InstructionID makes Instruction a message with an id, as Say has it.
	InstructionID string
	// SessionName is what the host calls the session of an ad-hoc (qits-5063) or a standing agent (qits-5619);
	// "" keeps the name.
	SessionName string
	// Projects are the slugs of other projects in which the agent needs a worktree (qits-5430). None that
	// it has already goes when it is not among them.
	Projects []string
	// Project is the slug of the project in whose checkout a standing agent starts (room_directory.go), ""
	// for the workspace's own.
	Project string
	// AgyTermsAccepted: the owner has accepted Antigravity's terms (codingagents/agy_first_start.go).
	AgyTermsAccepted bool
}

// AgentStarted is the result of POST /agent-worktrees.
type AgentStarted struct {
	AgentID   string
	Path      string
	CommandID string
	Launched  bool
	Resumed   bool
	SessionID *string
	// InstructionState is what became of an instruction with an id, else "".
	InstructionState string
	// Missing are requested projects that do not have a worktree yet, omitted when empty.
	Missing []MissingProjectWorktree
}

// AgentTurnResult is the result of POST /agent-worktrees/{agentId}/turn.
type AgentTurnResult struct {
	Delivered bool
	CommandID string
	Kind      string
	Restarted bool
	// Held: the turn waits until an ad-hoc agent's input line is free, or for the harness to start.
	Held bool

	// For a message with an id only.
	State   string
	TakenAt string
	Reason  string
	// Dropped: a goal that was not typed, and is not kept.
	Dropped bool
}

// AgentView is one entry of GET /agent-worktrees and GET /agent-worktrees/{agentId}.
type AgentView struct {
	AgentID string
	// WorkQualifiedID is the agent's work item as a person names it; nil when the start did not say.
	WorkQualifiedID *string
	WrapperBranch   *string
	Path            string
	HarnessRunning  bool
	CommandID       *string
	SessionID       *string
	Repositories    []RepoState
	Adhoc           bool
}

// AgentSeat holds everything needed to construct a per-agent AgentLaunchService.
type AgentSeat struct {
	AgentID       string
	WorkID        string
	EntityID      string
	WrapperBranch string
	Directory     string
	Entity        *codingagents.EntityFacts
	Commands      codingagents.AgentCommands
	Credential    string
}

// InterruptOutcome is the outcome of POST /agent-worktrees/{agentId}/interrupt.
type InterruptOutcome int

const (
	InterruptOutcomeInterrupted InterruptOutcome = iota
	InterruptOutcomeNoHarness
	InterruptOutcomeNotTerminal
	InterruptOutcomeNotStarted
)

// LaunchServiceFactory builds a per-agent AgentLaunchService.
type LaunchServiceFactory func(seat AgentSeat) *codingagents.AgentLaunchService

// SessionMissingError indicates a restorable start whose session files are absent (409).
type SessionMissingError struct {
	SessionID string
}

func (e *SessionMissingError) Error() string {
	return "No files for session " + e.SessionID + " here; restore them and start again"
}

// The codes of a 404 about an agent (qits-4385).
const (
	// CodeNoSuchAgent: the daemon holds no worktree and no standing record of it.
	CodeNoSuchAgent = "NO_SUCH_AGENT"
	// CodeAgentNotStarted: this process has not started it since it came up. Its worktrees may be
	// here all the same, with work in them.
	CodeAgentNotStarted = "AGENT_NOT_STARTED"
)

// UnknownAgentError indicates an agent is not started or has no worktree here (404).
type UnknownAgentError struct {
	AgentID string
	// NotStarted is an agent only looked for among the started ones, not on disk.
	NotStarted bool
}

// Code names which of the two it is.
func (e *UnknownAgentError) Code() string {
	if e.NotStarted {
		return CodeAgentNotStarted
	}
	return CodeNoSuchAgent
}

func (e *UnknownAgentError) Error() string {
	return "Agent " + e.AgentID + " is not started in this workspace; POST agent-worktrees starts it"
}

type runtimeAgent struct {
	agentID       string
	workID        string
	entityID      string
	wrapperBranch string
	harness       apigen.AgentType
	model         string
	effort        string
	sessionID     string
	env           map[string]string
	surface       apigen.AgentSurface
	mode          apigen.AgentLaunchMode
	standing      bool
	// agyTermsAccepted is AgentStartRequest's.
	agyTermsAccepted bool
	commandID        string
	launching        string // the command of a launch that has not returned yet
	launches         int    // how many of them there are
	directory        string
	project          string // whose checkout directory is, "" for the workspace's own or a worktree
	launch           *codingagents.AgentLaunchService
	restoreAsked     string
	restoreSince     time.Time // when the host was first asked, and what it restored since
	restoredFiles    int
	restoredBytes    int64
	adhoc            bool
	// notificationsBlocked: the person holds every platform message, also on disk (notification_block.go).
	notificationsBlocked bool
	person               personTurns
	hooks                map[string]*harnessHooks // by command
	message              *agentMessage
	taken                []*takenMessage // what may be taken back yet, oldest first (taken_back.go)
	looking              bool            // a hook's look into the session files still runs
	prompt               *lastPrompt     // what an Esc may put back into the input line (came_back.go)
	cameBack             []*cameBack     // a person's prompts of which one may be there since the daemon's Esc
	escaped              lastEscape
	escaping             sync.Mutex // held for one Esc of the daemon
	lastTaken            string     // the id of the last message that a session took, also on disk
	lastTakenAt          string
	unconfirmed          bool    // it was logged that nothing confirms this harness's messages
	lastGoal             string  // the platform's last one that was typed, to tell it from a person's; also on disk
	personGoal           string  // the command in which the person set a goal
	goalEnds             goalEnd // the platform's goal that waits for its /goal clear (clear_goal.go)
	goalCleared          goalEnd // the last one that got it
	// sessionName is what the session has to be called, "" when the host said nothing.
	// carriedName is what it is called as far as this daemon knows, also on disk (session_name.go).
	sessionName    string
	carriedName    string
	given          givenTitle
	interruptWatch interruptWatch
}

type agentMetadata struct {
	AgentID       string  `json:"agentId"`
	WorkID        *string `json:"workId"`
	EntityID      *string `json:"entityId"`
	WrapperBranch *string `json:"wrapperBranch"`
	Harness       *string `json:"harness"`
	SessionID     *string `json:"sessionId"`
	Standing      bool    `json:"standing,omitempty"`
	Adhoc         bool    `json:"adhoc,omitempty"`
	LastTaken     string  `json:"lastTakenMessage,omitempty"`
	LastTakenAt   string  `json:"lastTakenAt,omitempty"`
	SessionName   string  `json:"sessionName,omitempty"`
	LastGoal      string  `json:"lastGoal,omitempty"`
	Project       string  `json:"project,omitempty"`

	NotificationsBlocked bool `json:"notificationsBlocked,omitempty"`
}

// AgentRuntime manages all hosted agents, their worktrees, harnesses, metadata,
// session restoration, and terminal turn gating.
//
// 1:1 port of Java's AgentRuntime.
type AgentRuntime struct {
	worktrees       *AgentWorktrees
	projects        *ProjectWorktrees
	readOnly        bool
	store           *commands.CommandStore
	registry        *commands.CommandRegistry
	commands        codingagents.AgentCommands
	factory         LaunchServiceFactory
	claudeMount     string
	sessionFiles    *SessionFiles
	memory          *MemoryFiles
	formerBase      string
	otherProjects   string // the directory of the other projects' checkouts, or blank
	images          *AgentImages
	pitchRasterizer PitchRasterizer
	audio           *AudioBridge
	terminalTurns   *TerminalTurnGate
	inFlight        func(commandID string) bool
	busySeq         func(commandID string) (uint64, bool)
	onInterruptIdle func(commandID string, expectedHookSeq uint64) bool
	logger          *slog.Logger
	spans           *telemetry.Spans
	heldTurnRetry   time.Duration
	serviceLink     func() (up bool, since time.Time)
	onAgyReady      func(commandID, sessionID string)
	onDialog        func(commandID string)
	agyReadySettle  time.Duration

	messagePatience       time.Duration
	promptLines           func(path string, offset int64) []string
	lookBack              func(path string, offset int64, text, mark string, unopened bool) transcript.Fate
	restSettle            time.Duration
	goalStall             time.Duration
	interruptPollInterval time.Duration
	interruptSettle       time.Duration
	interruptWatchTimeout time.Duration

	mu            sync.Mutex
	closed        bool
	closedCh      chan struct{}
	agents        map[string]*runtimeAgent
	stopped       map[string]*KillWatchOwner
	daemonStops   map[string]struct{}
	commandAgents map[string]string
}

// AgentRuntimeConfig configures AgentRuntime.
type AgentRuntimeConfig struct {
	Worktrees *AgentWorktrees
	// Projects also has the worktrees in the other projects; nil for Worktrees alone.
	Projects *ProjectWorktrees
	// ReadOnly: every agent reads the one checkout, and none gets a worktree (qits-4851).
	ReadOnly    bool
	Store       *commands.CommandStore
	Registry    *commands.CommandRegistry
	Commands    codingagents.AgentCommands
	Factory     LaunchServiceFactory
	ClaudeMount string
	// FormerBase is the path that Base has in a workspace that was not filled, or blank in one that was
	// not: what Claude Code keeps for it is taken over (former_folder.go), the memory through Memory.
	FormerBase string
	Memory     *MemoryFiles
	// OtherProjectsDir holds the checkouts of the other projects, blank where there are none.
	OtherProjectsDir string
	// ImagesDir holds the pasted images; DefaultAgentImagesDir when blank.
	ImagesDir string
	// PitchRasterizer renders scriptless pitch HTML to PNG; defaults to ChromiumPitchRasterizer.
	PitchRasterizer PitchRasterizer
	// ReadyTimeout is how long a harness may take to its first hook. After that a turn without an id
	// is refused. Nothing is typed before the hook, or before Antigravity's input line is seen.
	ReadyTimeout time.Duration
	InFlight     func(commandID string) bool
	// BusySeq reports commandID's current hook sequence and true iff it is currently BUSY.
	BusySeq func(commandID string) (uint64, bool)
	// OnInterruptIdle transitions commandID from BUSY to IDLE with HookEvent "Interrupt" iff its
	// hook sequence still equals expectedHookSeq.
	OnInterruptIdle func(commandID string, expectedHookSeq uint64) bool
	Logger          *slog.Logger
	Spans           *telemetry.Spans
	// ServiceLink is whether the control socket is connected, and since when. Nil: it always is.
	ServiceLink func() (up bool, since time.Time)
	// HeldTurnRetry is how often a turn held for a person is tried again.
	HeldTurnRetry time.Duration
	// OnAgyReady is called once an interactive Antigravity terminal launched without an opening
	// prompt has produced PTY output and settled, so a synthetic SessionStart can clear the shown
	// STARTING.
	OnAgyReady func(commandID, sessionID string)
	// OnDialog is called when a dialog of commandID has opened or ended: no frame may come that says so.
	OnDialog func(commandID string)
	// AgyReadySettle overrides DefaultAgyReadySettle when positive. It is also how long the input line
	// has to stay on the screen before text is typed into it.
	AgyReadySettle time.Duration
	// RestSettle overrides DefaultRestSettle when positive.
	RestSettle time.Duration
	// GoalStall overrides DefaultGoalStall when positive.
	GoalStall time.Duration
}

// NewAgentRuntime constructs an AgentRuntime.
func NewAgentRuntime(cfg AgentRuntimeConfig) *AgentRuntime {
	readyTimeout := cfg.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = DefaultAgentReadyTimeout
	}
	heldTurnRetry := cfg.HeldTurnRetry
	if heldTurnRetry <= 0 {
		heldTurnRetry = DefaultHeldTurnRetry
	}
	inFlight := cfg.InFlight
	if inFlight == nil {
		inFlight = func(string) bool { return false }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	agyReadySettle := cfg.AgyReadySettle
	if agyReadySettle <= 0 {
		agyReadySettle = DefaultAgyReadySettle
	}
	restSettle := cfg.RestSettle
	if restSettle <= 0 {
		restSettle = DefaultRestSettle
	}
	goalStall := cfg.GoalStall
	if goalStall <= 0 {
		goalStall = DefaultGoalStall
	}
	pitchRasterizer := cfg.PitchRasterizer
	if pitchRasterizer == nil {
		pitchRasterizer = NewChromiumPitchRasterizer("")
	}
	r := &AgentRuntime{
		worktrees:       cfg.Worktrees,
		projects:        projectsOr(cfg.Projects, cfg.Worktrees),
		readOnly:        cfg.ReadOnly,
		store:           cfg.Store,
		registry:        cfg.Registry,
		commands:        cfg.Commands,
		factory:         cfg.Factory,
		claudeMount:     cfg.ClaudeMount,
		sessionFiles:    NewSessionFiles(cfg.ClaudeMount),
		memory:          cfg.Memory,
		formerBase:      cfg.FormerBase,
		otherProjects:   cfg.OtherProjectsDir,
		images:          NewAgentImages(cfg.ImagesDir),
		pitchRasterizer: pitchRasterizer,
		audio:           NewAudioBridge(logger),
		terminalTurns:   NewTerminalTurnGate(cfg.Commands.SendKeystrokes, readyTimeout, logger),
		inFlight:        inFlight,
		busySeq:         cfg.BusySeq,
		onInterruptIdle: cfg.OnInterruptIdle,
		logger:          logger,
		spans:           cfg.Spans,
		heldTurnRetry:   heldTurnRetry,
		serviceLink:     cfg.ServiceLink,
		onAgyReady:      cfg.OnAgyReady,
		onDialog:        cfg.OnDialog,
		agyReadySettle:  agyReadySettle,

		messagePatience:       DefaultMessagePatience,
		promptLines:           transcript.PromptLines,
		lookBack:              transcript.LookBack,
		restSettle:            restSettle,
		goalStall:             goalStall,
		interruptPollInterval: defaultInterruptPollInterval,
		interruptSettle:       defaultInterruptSettle,
		interruptWatchTimeout: defaultInterruptWatchTimeout,

		closedCh:      make(chan struct{}),
		agents:        make(map[string]*runtimeAgent),
		stopped:       make(map[string]*KillWatchOwner),
		daemonStops:   make(map[string]struct{}),
		commandAgents: make(map[string]string),
	}
	r.terminalTurns.retry = heldTurnRetry
	if r.registry != nil {
		r.registry.SetWatch(r)
	}
	return r
}

// Close shuts down the terminal turn gate timers, audio bridges, and stops retrying held turns.
func (r *AgentRuntime) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.closedCh)
	}
	r.mu.Unlock()
	if r.audio != nil {
		r.audio.Close()
	}
	if r.terminalTurns != nil {
		r.terminalTurns.Close()
	}
}

// Audio returns the per-agent audio bridge.
func (r *AgentRuntime) Audio() *AudioBridge {
	return r.audio
}

// AudioAddress returns the loopback audio bridge address allocated for agentID, if any.
func (r *AgentRuntime) AudioAddress(agentID string) (string, bool) {
	if r.audio == nil {
		return "", false
	}
	return r.audio.Addr(agentID)
}

// HasAgent reports whether agentID is currently known in memory or exists on disk.
func (r *AgentRuntime) HasAgent(agentID string) bool {
	if !ValidAgentID(agentID) {
		return false
	}
	r.mu.Lock()
	known := r.agents[agentID] != nil
	r.mu.Unlock()
	return known || r.requireExists(agentID) == nil
}

// Start creates the agent's worktree if missing and starts its harness unless already running.
func (r *AgentRuntime) Start(req AgentStartRequest) (AgentStarted, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.Standing && req.Adhoc {
		return AgentStarted{}, newAgentWorktreeError(http.StatusBadRequest, "An agent is standing or adhoc, not both")
	}
	if r.readOnly && !req.Standing {
		return AgentStarted{}, newAgentWorktreeError(http.StatusBadRequest,
			"This workspace's checkout is read-only: only an agent without a worktree (standing) starts here")
	}
	if !req.Standing && !req.Adhoc && isJavaBlank(req.WorkID) {
		return AgentStarted{}, newAgentWorktreeError(http.StatusBadRequest, "workId is required")
	}
	if !isJavaBlank(req.SessionID) && !runtimeSessionIDPattern.MatchString(req.SessionID) {
		return AgentStarted{}, newAgentWorktreeError(http.StatusBadRequest, "Invalid sessionId")
	}
	if req.NewSession && !isJavaBlank(req.SessionID) {
		return AgentStarted{}, newAgentWorktreeError(http.StatusBadRequest, "newSession and sessionId exclude each other")
	}
	if known := r.agents[req.AgentID]; !ValidAgentID(req.AgentID) || (known != nil && r.runningLocked(known) != nil) {
		return r.startLocked(context.Background(), req) // nothing to start
	}

	ctx, span := r.spans.Start(context.Background(), telemetry.AgentStart, "agentId", req.AgentID)
	defer span.End()
	started, err := r.startLocked(ctx, req)
	var missing *SessionMissingError
	switch {
	case errors.As(err, &missing):
		span.Set("result", "restore_wanted")
		span.Succeed()
	case err != nil:
		span.Fail(startReason(err))
	default:
		span.Succeed()
	}
	return started, err
}

// startReason is why a start failed.
func startReason(err error) daemonlog.Reason {
	var signedOut *codingagents.AgentNotSignedInError
	var terms *codingagents.AgyTermsError
	var refused *AgentWorktreeError
	switch {
	case errors.As(err, &terms):
		return daemonlog.NotConfigured
	case errors.As(err, &signedOut):
		return daemonlog.NotSignedIn
	case !errors.As(err, &refused):
		return daemonlog.LaunchFailed
	case refused.Status == http.StatusBadRequest:
		return daemonlog.InvalidInput
	case refused.Status == http.StatusServiceUnavailable:
		return daemonlog.InputNotTaken
	}
	return daemonlog.GitFailed
}

func (r *AgentRuntime) startLocked(ctx context.Context, req AgentStartRequest) (AgentStarted, error) {
	var directory string
	var missing []MissingProjectWorktree
	if req.Standing {
		agentDir, err := r.worktrees.AgentDir(req.AgentID)
		if err != nil {
			return AgentStarted{}, err
		}
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			return AgentStarted{}, err
		}
		if len(req.Projects) > 0 {
			r.logger.Warn("a standing agent gets no worktrees in projects", "reason", daemonlog.InvalidInput, "agentId", req.AgentID)
			missing = standingMissing(req.Projects)
		}
	} else {
		var err error
		directory, err = r.worktrees.Ensure(req.AgentID, req.WrapperBranch)
		if err != nil {
			return AgentStarted{}, err
		}
		if len(req.Projects) > 0 || len(r.projects.othersOf(req.AgentID)) > 0 {
			// The hooks and the other agents need r.mu meanwhile.
			r.mu.Unlock()
			_, missing = r.projects.Ensure(req.AgentID, req.WrapperBranch, req.Projects, startWaitsForProjects)
			r.mu.Lock()
			if !r.worktrees.Exists(req.AgentID) {
				return AgentStarted{}, newAgentWorktreeError(http.StatusConflict, "the agent was removed while it was started")
			}
		}
	}

	agent, ok := r.agents[req.AgentID]
	if !ok {
		agent = &runtimeAgent{
			agentID: req.AgentID,
			surface: apigen.AgentSurfaceTicketDispatch,
			mode:    apigen.AgentLaunchModeChat,
			env:     map[string]string{},
		}
		r.agents[req.AgentID] = agent
	}
	stored, hasStored := r.readMetadata(req.AgentID)
	if codingagents.IsRetiredHarness(V(stored.Harness)) {
		// No other harness can read its session, whoever names it.
		r.logger.Warn("an agent's stored harness is KIMI, which is gone; it starts as another one with a new session",
			"reason", daemonlog.InvalidInput, "agentId", req.AgentID)
		if req.SessionID == V(stored.SessionID) {
			req.SessionID = ""
		}
		stored.Harness, stored.SessionID = nil, nil
	}
	if !ok {
		agent.lastTaken, agent.lastTakenAt = stored.LastTaken, stored.LastTakenAt
		agent.carriedName, agent.lastGoal = stored.SessionName, stored.LastGoal
		agent.notificationsBlocked = stored.NotificationsBlocked
	}
	agent.standing = req.Standing
	agent.adhoc = req.Adhoc
	agent.agyTermsAccepted = req.AgyTermsAccepted
	if name := codingagents.SessionName(req.SessionName); (req.Adhoc || req.Standing) && name != "" {
		agent.sessionName = name
	}
	agent.workID = req.WorkID
	entityChanged := agent.entityID != req.EntityID
	agent.entityID = req.EntityID
	agent.wrapperBranch = req.WrapperBranch
	prevCred := agentCredential(agent.env)
	if req.Env == nil {
		agent.env = map[string]string{}
	} else {
		agent.env = maps.Clone(req.Env)
	}
	if !req.Surface.IsZero() {
		agent.surface = req.Surface
	} else if req.Standing {
		agent.surface = apigen.AgentSurfaceProjectAgent
	} else if req.Adhoc {
		agent.surface = apigen.AgentSurfaceWorkspaceAgent
	}
	if !req.Mode.IsZero() {
		agent.mode = req.Mode
	} else if req.Adhoc {
		agent.mode = apigen.AgentLaunchModeInteractive
	}
	prevHarness := agent.harness
	if prevHarness.IsZero() && hasStored && stored.Harness != nil {
		if parsed, ok := codingagents.ParseAgentType(*stored.Harness); ok {
			prevHarness = parsed
		}
	}
	prevSession := agent.sessionID
	if prevSession == "" && hasStored && stored.SessionID != nil {
		prevSession = *stored.SessionID
	}
	if !req.Harness.IsZero() {
		agent.harness = req.Harness
	} else if agent.harness.IsZero() && hasStored && stored.Harness != nil {
		if parsed, ok := codingagents.ParseAgentType(*stored.Harness); ok {
			agent.harness = parsed
		}
	}
	agent.model = strings.TrimSpace(req.Model)
	agent.effort = strings.TrimSpace(req.Effort)
	if req.NewSession && agent.launches > 0 { // that launch may be on the old session
		return AgentStarted{}, newAgentWorktreeError(http.StatusServiceUnavailable, "The agent is being started right now. Start it again.")
	}
	if req.NewSession && r.runningLocked(agent) == nil {
		// Forgotten here and on disk, before the launch: also when it fails, no later start resumes it. A
		// late hook of the old command finds another one.
		r.archiveAgySession(req.AgentID, prevHarness, prevSession)
		agent.sessionID, agent.commandID = "", ""
	} else if !isJavaBlank(req.SessionID) {
		agent.sessionID = req.SessionID
	} else if agent.sessionID == "" && hasStored && stored.SessionID != nil {
		agent.sessionID = *stored.SessionID
	}
	prevDir, prevProject := agent.directory, agent.project
	if !ok {
		prevProject = stored.Project
	}
	if req.Standing {
		directory = r.standingDirectoryLocked(agent, req.Project)
	}
	agent.directory = directory

	if agent.launch == nil || ((agentCredential(agent.env) != prevCred || directory != prevDir) && r.runningLocked(agent) == nil) {
		agent.launch = r.factory(r.seatFor(agent, req.Entity))
	}
	if !req.Adhoc && agent.sessionName != "" {
		go agent.launch.StoreName(agent.sessionName)() // stored now, so a launch has it; the rename needs r.mu
	}
	if req.Entity != nil {
		go agent.launch.StoreEntity("", "", *req.Entity)() // the rename needs r.mu
	}
	if req.Adhoc && entityChanged && !isJavaBlank(req.EntityID) {
		// An ad-hoc agent may get its work item later, after its launch service was built.
		go agent.launch.StoreEntity("", req.EntityID, agent.launch.Entity())()
	}
	r.writeMetadata(agent)
	r.takeOverFormerFolder(agent) // before the session's file is looked at
	if req.Standing && (req.Project != "" || prevProject != "") {
		r.bringSession(agent)
	}

	var said *agentMessage
	if !isJavaBlank(req.InstructionID) && !isJavaBlank(req.Instruction) {
		var known bool
		if said, known = r.messageLocked(agent, req.InstructionID, req.Instruction); known {
			r.lookLocked(agent, said)
		}
		if !known || (said.giving && r.runningLocked(agent) == nil) {
			return AgentStarted{}, newAgentWorktreeError(http.StatusServiceUnavailable,
				"The agent is being told something right now. Start it again.")
		}
	}
	if cmd := r.runningLocked(agent); cmd != nil {
		r.renameSoonLocked(agent)
		return AgentStarted{
			AgentID:          agent.agentID,
			Path:             directory,
			CommandID:        cmd.ID,
			Launched:         false,
			Resumed:          false,
			SessionID:        optStrPtr(agent.sessionID),
			InstructionState: said.stateOrNone(),
			Missing:          missing,
		}, nil
	}
	if req.Restorable && r.restoreWanted(agent) {
		if agent.restoreAsked != agent.sessionID {
			agent.restoreAsked, agent.restoreSince = agent.sessionID, time.Now()
			agent.restoredFiles, agent.restoredBytes = 0, 0
		}
		r.logger.InfoContext(ctx, "no files for session; asking host to restore copy",
			"agentId", agent.agentID, "sessionId", agent.sessionID, "claudeMount", r.claudeMount)
		return AgentStarted{}, &SessionMissingError{SessionID: agent.sessionID}
	}
	if said == nil {
		started, err := r.launchLocked(ctx, agent, req.Instruction, nil)
		if err == nil {
			started.Missing = missing
		}
		return started, err
	}
	opening, carried := said.text, said
	switch {
	case said.state == apigen.AgentMessageStateTaken.String():
		opening, carried = "", nil
	case agent.holdsMessages():
		r.queueLocked(agent, said)
		opening, carried = "", nil
	}
	started, err := r.launchLocked(ctx, agent, opening, carried)
	if err != nil {
		return AgentStarted{}, err
	}
	if carried != nil {
		agent.person.held = slices.DeleteFunc(agent.person.held, func(t *heldTurn) bool { return t == said.turn })
	}
	started.InstructionState = said.state
	started.Missing = missing
	return started, nil
}

func (r *AgentRuntime) restoreWanted(agent *runtimeAgent) bool {
	if agent.sessionID == "" || (!agent.harness.IsZero() && agent.harness != apigen.AgentTypeClaude) {
		return false
	}
	if _, ok := r.sessionFiles.MainFile(agent.directory, agent.sessionID); !ok {
		return false
	}
	return !r.SessionFilesExist(agent.harness, agent.directory, agent.sessionID)
}

// RestoreSessionFile writes one chunk of a session file via SessionFiles.
func (r *AgentRuntime) RestoreSessionFile(
	agentID, sessionID, file string,
	offset int64,
	data string,
	last bool,
) (SessionFileWritten, error) {
	r.mu.Lock()
	agent, err := r.knownLocked(agentID)
	if err != nil {
		r.mu.Unlock()
		return SessionFileWritten{}, err
	}
	if sessionID == "" || sessionID != agent.sessionID {
		r.mu.Unlock()
		return SessionFileWritten{}, newAgentWorktreeError(http.StatusConflict,
			"Session "+sessionID+" is not the session agent "+agentID+" starts")
	}
	if r.runningLocked(agent) != nil {
		r.mu.Unlock()
		return SessionFileWritten{}, newAgentWorktreeError(http.StatusConflict,
			"Agent "+agentID+"'s harness is running; its session is not restored under it")
	}
	dir := agent.directory
	written, werr := r.sessionFiles.Write(dir, sessionID, file, offset, data, last)
	if werr == nil && written.Restored {
		agent.restoredFiles++
		agent.restoredBytes += written.Size
	}
	r.mu.Unlock()
	if werr != nil {
		var mismatch *OffsetMismatchError
		if errors.As(werr, &mismatch) {
			return SessionFileWritten{}, werr
		}
		return SessionFileWritten{}, newAgentWorktreeError(http.StatusBadRequest, werr.Error())
	}
	if written.Restored {
		r.logger.Info("restored session file from host",
			"agentId", agentID, "file", file, "sessionId", sessionID, "bytes", written.Size)
	}
	return written, nil
}

// Known fails unless this process has started the agent.
func (r *AgentRuntime) Known(agentID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.knownLocked(agentID)
	return err
}

// AddImage stores an image a person pasted into the agent's terminal and returns its path.
func (r *AgentRuntime) AddImage(agentID string, data []byte) (string, error) {
	extension := agentImageExtension(data)
	if extension == "" {
		return "", newAgentWorktreeError(http.StatusBadRequest, "The body must be a PNG or JPEG image")
	}
	// Under the lock, so that a removal at the same time leaves no folder behind.
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return "", err
	}
	return r.images.Add(agentID, extension, data)
}

// ListImages lists the stored images of the agent, newest first.
func (r *AgentRuntime) ListImages(agentID string) ([]AgentImageMeta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return nil, err
	}
	return r.images.List(agentID)
}

// OpenImage opens one stored image of the agent. The caller must close the returned file.
func (r *AgentRuntime) OpenImage(agentID, imageID string) (*OpenedAgentImage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return nil, err
	}
	return r.images.OpenImage(agentID, imageID)
}

// PutImageHTML validates and stores redacted scriptless capture HTML for an existing image.
func (r *AgentRuntime) PutImageHTML(agentID, imageID string, in AgentImageHTMLInput) (AgentImageHTMLStored, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return AgentImageHTMLStored{}, err
	}
	return r.images.PutHTML(agentID, imageID, in)
}

// OpenImageHTML opens the stored capture HTML for an image. The caller must close the returned file.
func (r *AgentRuntime) OpenImageHTML(agentID, imageID string) (*OpenedAgentImageFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return nil, err
	}
	return r.images.OpenHTML(agentID, imageID)
}

// CreateImagePitch validates, optionally rasterizes, and persists a versioned pitch for an image.
func (r *AgentRuntime) CreateImagePitch(ctx context.Context, agentID, imageID string, in AgentImagePitchInput) (AgentImagePitchMeta, error) {
	if in.HTML == "" && len(in.PNGData) == 0 {
		return AgentImagePitchMeta{}, newAgentWorktreeError(http.StatusBadRequest, "Either html or imageBase64 is required")
	}
	if in.HTML != "" {
		if err := ValidateScriptlessHTML(in.HTML); err != nil {
			return AgentImagePitchMeta{}, err
		}
	}
	if len(in.PNGData) > 0 {
		if len(in.PNGData) > MaxAgentImageBytes {
			return AgentImagePitchMeta{}, newAgentWorktreeError(http.StatusRequestEntityTooLarge, "The image is larger than 20 MB")
		}
		if agentImageExtension(in.PNGData) != "png" {
			return AgentImagePitchMeta{}, newAgentWorktreeError(http.StatusBadRequest, "imageBase64 must be a PNG image")
		}
	}
	backdrop, err := validateBackdropColor(in.BackdropColor)
	if err != nil {
		return AgentImagePitchMeta{}, err
	}
	scheme, err := validateColorScheme(in.ColorScheme)
	if err != nil {
		return AgentImagePitchMeta{}, err
	}

	// Pre-check agent, image, and pitch limit under lock, then release the lock before rasterization.
	r.mu.Lock()
	if _, err := r.knownLocked(agentID); err != nil {
		r.mu.Unlock()
		return AgentImagePitchMeta{}, err
	}
	target, err := r.images.PreparePitchRaster(agentID, imageID, in.Width, in.Height, backdrop, scheme)
	rasterizer := r.pitchRasterizer
	r.mu.Unlock()
	if err != nil {
		return AgentImagePitchMeta{}, err
	}

	pngData := in.PNGData
	if len(pngData) == 0 {
		pngData, err = rasterizer.Rasterize(ctx, PitchRasterRequest{
			HTML:          in.HTML,
			Width:         target.Width,
			Height:        target.Height,
			BackdropColor: target.BackdropColor,
			ColorScheme:   target.ColorScheme,
		})
		if err != nil {
			return AgentImagePitchMeta{}, err
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return AgentImagePitchMeta{}, err
	}
	return r.images.AddPitch(agentID, imageID, pngData, in.HTML, in.Note)
}

// OpenImagePitchImage opens the stored PNG of one pitch version. Caller must close the returned file.
func (r *AgentRuntime) OpenImagePitchImage(agentID, imageID, version string) (*OpenedAgentImageFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return nil, err
	}
	return r.images.OpenPitchImage(agentID, imageID, version)
}

// OpenImagePitchHTML opens the stored HTML of one pitch version. Caller must close the returned file.
func (r *AgentRuntime) OpenImagePitchHTML(agentID, imageID, version string) (*OpenedAgentImageFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.knownLocked(agentID); err != nil {
		return nil, err
	}
	return r.images.OpenPitchHTML(agentID, imageID, version)
}

// Yield stops the agent's running harness while keeping worktrees, branches, and session.
func (r *AgentRuntime) Yield(agentID string) (bool, error) {
	r.mu.Lock()
	agent, err := r.knownLocked(agentID)
	if err != nil {
		r.mu.Unlock()
		return false, err
	}
	cmd := r.runningLocked(agent)
	if cmd == nil {
		r.mu.Unlock()
		return false, nil
	}
	r.markStoppingLocked(cmd.ID, &KillWatchOwner{AgentID: agentID, StoppedBy: "yield"})
	r.mu.Unlock()
	r.registry.Terminate(cmd.ID)
	return true, nil
}

// Turn delivers text to the agent, restarting its harness if stopped.
func (r *AgentRuntime) Turn(agentID, text string) (AgentTurnResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent, err := r.knownLocked(agentID)
	if err != nil {
		return AgentTurnResult{}, err
	}
	cmd := r.runningLocked(agent)
	if err := r.chatStoppingLocked(cmd); err != nil {
		return AgentTurnResult{}, err
	}
	if agent.holdsMessages() {
		return r.holdTurnLocked(agent, text), nil
	}
	if agent.adhoc && cmd != nil && cmd.Kind == apigen.CommandKindTerminal {
		return r.personTurn(agent, cmd, text), nil
	}
	if cmd != nil {
		var delivered bool
		if cmd.Kind == apigen.CommandKindChat {
			delivered = r.registry.ChatSend(cmd.ID, text)
		} else {
			if !r.terminalTurns.IsStarted(cmd.ID) && time.Since(cmd.LaunchedAt) >= r.terminalTurns.timeout {
				r.logger.Warn("a turn was not typed: the harness has sent no hook yet", "reason", daemonlog.Timeout, "agentId", agentID, "commandId", cmd.ID)
				return AgentTurnResult{}, newAgentWorktreeError(http.StatusServiceUnavailable,
					"The text was not typed: the agent's harness has not started yet. Its terminal may show a sign-in or trust dialog that a person has to answer. Send it again after that.")
			}
			// The text may wait for the input line. Hooks and the other agents need r.mu meanwhile.
			r.lookCameBackLocked(agent, cmd.ID)
			undo := r.typesCompactLocked(agent, *cmd, text)
			r.mu.Unlock()
			typed := r.terminalTurns.Type(cmd.ID, text)
			r.mu.Lock()
			if delivered = typed == commands.GuardedInputWritten; !delivered {
				undo()
			}
			if !delivered && (typed != commands.GuardedInputNotRunning || r.supersededLocked(agent, cmd.ID)) {
				r.logger.Warn("a turn was not typed", "reason", daemonlog.InputNotTaken, "agentId", agentID, "commandId", cmd.ID, "result", typed.String())
				return AgentTurnResult{}, newAgentWorktreeError(http.StatusServiceUnavailable,
					"The text was not typed: the agent's terminal had a person's draft, was taken, or was stopped meanwhile. Send it again.")
			}
		}
		if delivered {
			return AgentTurnResult{
				Delivered: true,
				CommandID: cmd.ID,
				Kind:      cmd.Kind.String(),
				Restarted: false,
				Held:      r.terminalTurns.Holds(cmd.ID),
			}, nil
		}
	}
	// Turns a stopped harness left behind go first.
	opening, after := text, len(agent.person.held) > 0
	var first *heldTurn
	if after {
		first = agent.person.held[0]
		opening = first.text
	}
	started, err := r.launchLocked(context.Background(), agent, opening, agent.messageOfTurn(first))
	if err != nil {
		return AgentTurnResult{}, err
	}
	if after {
		agent.person.held = slices.DeleteFunc(agent.person.held, func(t *heldTurn) bool { return t == first })
		agent.person.held = append(agent.person.held, newHeldTurn(text))
		r.retryHeldLocked(agent)
	}
	kind := ""
	if cmd, ok := r.store.Find(started.CommandID); ok {
		kind = cmd.Kind.String()
	}
	return AgentTurnResult{
		Delivered: true,
		CommandID: started.CommandID,
		Kind:      kind,
		Restarted: true,
		Held:      after,
	}, nil
}

// supersededLocked reports whether the agent was removed, stopped or started again since commandID
// was found to be its running harness.
func (r *AgentRuntime) supersededLocked(agent *runtimeAgent, commandID string) bool {
	_, stopped := r.daemonStops[commandID]
	return stopped || r.agents[agent.agentID] != agent || agent.commandID != commandID
}

// SetEntity replaces the agent's entity facts and renames live sessions.
func (r *AgentRuntime) SetEntity(agentID string, facts codingagents.EntityFacts) (int, error) {
	r.mu.Lock()
	agent, err := r.knownLocked(agentID)
	r.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return agent.launch.SetEntity(facts), nil
}

// SetBlocked updates the agent's blocked flag and blockSource and renames live sessions.
func (r *AgentRuntime) SetBlocked(agentID string, blocked bool, blockSource string) (int, error) {
	r.mu.Lock()
	agent, err := r.knownLocked(agentID)
	r.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return agent.launch.SetBlockedWithSource(blocked, blockSource), nil
}

// Entity returns the agent's current entity facts.
func (r *AgentRuntime) Entity(agentID string) (codingagents.EntityFacts, error) {
	r.mu.Lock()
	agent, err := r.knownLocked(agentID)
	r.mu.Unlock()
	if err != nil {
		return codingagents.EntityFactsNone, err
	}
	return agent.launch.Entity(), nil
}

// CleanupCheck returns git leftover state plus whether the harness is busy. whole is what the caller knows of the
// workspace: true when all of it is deleted, false when it stays, nil when the daemon is to tell by its agents.
func (r *AgentRuntime) CleanupCheck(agentID string, whole *bool) (CleanupCheck, error) {
	if err := r.requireExists(agentID); err != nil {
		return CleanupCheck{}, err
	}
	return r.leftovers(agentID, r.IsStanding(agentID), r.isBusy(agentID), whole), nil
}

// leftovers is the git part of the check. The last agent also answers for the base clones, as they go with it. A
// standing agent has nothing else. A busy one is refused anyway and asked about every few seconds, so the base clones, which
// are many, are not read for it.
func (r *AgentRuntime) leftovers(agentID string, standing, busy bool, whole *bool) CleanupCheck {
	check := CleanupCheck{Dirty: []string{}, Unpushed: []Leftover{}, InRelease: []Leftover{}}
	if all := whole != nil && *whole; !busy && !r.projects.makingOf(agentID, "") && (all || whole == nil && !r.othersThan(agentID)) {
		var others []string
		if all {
			others = slices.DeleteFunc(r.worktrees.AgentIDs(), func(id string) bool { return id == agentID || !r.worktrees.Exists(id) })
		}
		check = r.projects.CleanupCheckOfLast(agentID, standing, others...)
		check.Whole = all
	} else if !standing {
		check = r.projects.CleanupCheck(agentID)
	}
	return check.WithBusy(check.Busy || busy)
}

// othersThan tells whether the workspace has another agent, whether that one runs or not.
func (r *AgentRuntime) othersThan(agentID string) bool {
	return slices.ContainsFunc(r.worktrees.AgentIDs(), func(id string) bool {
		return id != agentID && (r.worktrees.Exists(id) || r.standingExists(id))
	})
}

// Remove stops the agent's harness and deletes its worktrees and local branches
// unless uncommitted/unpushed work or a busy harness refuses it (and !force).
// Returns (refusalCheck, true, nil) when refused with 409. whole is as for CleanupCheck.
func (r *AgentRuntime) Remove(agentID string, force bool, whole *bool) (*CleanupCheck, error) {
	if force && !r.projects.made(agentID, waitForMaking) {
		// Its removal would wait for git and hold up every other agent meanwhile.
		return &CleanupCheck{Dirty: []string{}, Unpushed: []Leftover{}, InRelease: []Leftover{}, Busy: true}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.requireExists(agentID); err != nil {
		return nil, err
	}
	standing := r.isStandingLocked(agentID)
	if !force {
		check := r.leftovers(agentID, standing, r.isBusyLocked(agentID), whole)
		if !check.Clean() || check.Busy {
			return &check, nil
		}
	}
	var agyHarness apigen.AgentType
	var agySessionID string
	if agent, ok := r.agents[agentID]; ok {
		agyHarness = agent.harness
		agySessionID = agent.sessionID
		if cmd := r.runningLocked(agent); cmd != nil {
			r.markStoppingLocked(cmd.ID, &KillWatchOwner{AgentID: agentID, StoppedBy: "remove"})
			r.registry.Terminate(cmd.ID)
		}
	}
	if agyHarness.IsZero() || agySessionID == "" {
		if stored, ok := r.readMetadata(agentID); ok {
			if agyHarness.IsZero() && stored.Harness != nil {
				if parsed, ok := codingagents.ParseAgentType(*stored.Harness); ok {
					agyHarness = parsed
				}
			}
			if agySessionID == "" && stored.SessionID != nil {
				agySessionID = *stored.SessionID
			}
		}
	}
	r.archiveAgySession(agentID, agyHarness, agySessionID)
	if standing {
		if err := r.worktrees.RemoveAgentDirOnly(agentID); err != nil {
			return nil, err
		}
	} else {
		if err := r.projects.Remove(agentID); err != nil {
			return nil, err
		}
	}
	if err := r.images.Remove(agentID); err != nil {
		r.logger.Warn("could not remove the agent's pasted images", "reason", daemonlog.IOFailed, "agentId", agentID, "err", err)
	}
	if r.audio != nil {
		r.audio.Remove(agentID)
	}
	if err := codingagents.RemoveAgyAgentState(r.claudeMount, agentID); err != nil {
		r.logger.Warn("could not remove the agent's Antigravity state", "reason", daemonlog.IOFailed, "agentId", agentID, "err", err)
	}
	delete(r.agents, agentID)
	for cmdID, ownerID := range r.commandAgents {
		if ownerID == agentID {
			delete(r.commandAgents, cmdID)
		}
	}
	return nil, nil
}

func (r *AgentRuntime) archiveAgySession(agentID string, harness apigen.AgentType, sessionID string) {
	if harness != apigen.AgentTypeAgy || sessionID == "" || r.claudeMount == "" {
		return
	}
	if err := codingagents.ArchiveAgyConversationForAgent(r.claudeMount, agentID, sessionID, time.Now()); err != nil {
		r.logger.Warn("could not archive Antigravity conversation", "reason", daemonlog.IOFailed,
			"agentId", agentID, "sessionId", sessionID, "err", err)
	}
}

// AddProjects makes the agent's worktrees in other projects too, and lists those of the asked ones that it has
// now along with why any asked one is still missing. It takes none away, and needs no harness: the agent may run or not.
func (r *AgentRuntime) AddProjects(agentID string, slugs []string) ([]ProjectWorktree, []MissingProjectWorktree, error) {
	if err := r.requireExists(agentID); err != nil {
		return nil, nil, err
	}
	if r.IsStanding(agentID) { // it reads the checkouts themselves
		r.logger.Warn("a standing agent gets no worktrees in projects", "reason", daemonlog.InvalidInput, "agentId", agentID)
		return []ProjectWorktree{}, standingMissing(slugs), nil
	}
	r.mu.Lock()
	branch := ""
	if agent := r.agents[agentID]; agent != nil {
		branch = agent.wrapperBranch
	} else if stored, ok := r.readMetadata(agentID); ok {
		branch = V(stored.WrapperBranch)
	}
	r.mu.Unlock()
	worktrees, missing := r.projects.Ensure(agentID, branch, slugs, askWaitsForProjects)
	return worktrees, missing, nil
}

// List returns views for every agent with a worktree or standing record on disk.
func (r *AgentRuntime) List() []AgentView {
	out := []AgentView{}
	for _, agentID := range r.worktrees.AgentIDs() {
		if !r.worktrees.Exists(agentID) && !r.standingExists(agentID) {
			continue
		}
		if v, err := r.View(agentID); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// View returns the live view for one agent.
func (r *AgentRuntime) View(agentID string) (AgentView, error) {
	if err := r.requireExists(agentID); err != nil {
		return AgentView{}, err
	}
	r.mu.Lock()
	agent := r.agents[agentID]
	var workQualifiedID, wrapperBranch, cmdID, sessionID *string
	var running, adhoc bool
	if agent != nil {
		workQualifiedID = workQualifiedIDOf(agent.workID, agent.entityID)
		wrapperBranch = optStrPtr(agent.wrapperBranch)
		cmdID = optStrPtr(agent.commandID)
		sessionID = optStrPtr(agent.sessionID)
		running = r.runningLocked(agent) != nil
		adhoc = agent.adhoc
	} else if stored, ok := r.readMetadata(agentID); ok {
		workQualifiedID = workQualifiedIDOf(V(stored.WorkID), V(stored.EntityID))
		wrapperBranch = stored.WrapperBranch
		sessionID = stored.SessionID
		adhoc = stored.Adhoc
	}
	standing := r.isStandingLocked(agentID)
	path := r.standingPathLocked(agentID)
	r.mu.Unlock()

	var repos []RepoState
	if standing {
		repos = []RepoState{}
	} else {
		path, _ = r.worktrees.WrapperDir(agentID)
		repos = r.projects.Status(agentID)
	}
	return AgentView{
		AgentID:         agentID,
		WorkQualifiedID: workQualifiedID,
		WrapperBranch:   wrapperBranch,
		Path:            path,
		HarnessRunning:  running,
		CommandID:       cmdID,
		SessionID:       sessionID,
		Repositories:    repos,
		Adhoc:           adhoc,
	}, nil
}

// StandingAgentIDs are the active standing agents, in the order of their ids: workers can share a workspace (qits-5553).
func (r *AgentRuntime) StandingAgentIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for id, a := range r.agents {
		if a.standing {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// IsStanding reports whether agentID is a standing project agent, which has no worktree.
func (r *AgentRuntime) IsStanding(agentID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isStandingLocked(agentID)
}

func (r *AgentRuntime) isStandingLocked(agentID string) bool {
	if a, ok := r.agents[agentID]; ok {
		return a.standing
	}
	return r.standingExists(agentID)
}

func (r *AgentRuntime) standingExists(agentID string) bool {
	if !ValidAgentID(agentID) {
		return false
	}
	stored, ok := r.readMetadata(agentID)
	return ok && stored.Standing
}

// StoppedByDaemon reports whether this runtime initiated a yield/remove stop for commandID.
func (r *AgentRuntime) StoppedByDaemon(commandID string) bool {
	if commandID == "" {
		return false
	}
	r.mu.Lock()
	_, ok := r.daemonStops[commandID]
	r.mu.Unlock()
	return ok
}

// ExitOwner returns (and consumes) the KillWatchOwner for commandID.
func (r *AgentRuntime) ExitOwner(commandID string) *KillWatchOwner {
	if commandID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if stop, ok := r.stopped[commandID]; ok {
		delete(r.stopped, commandID)
		return stop
	}
	agentID := r.commandAgents[commandID]
	if agentID == "" {
		return nil
	}
	return &KillWatchOwner{AgentID: agentID}
}

// AgentOf returns the agent id owning commandID, or "".
func (r *AgentRuntime) AgentOf(commandID string) string {
	if commandID == "" {
		return ""
	}
	r.mu.Lock()
	id := r.commandAgents[commandID]
	r.mu.Unlock()
	return id
}

// Environment returns a copy of the agent's in-memory env map while known.
func (r *AgentRuntime) Environment(agentID string) (map[string]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent, ok := r.agents[agentID]
	if !ok {
		return nil, false
	}
	return maps.Clone(agent.env), true
}

// Tag attaches agentId to an AgentActivity frame, releases held terminal turns on
// the first hook, forgets them on ENDED, and keeps the agent's sessionId current.
func (r *AgentRuntime) Tag(msg Message) Message {
	activity, ok := msg.(AgentActivity)
	if !ok || activity.AgentID != nil {
		return msg
	}
	commandID := V(activity.CommandID)
	r.mu.Lock()
	agentID := r.commandAgents[commandID]
	if agentID == "" {
		r.mu.Unlock()
		return msg
	}
	switch V(activity.HookEvent) {
	case "SessionStart", "UserPromptSubmit", "PreInvocation", "Stop", "StopFailure":
		if !activity.Synthetic {
			r.terminalTurns.Started(commandID)
		}
	}
	if V(activity.State) == StateEnded {
		r.terminalTurns.Forget(commandID)
	}
	agent := r.agents[agentID]
	fresh := agent != nil && !activity.Synthetic && agent.observeHook(commandID, activity)
	if fresh {
		r.personGoalLocked(agent, commandID, activity)
		r.heardLocked(agent, commandID, activity)
	}
	// Only the agent's present command tells its session: a late hook of an older one names the old session.
	var switchedPrev, switchedNext, switchedHarness string
	if agent != nil && (commandID == agent.commandID || commandID == agent.launching) && V(activity.SessionID) != "" &&
		*activity.SessionID != agent.sessionID {
		prev := agent.sessionID
		agent.sessionID = *activity.SessionID
		r.writeMetadata(agent)
		if prev != "" && !agent.adhoc {
			switchedPrev, switchedNext, switchedHarness = prev, agent.sessionID, agent.harness.String()
		}
	}
	if agent != nil {
		agent.person.tellDialog(commandID, &activity)
	}
	r.mu.Unlock()
	if switchedPrev != "" {
		r.logger.Error("an agent's harness switched to another conversation",
			"reason", daemonlog.SessionLost,
			"agentId", agentID,
			"commandId", commandID,
			"harness", switchedHarness,
			"previousSessionId", switchedPrev,
			"sessionId", switchedNext)
	}
	activity.AgentID = S(agentID)
	return activity
}

// OnActivity forwards a stored activity state to the agent's launch service.
func (r *AgentRuntime) OnActivity(commandID, state string) {
	r.mu.Lock()
	agentID := r.commandAgents[commandID]
	var launch *codingagents.AgentLaunchService
	if agentID != "" {
		if agent := r.agents[agentID]; agent != nil {
			launch = agent.launch
		}
	}
	r.mu.Unlock()
	if launch != nil {
		launch.OnActivity(commandID, state)
	}
}

// SessionFilesExist reports whether session files exist on claudeMount for harness.
func (r *AgentRuntime) SessionFilesExist(harness apigen.AgentType, directory, session string) bool {
	return r.SessionFilesExistForAgent("", harness, directory, session)
}

// SessionFilesExistForAgent reports whether session files exist on claudeMount for harness,
// checking the agent's isolated Antigravity state directory first when agentID is set.
func (r *AgentRuntime) SessionFilesExistForAgent(agentID string, harness apigen.AgentType, directory, session string) bool {
	if isJavaBlank(r.claudeMount) || !sessionFileSafePattern.MatchString(session) {
		return false
	}
	if harness == apigen.AgentTypeAgy {
		return codingagents.TranscriptExistsForAgent(r.claudeMount, agentID, apigen.AgentTypeAgy, session)
	}
	mainPath, ok := r.sessionFiles.MainFile(directory, session)
	if !ok {
		return false
	}
	info, err := os.Stat(mainPath)
	return err == nil && info.Mode().IsRegular()
}

// deniesPrompts tells whether nobody watches the terminals of surface, so that a question of Antigravity would
// stay open there (qits-5626). Claude Code denies its questions on every surface (qits-5903).
func deniesPrompts(surface apigen.AgentSurface) bool {
	switch surface {
	case apigen.AgentSurfaceTicketDispatch, apigen.AgentSurfaceProjectAgent, apigen.AgentSurfaceEpicChat:
		return true
	}
	return false
}

// launchLocked starts the agent's harness. said is the message with an id that opening is, or nil. It
// releases r.mu meanwhile.
func (r *AgentRuntime) launchLocked(ctx context.Context, agent *runtimeAgent, opening string, said *agentMessage) (AgentStarted, error) {
	session := agent.sessionID
	resume := session != "" && r.SessionFilesExistForAgent(agent.agentID, agent.harness, agent.directory, session)
	if session != "" && !resume {
		reason := daemonlog.NoHostCopy
		if session == agent.restoreAsked {
			reason = daemonlog.RestoreIncomplete
		}
		r.logger.InfoContext(ctx, "starting new session (files missing)",
			"agentId", agent.agentID, "sessionId", session, "claudeMount", r.claudeMount, "reason", reason)
	} else if resume && session == agent.restoreAsked {
		r.logger.InfoContext(ctx, "resuming session from host copy",
			"agentId", agent.agentID, "sessionId", session)
	}
	if session != "" && session == agent.restoreAsked {
		r.restored(agent, resume)
	}
	agent.restoreAsked = ""

	resumeID := ""
	if resume {
		resumeID = session
	}
	req := codingagents.AgentLaunchRequest{
		AgentID:         agent.agentID,
		Scope:           codingagents.AgentMcpScopeRepository,
		Surface:         agent.surface,
		Mode:            agent.mode,
		InitialContext:  opening,
		ResumeSessionID: resumeID,
		AgentType:       agent.harness,
		Model:           agent.model,
		Effort:          agent.effort,
		// A person's agent starts on an empty prompt, whatever its surface is configured to say first.
		SkipInitialPrompt: agent.adhoc,
		// Its hooks tell when a platform turn may be typed.
		TrackActivity: agent.adhoc,
		PersonLed:     agent.adhoc,
		DenyPrompts:   !agent.adhoc && deniesPrompts(agent.surface),
		PersonName:    personName(agent),
		// Only the start says so; what it wrote then stays for the launches after a restart of the daemon.
		AgyTermsAccepted: agent.agyTermsAccepted,
	}
	agent.person.atPrompt = ""
	agent.person.opening = !isJavaBlank(opening)
	result := "new"
	if resume {
		result = "resumed"
	}
	_, span := r.spans.Start(ctx, telemetry.AgentLaunch, "agentId", agent.agentID, "mode", agent.mode.String(), "result", result)
	defer span.End()
	// Release r.mu while calling into AgentLaunchService: the seatFor closures
	// (environment, ownedSession, harness, launched) re-acquire r.mu.
	launch := agent.launch
	dir := agent.directory
	agentID := agent.agentID
	interactiveMode := agent.mode == apigen.AgentLaunchModeInteractive
	harness := agent.harness
	hasCustomMic := !isJavaBlank(agent.env[AntigravityMicEnvVar])
	hasCustomAudioBridge := !isJavaBlank(agent.env[AudioBridgeEnvVar])
	carried, last := nameAfterLaunch(agent, resume), agent.carriedName
	if said != nil {
		r.giveLocked(agent, said, "")
		said.giving = true
	}
	agent.launches++
	r.mu.Unlock()
	if interactiveMode && r.audio != nil && launch != nil {
		var audioEnvVar string
		switch launch.ResolveHarness(resumeID, harness) {
		case apigen.AgentTypeAgy:
			if !hasCustomMic {
				audioEnvVar = AntigravityMicEnvVar
			}
		case apigen.AgentTypeClaude:
			if !hasCustomAudioBridge {
				audioEnvVar = AudioBridgeEnvVar
			}
		}
		if audioEnvVar != "" {
			if addr, err := r.audio.EnsureListener(agentID); err == nil && addr != "" {
				req.Environment = map[string]string{audioEnvVar: addr}
			} else if err != nil {
				r.logger.WarnContext(ctx, "could not allocate audio bridge listener",
					"reason", daemonlog.IOFailed, "agentId", agentID, "err", err)
			}
		}
	}
	cmd, err := launch.Launch(req)
	r.mu.Lock()
	agent.launches--
	agent.launching = ""
	if said != nil {
		said.giving = false
	}
	if err != nil {
		span.Fail(startReason(err))
		return AgentStarted{}, err
	}
	agent.commandID = cmd.ID
	r.commandAgents[cmd.ID] = agentID
	if parsed, ok := codingagents.ParseAgentType(cmd.AgentType); ok {
		agent.harness = parsed
	}
	if !resume {
		agent.sessionID = ""
	}
	if cur := cmd.CurrentSession(); cur != nil && cur.SessionID != "" {
		agent.sessionID = cur.SessionID
	}
	if codingagents.NamedOnlyByRename(agent.harness) {
		// The launch carried no name: a resumed session has the one that was typed last, a new one none.
		carried = ""
		if resume {
			carried = last
		}
	}
	agent.carriedName = carried
	agent.person.remoteControl = ""
	if agent.adhoc && agent.harness == apigen.AgentTypeAgy && cmd.Kind == apigen.CommandKindTerminal &&
		!resume && !isJavaBlank(opening) && !r.terminalTurns.Holds(cmd.ID) {
		agent.person.remoteControl = cmd.ID
	}
	r.writeMetadata(agent)
	if said != nil {
		said.gated = r.terminalTurns.Holds(cmd.ID)
		r.givenLocked(agent, said, cmd.ID)
	}
	r.retryHeldLocked(agent)
	if agent.harness == apigen.AgentTypeAgy && cmd.Kind == apigen.CommandKindTerminal && r.onAgyReady != nil {
		// An opening that is too long for the command line is held like a turn, and no hook comes before it.
		if blank := isJavaBlank(opening); blank || r.terminalTurns.Holds(cmd.ID) {
			go r.watchAgyStart(agent, cmd.ID, agent.sessionID, agent.directory, blank, resume)
		}
	}
	span.Set("harness", agent.harness.String(), "commandId", cmd.ID, "sessionId", agent.sessionID)
	span.Succeed()
	return AgentStarted{
		AgentID:   agentID,
		Path:      dir,
		CommandID: cmd.ID,
		Launched:  true,
		Resumed:   resume,
		SessionID: optStrPtr(agent.sessionID),
	}, nil
}

// watchAgyReady waits for an interactive Antigravity terminal launched without an opening prompt
// to render its TUI and then emits a synthetic SessionStart so the UI leaves STARTING. Held turns wait
// on: what was rendered may be a dialog (awaitAgyPrompt). No-op if the command exits or a real hook
// arrives first.
func (r *AgentRuntime) watchAgyReady(agent *runtimeAgent, commandID, sessionID string) {
	if r.registry == nil || !r.registry.AwaitOutput(commandID, 0, r.terminalTurns.timeout) {
		return
	}
	timer := time.NewTimer(r.agyReadySettle)
	defer timer.Stop()
	<-timer.C

	r.mu.Lock()
	alive := !r.closed && r.agents[agent.agentID] == agent && agent.commandID == commandID && r.runningLocked(agent) != nil
	if alive && sessionID == "" {
		sessionID = agent.sessionID
	}
	r.mu.Unlock()
	if !alive {
		return
	}
	r.onAgyReady(commandID, sessionID)
}

// restored makes the span of a session's restore, from the first question to the host until the start
// that no longer waits for it.
func (r *AgentRuntime) restored(agent *runtimeAgent, complete bool) {
	_, span := r.spans.StartAt(context.Background(), agent.restoreSince, telemetry.SessionRestore,
		"agentId", agent.agentID, "sessionId", agent.sessionID, "count", agent.restoredFiles, "bytes", agent.restoredBytes)
	defer span.End()
	if complete {
		span.Succeed()
	} else {
		span.Fail(daemonlog.RestoreIncomplete)
	}
}

func (r *AgentRuntime) seatFor(agent *runtimeAgent, entity *codingagents.EntityFacts) AgentSeat {
	scoped := &AgentScopedCommands{
		delegate:         r.commands,
		workingDirectory: agent.directory,
		environment: func() map[string]string {
			r.mu.Lock()
			defer r.mu.Unlock()
			return harnessEnvironment(agent, r.worktrees.WrapperName(), r.readOnly)
		},
		ownedSession: func() string {
			r.mu.Lock()
			defer r.mu.Unlock()
			return agent.sessionID
		},
		harness: func() string {
			r.mu.Lock()
			defer r.mu.Unlock()
			return agent.harness.String()
		},
		launched: func(commandID string, _ *commands.Command) {
			if commandID == "" {
				return
			}
			r.mu.Lock()
			r.commandAgents[commandID] = agent.agentID
			agent.launching = commandID // its hooks may come before the launch returns
			r.mu.Unlock()
		},
		typed: r.terminalTurns.Type,
	}
	return AgentSeat{
		AgentID:       agent.agentID,
		WorkID:        agent.workID,
		EntityID:      agent.entityID,
		WrapperBranch: agent.wrapperBranch,
		Directory:     agent.directory,
		Entity:        entity,
		Commands:      scoped,
		Credential:    agentCredential(agent.env),
	}
}

func harnessEnvironment(agent *runtimeAgent, wrapperName string, readOnly bool) map[string]string {
	env := maps.Clone(agent.env)
	if env == nil {
		env = make(map[string]string)
	}
	env[AgentIDEnvVar] = agent.agentID
	if !isJavaBlank(agent.workID) {
		env[WorkIDEnvVar] = agent.workID
	}
	if readOnly {
		// `qits worktree` makes worktrees to write in: there is none for these agents.
		env[WorktreeCommandsEnvVar] = "false"
	} else if agent.standing {
		if _, ok := env[WorktreeCheckoutEnvVar]; !ok {
			env[WorktreeCheckoutEnvVar] = agent.directory
		}
		if _, ok := env[WorktreeWrapperEnvVar]; !ok {
			env[WorktreeWrapperEnvVar] = wrapperName
		}
	}
	return env
}

func (r *AgentRuntime) markStoppingLocked(commandID string, owner *KillWatchOwner) {
	for id := range r.daemonStops {
		if _, ok := r.store.Find(id); !ok {
			delete(r.daemonStops, id)
		}
	}
	r.daemonStops[commandID] = struct{}{}
	r.stopped[commandID] = owner
}

func (r *AgentRuntime) runningLocked(agent *runtimeAgent) *commands.Command {
	if agent.commandID == "" {
		return nil
	}
	cmd, ok := r.store.Find(agent.commandID)
	if !ok || !cmd.IsRunning() {
		return nil
	}
	return &cmd
}

func (r *AgentRuntime) knownLocked(agentID string) (*runtimeAgent, error) {
	agent := r.agents[agentID]
	if agent == nil || agent.launch == nil {
		return nil, &UnknownAgentError{AgentID: agentID, NotStarted: true}
	}
	return agent, nil
}

func (r *AgentRuntime) requireExists(agentID string) error {
	if !r.worktrees.Exists(agentID) && !r.standingExists(agentID) {
		return &UnknownAgentError{AgentID: agentID}
	}
	return nil
}

func (r *AgentRuntime) isBusy(agentID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isBusyLocked(agentID)
}

func (r *AgentRuntime) isBusyLocked(agentID string) bool {
	agent := r.agents[agentID]
	if agent == nil {
		return false
	}
	cmd := r.runningLocked(agent)
	return cmd != nil && r.inFlight(cmd.ID)
}

func (r *AgentRuntime) readMetadata(agentID string) (agentMetadata, bool) {
	dir, err := r.worktrees.AgentDir(agentID)
	if err != nil {
		return agentMetadata{}, false
	}
	p := filepath.Join(dir, AgentMetadataFile)
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() {
		return agentMetadata{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return agentMetadata{}, false
	}
	var m agentMetadata
	if err := json.Unmarshal(raw, &m); err != nil {
		return agentMetadata{}, false
	}
	return m, true
}

func (r *AgentRuntime) writeMetadata(agent *runtimeAgent) {
	dir, err := r.worktrees.AgentDir(agent.agentID)
	if err != nil {
		return
	}
	var harness *string
	if !agent.harness.IsZero() {
		harness = S(agent.harness.String())
	}
	meta := agentMetadata{
		AgentID:       agent.agentID,
		WorkID:        optStrPtr(agent.workID),
		EntityID:      optStrPtr(agent.entityID),
		WrapperBranch: optStrPtr(agent.wrapperBranch),
		Harness:       harness,
		SessionID:     optStrPtr(agent.sessionID),
		Standing:      agent.standing,
		Adhoc:         agent.adhoc,
		LastTaken:     agent.lastTaken,
		LastTakenAt:   agent.lastTakenAt,
		SessionName:   agent.carriedName,
		LastGoal:      agent.lastGoal,
		Project:       agent.project,

		NotificationsBlocked: agent.notificationsBlocked,
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(dir, AgentMetadataFile+".tmp")
	target := filepath.Join(dir, AgentMetadataFile)
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		r.logger.Warn("could not write agent metadata", "reason", daemonlog.IOFailed, "agentId", agent.agentID, "err", err)
		return
	}
	_, werr := f.Write(raw)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		r.logger.Warn("could not rename agent metadata", "reason", daemonlog.IOFailed, "agentId", agent.agentID, "err", err)
	}
}

func agentCredential(env map[string]string) string {
	if env == nil {
		return ""
	}
	tok := env[AgentCredentialEnv]
	if isJavaBlank(tok) {
		return ""
	}
	return tok
}

func optStrPtr(s string) *string {
	if s == "" {
		return nil
	}
	cp := s
	return &cp
}

// --- TerminalTurnGate ---

type heldTurns struct {
	turns   []string
	overdue *time.Timer
}

// TerminalTurnGate holds typed turns for an interactive harness until it has started, then types them
// in order on a background goroutine. Its first hook tells that, and without one they wait on: Claude
// Code sends its SessionStart once the sign-in and trust dialogs of a start are over, and an Enter could
// answer one. Antigravity sends its first hook with its first turn, so there its input line on the screen
// tells it too (awaitAgyPrompt).
type TerminalTurnGate struct {
	typist  func(commandID, text string) commands.GuardedInput
	timeout time.Duration
	retry   time.Duration // how often a held turn is tried again beside a dialog
	logger  *slog.Logger

	mu      sync.Mutex
	started map[string]struct{}
	held    map[string]*heldTurns
	closed  bool
}

// NewTerminalTurnGate constructs a TerminalTurnGate.
func NewTerminalTurnGate(typist func(commandID, text string) commands.GuardedInput, timeout time.Duration, logger *slog.Logger) *TerminalTurnGate {
	if timeout <= 0 {
		timeout = DefaultAgentReadyTimeout
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &TerminalTurnGate{
		typist:  typist,
		timeout: timeout,
		retry:   DefaultHeldTurnRetry,
		logger:  logger,
		started: make(map[string]struct{}),
		held:    make(map[string]*heldTurns),
	}
}

// Type delivers text immediately once commandID has started, otherwise holds it, which counts as
// GuardedInputWritten.
func (g *TerminalTurnGate) Type(commandID, text string) commands.GuardedInput {
	g.mu.Lock()
	h, ok := g.held[commandID]
	// Turns that are still held go first, also when the harness has started.
	if _, started := g.started[commandID]; started && !ok {
		typist := g.typist
		g.mu.Unlock()
		return typist(commandID, text)
	}
	if !ok {
		h = &heldTurns{}
		g.held[commandID] = h
		d := max(time.Millisecond, g.timeout)
		h.overdue = time.AfterFunc(d, func() { g.timedOut(commandID, h) })
	}
	h.turns = append(h.turns, text)
	g.mu.Unlock()
	return commands.GuardedInputWritten
}

// Started marks commandID ready before it returns, and flushes held turns in order off the caller's
// goroutine.
func (g *TerminalTurnGate) Started(commandID string) {
	if commandID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, already := g.started[commandID]; already || g.closed {
		return
	}
	g.started[commandID] = struct{}{}
	if g.held[commandID] != nil {
		go g.flush(commandID)
	}
}

// Forget drops held turns and started state for an ended command.
func (g *TerminalTurnGate) Forget(commandID string) {
	if commandID == "" {
		return
	}
	g.mu.Lock()
	delete(g.started, commandID)
	h := g.held[commandID]
	delete(g.held, commandID)
	g.mu.Unlock()
	if h != nil {
		if h.overdue != nil {
			h.overdue.Stop()
		}
		g.logger.Warn("command ended before harness started; dropped held turns", "reason", daemonlog.CommandEnded,
			"commandId", commandID, "count", len(h.turns))
	}
}

// Holds reports whether turns wait for commandID's first hook.
func (g *TerminalTurnGate) Holds(commandID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held[commandID] != nil
}

// IsStarted reports whether a hook of commandID's harness has come, or its input line was seen.
func (g *TerminalTurnGate) IsStarted(commandID string) bool {
	g.mu.Lock()
	_, ok := g.started[commandID]
	g.mu.Unlock()
	return ok
}

// Close cancels all timers.
func (g *TerminalTurnGate) Close() {
	g.mu.Lock()
	g.closed = true
	for id, h := range g.held {
		if h.overdue != nil {
			h.overdue.Stop()
		}
		delete(g.held, id)
	}
	g.mu.Unlock()
}

func (g *TerminalTurnGate) timedOut(commandID string, expected *heldTurns) {
	g.mu.Lock()
	if g.closed || g.held[commandID] != expected {
		g.mu.Unlock()
		return
	}
	count := len(expected.turns)
	g.mu.Unlock()
	g.logger.Warn("no hook from the harness yet; its turns stay held until one comes", "reason", daemonlog.Timeout,
		"commandId", commandID, "timeout", g.timeout, "count", count)
}

func (g *TerminalTurnGate) flush(commandID string) {
	g.mu.Lock()
	h := g.held[commandID]
	if h == nil { // taken, or the command ended meanwhile
		g.mu.Unlock()
		return
	}
	g.started[commandID] = struct{}{}
	delete(g.held, commandID)
	typist := g.typist
	g.mu.Unlock()
	if h.overdue != nil {
		h.overdue.Stop()
	}
	for _, text := range h.turns {
		typed, warned := typist(commandID, text), false
		for typed != commands.GuardedInputWritten && typed != commands.GuardedInputNotRunning && g.IsStarted(commandID) {
			// The caller was told that it is delivered, so it is not dropped while the terminal runs.
			if !warned {
				g.logger.Warn("a held turn still waits for the input line", "reason", daemonlog.InputNotTaken, "commandId", commandID)
			}
			warned = true
			if typed != commands.GuardedInputLineBusy { // that one has waited already
				time.Sleep(g.retry)
			}
			typed = typist(commandID, text)
		}
		if typed != commands.GuardedInputWritten {
			g.logger.Warn("command stopped before held turn could be typed", "reason", daemonlog.CommandEnded, "commandId", commandID)
			return
		}
	}
}

// --- AgentScopedCommands ---

// AgentScopedCommands wraps a shared codingagents.AgentCommands to scope a launch
// to one agent's working directory, scrubbed env overlay, egress proxy userinfo,
// and remembered session id.
type AgentScopedCommands struct {
	delegate         codingagents.AgentCommands
	workingDirectory string
	environment      func() map[string]string
	ownedSession     func() string
	harness          func() string
	launched         func(commandID string, cmd *commands.Command)
	typed            func(commandID, text string) commands.GuardedInput
}

var _ codingagents.AgentCommands = (*AgentScopedCommands)(nil)

func (a *AgentScopedCommands) inWorkingDirectory(script string) string {
	return "cd -- '" + strings.ReplaceAll(a.workingDirectory, "'", `'\''`) + "' || exit 1\n" + script
}

func (a *AgentScopedCommands) environmentFor(launch map[string]string) map[string]string {
	merged := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && IsSecretEnv(k) {
			merged[k] = ""
		}
	}
	for _, name := range GitSecrets {
		merged[name] = ""
	}
	if a.environment != nil {
		maps.Copy(merged, a.environment())
	}
	maps.Copy(merged, launch)
	proxy := merged["QITS_EGRESS_PROXY"]
	if isJavaBlank(proxy) {
		proxy = os.Getenv("QITS_EGRESS_PROXY")
	}
	token := merged["QITS_TOKEN"]
	if !isJavaBlank(proxy) && !isJavaBlank(token) {
		url := "http://agent:" + encodeRFC3986(strings.TrimSpace(token)) + "@" + strings.TrimSpace(proxy)
		merged["HTTPS_PROXY"] = url
		merged["https_proxy"] = url
		merged["HTTP_PROXY"] = url
		merged["http_proxy"] = url
	}
	return merged
}

func encodeRFC3986(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (a *AgentScopedCommands) LaunchAgent(
	name, script string,
	interactive bool,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	if commandID != "" && a.launched != nil {
		a.launched(commandID, nil)
	}
	cmd, err := a.delegate.LaunchAgent(
		name, a.inWorkingDirectory(script), interactive, a.environmentFor(environment),
		commandID, agentSession, onExit, agent,
	)
	if err == nil && a.launched != nil {
		a.launched(cmd.ID, &cmd)
	}
	return cmd, err
}

func (a *AgentScopedCommands) LaunchChat(
	name, script string,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	protocolFactory commands.ChatProtocolFactory,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	if commandID != "" && a.launched != nil {
		a.launched(commandID, nil)
	}
	cmd, err := a.delegate.LaunchChat(
		name, a.inWorkingDirectory(script), a.environmentFor(environment),
		commandID, agentSession, onExit, protocolFactory, agent,
	)
	if err == nil && a.launched != nil {
		a.launched(cmd.ID, &cmd)
	}
	return cmd, err
}

func (a *AgentScopedCommands) ChatSend(commandID, text string) bool {
	return a.delegate.ChatSend(commandID, text)
}

func (a *AgentScopedCommands) ChatRename(commandID, name string) bool {
	return a.delegate.ChatRename(commandID, name)
}

func (a *AgentScopedCommands) SendKeystrokes(commandID, text string) commands.GuardedInput {
	return a.typed(commandID, text)
}

func (a *AgentScopedCommands) HasDraft(commandID string) bool {
	return a.delegate.HasDraft(commandID)
}

func (a *AgentScopedCommands) SendKeystrokesUnlessDraft(commandID, text string) commands.GuardedInput {
	return a.delegate.SendKeystrokesUnlessDraft(commandID, text)
}

func (a *AgentScopedCommands) ReportAgentSession(commandID, sessionID, transcriptPath string) error {
	return a.delegate.ReportAgentSession(commandID, sessionID, transcriptPath)
}

func (a *AgentScopedCommands) OwnsSession(sessionID string) bool {
	if a.delegate.OwnsSession(sessionID) {
		return true
	}
	return sessionID != "" && a.ownedSession != nil && sessionID == a.ownedSession()
}

func (a *AgentScopedCommands) AgentTypeForSession(sessionID string) (string, bool) {
	if t, ok := a.delegate.AgentTypeForSession(sessionID); ok {
		return t, true
	}
	if sessionID != "" && a.ownedSession != nil && sessionID == a.ownedSession() && a.harness != nil {
		if h := a.harness(); h != "" {
			return h, true
		}
	}
	return "", false
}

// --- DaemonWorkspaceContext ---

// DaemonWorkspaceContext supplies workspace/branch/commit context to commands and agents.
type DaemonWorkspaceContext struct {
	workspaceID string
	branchFn    func() string
	commitFn    func() string
}

var _ commands.CheckoutContext = (*DaemonWorkspaceContext)(nil)

// NewDaemonWorkspaceContext creates a DaemonWorkspaceContext.
func NewDaemonWorkspaceContext(workspaceID string, branchFn, commitFn func() string) *DaemonWorkspaceContext {
	if branchFn == nil {
		branchFn = func() string { return "" }
	}
	if commitFn == nil {
		commitFn = func() string { return "" }
	}
	return &DaemonWorkspaceContext{
		workspaceID: workspaceID,
		branchFn:    branchFn,
		commitFn:    commitFn,
	}
}

func (c *DaemonWorkspaceContext) WorkspaceID() string { return c.workspaceID }
func (c *DaemonWorkspaceContext) Branch() string      { return c.branchFn() }
func (c *DaemonWorkspaceContext) CommitHash() string  { return c.commitFn() }

// --- DaemonAgentDefaults ---

// DaemonAgentDefaults implements codingagents.AgentDefaults backed by ConfigHolder.
type DaemonAgentDefaults struct {
	configFn         func() DaemonQitsConfig
	daemonDefault    apigen.AgentType
	activityTracking bool
	refinementModel  string
	surfaces         *codingagents.AgentSurfaceConfigurations
	ambientFacts     map[string]string
	entityID         string
	entityBlocked    bool
	entityTitle      string
	entityStatus     string
	platformDomain   string
	workLinkProjects *codingagents.WorkLinkProjects
}

var _ codingagents.AgentDefaults = (*DaemonAgentDefaults)(nil)

// AmbientFactsOf builds the prompt-template ambient facts map matching Java's DaemonAgentDefaults.
func AmbientFactsOf(projectID, repoName, repoID, workspaceID, branch string) map[string]string {
	facts := make(map[string]string)
	putFact(facts, "project", projectID)
	if isJavaBlank(repoName) {
		putFact(facts, "repository", repoID)
	} else {
		putFact(facts, "repository", repoName)
	}
	putFact(facts, "workspace", workspaceID)
	putFact(facts, "epic", slugAfter(branch, "epic/"))
	putFact(facts, "ticket", slugAfter(branch, "ticket/"))
	return facts
}

func slugAfter(branch, prefix string) string {
	if isJavaBlank(branch) || !strings.HasPrefix(branch, prefix) || len(branch) == len(prefix) {
		return ""
	}
	return branch[len(prefix):]
}

func putFact(facts map[string]string, key, value string) {
	if !isJavaBlank(value) {
		facts[key] = strings.TrimSpace(value)
	}
}

func (d *DaemonAgentDefaults) declared() *AgentSection {
	if d.configFn == nil {
		return nil
	}
	return d.configFn().Agent
}

func (d *DaemonAgentDefaults) DefaultAgentType() apigen.AgentType {
	if sec := d.declared(); sec != nil && sec.DefaultType != nil {
		if parsed, ok := codingagents.ParseAgentType(*sec.DefaultType); ok {
			return parsed
		}
	}
	if d.daemonDefault.IsZero() {
		return apigen.AgentTypeClaude
	}
	return d.daemonDefault
}

func (d *DaemonAgentDefaults) ActivityTrackingEnabled() bool {
	if sec := d.declared(); sec != nil && sec.ActivityTracking != nil {
		return *sec.ActivityTracking
	}
	return d.activityTracking
}

func (d *DaemonAgentDefaults) RefinementModel() string {
	if sec := d.declared(); sec != nil && sec.RefinementModel != nil && !isJavaBlank(*sec.RefinementModel) {
		return *sec.RefinementModel
	}
	return d.refinementModel
}

func (d *DaemonAgentDefaults) Resolve(requested apigen.AgentType) apigen.AgentType {
	if !requested.IsZero() {
		return requested
	}
	return d.DefaultAgentType()
}

func (d *DaemonAgentDefaults) SurfaceConfigurations() *codingagents.AgentSurfaceConfigurations {
	if d.surfaces == nil {
		return codingagents.ShippedSurfaceConfigurations()
	}
	return d.surfaces
}

func (d *DaemonAgentDefaults) AmbientFacts() map[string]string {
	return maps.Clone(d.ambientFacts)
}

func (d *DaemonAgentDefaults) EntityID() string       { return d.entityID }
func (d *DaemonAgentDefaults) EntityBlocked() bool    { return d.entityBlocked }
func (d *DaemonAgentDefaults) EntityTitle() string    { return d.entityTitle }
func (d *DaemonAgentDefaults) EntityStatus() string   { return d.entityStatus }
func (d *DaemonAgentDefaults) PlatformDomain() string { return d.platformDomain }
func (d *DaemonAgentDefaults) WorkLinksEnabled() bool {
	return !isJavaBlank(d.platformDomain)
}

func (d *DaemonAgentDefaults) WorkLinkProjects() []string {
	seen := make(map[string]struct{})
	for _, s := range codingagents.DefaultWorkLinkProjects(d.entityID) {
		seen[s] = struct{}{}
	}
	if d.workLinkProjects != nil {
		for _, s := range d.workLinkProjects.Slugs() {
			seen[s] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// --- WorkspaceMCPServers -> codingagents.AgentMcpServers adapter ---

type agentMCPServersAdapter struct {
	inner *WorkspaceMCPServers
}

var _ codingagents.AgentMcpServers = agentMCPServersAdapter{}

func (a agentMCPServersAdapter) ServersFor(scope codingagents.AgentMcpScope) []codingagents.ScopedMcp {
	raw := a.inner.ServersFor(MCPScope(scope))
	out := make([]codingagents.ScopedMcp, 0, len(raw))
	for _, s := range raw {
		out = append(out, codingagents.ScopedMcp{
			Key:          s.Key,
			URL:          s.URL,
			AllowedTools: slices.Clone(s.Tools),
			Headers:      maps.Clone(s.Headers),
		})
	}
	return out
}

func (a agentMCPServersAdapter) ServerFor(key string, scope codingagents.AgentMcpScope) (codingagents.ScopedMcp, bool) {
	for _, s := range a.ServersFor(scope) {
		if s.Key == key {
			return s, true
		}
	}
	return codingagents.ScopedMcp{}, false
}

func (a agentMCPServersAdapter) LocalServers() []codingagents.LocalMcp {
	raw := a.inner.LocalServers()
	out := make([]codingagents.LocalMcp, 0, len(raw))
	for _, l := range raw {
		out = append(out, codingagents.LocalMcp{
			Key:          l.Key,
			Command:      l.Command,
			AllowedTools: slices.Clone(l.Tools),
		})
	}
	return out
}

func (a agentMCPServersAdapter) PlatformHeaders() map[string]string {
	return a.inner.PlatformHeaders()
}

// --- AgentConfigurationFile materialization ---

// MaterializeAgentConfigFile writes document to targetPath when both are supplied,
// returns ("", nil) when neither is supplied, and errors when only one is supplied.
func MaterializeAgentConfigFile(document, targetPath string) (string, error) {
	doc := strings.TrimSpace(document)
	target := strings.TrimSpace(targetPath)
	if doc == "" && target == "" {
		return "", nil
	}
	if doc == "" {
		return "", fmt.Errorf(
			"%s names %s but %s is empty. The two are one arrangement: send both or neither.",
			EnvAgentConfigurationPath, target, EnvAgentConfiguration)
	}
	if target == "" {
		return "", fmt.Errorf(
			"%s carries a document but %s says nowhere to put it. Send both or neither.",
			EnvAgentConfiguration, EnvAgentConfigurationPath)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", fmt.Errorf("could not write the agent configuration document to %s: %w", target, err)
	}
	if err := os.WriteFile(target, []byte(doc), 0o644); err != nil {
		return "", fmt.Errorf("could not write the agent configuration document to %s: %w", target, err)
	}
	return target, nil
}

// --- RunCommand executor ---

// ExecuteRunCommand executes a control-socket RunCommand frame, streaming STDOUT/STDERR
// CommandChunks and always terminating with a CommandExit frame.
func ExecuteRunCommand(req RunCommand, emit func(Message)) {
	corrID := req.CorrelationID
	if len(req.Argv) == 0 {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: S("empty argv")})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}
	cmd := exec.Command(req.Argv[0], req.Argv[1:]...)
	if cwd := V(req.Cwd); !isJavaBlank(cwd) {
		cmd.Dir = cwd
	}
	if len(req.Env) > 0 {
		env := envSliceToMap(os.Environ())
		for _, e := range req.Env {
			if e.Name != "" && e.Value != nil {
				env[e.Name] = *e.Value
			}
		}
		cmd.Env = envMapToSlice(env)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: S(err.Error())})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: S(err.Error())})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}
	if err := cmd.Start(); err != nil {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: S(err.Error())})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		pumpStream(stderr, corrID, StreamStderr, emit)
	}()
	pumpStream(stdout, corrID, StreamStdout, emit)
	// cmd.Wait closes the pipes, so every read must finish first.
	wg.Wait()
	err = cmd.Wait()

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				exitCode = 128 + int(ws.Signal())
			} else {
				exitCode = exitErr.ExitCode()
			}
		} else {
			exitCode = 127
		}
	}
	emit(CommandExit{CorrelationID: corrID, ExitCode: exitCode})
}

func pumpStream(r io.ReadCloser, corrID *string, stream string, emit func(Message)) {
	defer func() { _ = r.Close() }()
	buf := make([]byte, runCommandBufSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			emit(CommandChunk{CorrelationID: corrID, Stream: stream, Text: S(string(buf[:n]))})
		}
		if err != nil {
			return
		}
	}
}

// noActions is the empty ActionResolver (actions were removed in qits-1152).
type noActions struct{}

func (noActions) Resolve(string) (commands.ResolvedAction, bool) {
	return commands.ResolvedAction{}, false
}
func (noActions) Actions() []commands.ResolvedAction { return nil }
