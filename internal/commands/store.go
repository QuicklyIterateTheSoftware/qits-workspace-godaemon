package commands

import (
	"regexp"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// DefaultMaxCommands is the number of finished commands retained by CommandStore.
// Matches Java's CommandStore.MAX_COMMANDS.
const DefaultMaxCommands = 200

// CommandStore holds every command this container has run and their logs.
// Nothing here outlives the container process. Running commands are never
// evicted so live processes always remain addressable.
type CommandStore struct {
	mu          sync.RWMutex
	commands    map[string]Command
	logs        map[string]*CommandLogBuffer
	maxCommands int
	logCapacity int
	evicted     atomic.Int64
}

// NewCommandStore creates a CommandStore with default limits (200 commands, 50k lines/command).
func NewCommandStore() *CommandStore {
	return NewCommandStoreWithLimits(DefaultMaxCommands, DefaultLogCapacity)
}

// NewCommandStoreWithLimits creates a CommandStore with explicit retention bounds.
func NewCommandStoreWithLimits(maxCommands, logCapacity int) *CommandStore {
	if maxCommands <= 0 {
		maxCommands = DefaultMaxCommands
	}
	if logCapacity <= 0 {
		logCapacity = DefaultLogCapacity
	}
	return &CommandStore{
		commands:    make(map[string]Command),
		logs:        make(map[string]*CommandLogBuffer),
		maxCommands: maxCommands,
		logCapacity: logCapacity,
	}
}

// Put records a freshly launched command and evicts oldest finished commands if over capacity.
func (s *CommandStore) Put(command Command) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands[command.ID] = command
	if _, ok := s.logs[command.ID]; !ok {
		s.logs[command.ID] = NewCommandLogBuffer(s.logCapacity)
	}
	s.evictIfNeededLocked()
	s.trimFinishedLogsLocked()
}

// Find returns the command with commandID if present.
func (s *CommandStore) Find(commandID string) (Command, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cmd, ok := s.commands[commandID]
	return cmd, ok
}

// Update applies change to commandID atomically if it is still stored.
func (s *CommandStore) Update(commandID string, change func(Command) Command) (Command, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.commands[commandID]
	if !ok {
		return Command{}, false
	}
	updated := change(current)
	s.commands[commandID] = updated
	return updated, true
}

// ListByLaunchedAtDesc returns all stored commands, most-recently-launched first.
func (s *CommandStore) ListByLaunchedAtDesc() []Command {
	s.mu.RLock()
	out := make([]Command, 0, len(s.commands))
	for _, cmd := range s.commands {
		out = append(out, cmd)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].LaunchedAt.After(out[j].LaunchedAt)
	})
	return out
}

// FindByStatus returns commands in status, most-recently-launched first.
func (s *CommandStore) FindByStatus(status apigen.CommandStatus) []Command {
	all := s.ListByLaunchedAtDesc()
	var filtered []Command
	for _, cmd := range all {
		if cmd.Status == status {
			filtered = append(filtered, cmd)
		}
	}
	return filtered
}

// FindRunningByKind returns RUNNING commands of kind, newest first.
func (s *CommandStore) FindRunningByKind(kind apigen.CommandKind) []Command {
	all := s.ListByLaunchedAtDesc()
	var filtered []Command
	for _, cmd := range all {
		if cmd.Kind == kind && cmd.IsRunning() {
			filtered = append(filtered, cmd)
		}
	}
	return filtered
}

// OwnsSession reports whether any command in the store drove sessionID.
func (s *CommandStore) OwnsSession(sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, cmd := range s.commands {
		for _, ref := range cmd.AgentSessions {
			if ref.SessionID == sessionID {
				return true
			}
		}
	}
	return false
}

// AgentTypeForSession returns the recorded agentType for the command that drove sessionID.
func (s *CommandStore) AgentTypeForSession(sessionID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, cmd := range s.commands {
		for _, ref := range cmd.AgentSessions {
			if ref.SessionID == sessionID {
				return cmd.AgentType, true
			}
		}
	}
	return "", false
}

// Log returns commandID's log buffer, creating one on demand.
func (s *CommandStore) Log(commandID string) *CommandLogBuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	buf, ok := s.logs[commandID]
	if !ok {
		buf = NewCommandLogBuffer(s.logCapacity)
		s.logs[commandID] = buf
	}
	return buf
}

// Evicted returns how many finished commands have been evicted for capacity.
func (s *CommandStore) Evicted() int64 {
	return s.evicted.Load()
}

func (s *CommandStore) evictIfNeededLocked() {
	if len(s.commands) <= s.maxCommands {
		return
	}
	finished := s.finishedLocked()
	excess := len(s.commands) - s.maxCommands
	for i := 0; i < excess && i < len(finished); i++ {
		id := finished[i].ID
		delete(s.commands, id)
		delete(s.logs, id)
		s.evicted.Add(1)
	}
}

// finishedLocked returns the finished commands, the oldest first.
func (s *CommandStore) finishedLocked() []Command {
	var finished []Command
	for _, cmd := range s.commands {
		if !cmd.IsRunning() {
			finished = append(finished, cmd)
		}
	}
	sort.Slice(finished, func(i, j int) bool {
		return endedAt(finished[i]).Before(endedAt(finished[j]))
	})
	return finished
}

// trimFinishedLogsLocked keeps of a finished command's transcript only its end once a later command
// went on with its sessions, as that one has it whole, and holds all finished logs to
// MaxFinishedLogBytes, the oldest first.
func (s *CommandStore) trimFinishedLogsLocked() {
	finished := s.finishedLocked()
	total := 0
	for _, cmd := range finished {
		if s.continuedLocked(cmd) {
			s.logs[cmd.ID].Trim(DefaultRingCapacityBytes, apigen.LogChannelTranscript)
		}
		total += s.logs[cmd.ID].Bytes()
	}
	for _, cmd := range finished {
		if total <= MaxFinishedLogBytes {
			return
		}
		total -= s.logs[cmd.ID].Trim(DefaultRingCapacityBytes)
	}
}

// continuedLocked reports whether a later command has all of cmd's sessions.
func (s *CommandStore) continuedLocked(cmd Command) bool {
	if len(cmd.AgentSessions) == 0 {
		return false
	}
	for _, other := range s.commands {
		if !other.LaunchedAt.After(cmd.LaunchedAt) {
			continue
		}
		missing := slices.ContainsFunc(cmd.AgentSessions, func(ref AgentSessionRef) bool {
			return !slices.ContainsFunc(other.AgentSessions, func(o AgentSessionRef) bool { return o.SessionID == ref.SessionID })
		})
		if !missing {
			return true
		}
	}
	return false
}

func endedAt(cmd Command) time.Time {
	if cmd.FinishedAt != nil {
		return *cmd.FinishedAt
	}
	return cmd.LaunchedAt
}

// --- CommandLifecycleService (1:1 port of Java) --------------------------------

// CommandLifecycleService owns every write to a Command so status transitions
// are idempotent (first writer wins) across request threads and reader goroutines.
type CommandLifecycleService struct {
	store          *CommandStore
	changeListener CommandChangeListener
}

// NewCommandLifecycleService creates a CommandLifecycleService. changeListener may be nil.
func NewCommandLifecycleService(store *CommandStore, changeListener CommandChangeListener) *CommandLifecycleService {
	return &CommandLifecycleService{
		store:          store,
		changeListener: changeListener,
	}
}

// CreateRunning records a new RUNNING command and returns it.
// If commandID is empty, a fresh UUID is generated.
func (s *CommandLifecycleService) CreateRunning(
	branch, commitHash, actionID, actionName, executeScript string,
	interactive bool,
	kind apigen.CommandKind,
	commandID string,
	initialAgentSession *AgentSessionRef,
	agent AgentLaunchMetadata,
) Command {
	if commandID == "" {
		commandID = uuid.NewString()
	}
	cmd := NewRunningCommand(
		commandID,
		kind,
		branch,
		commitHash,
		actionID,
		actionName,
		executeScript,
		interactive,
		agent.AgentType,
		agent.AgentSurface,
		agent.LaunchRecord,
		time.Now().UTC(),
	)
	if initialAgentSession != nil {
		cmd = cmd.WithSession(*initialAgentSession)
	}
	s.store.Put(cmd)
	s.fireChanged()
	return cmd
}

// RecordAgentSessionReport records a SessionStart hook report on a running command.
func (s *CommandLifecycleService) RecordAgentSessionReport(
	commandID, sessionID, transcriptPath string,
) (Command, error) {
	cmd, ok := s.store.Find(commandID)
	if !ok {
		return Command{}, NewCommandNotFoundError("Command not found: " + commandID)
	}
	if !cmd.IsRunning() {
		return Command{}, NewInvalidCommandRequestError("Command is not running: " + commandID)
	}
	current := cmd.CurrentSession()
	var updated Command
	if current != nil && current.SessionID == sessionID {
		if current.TranscriptPath != "" {
			return cmd, nil
		}
		repl := *current
		repl.TranscriptPath = transcriptPath
		updated = cmd.ReplaceCurrentSession(repl)
	} else {
		source := apigen.AgentSessionSourceReported
		if current != nil {
			source = apigen.AgentSessionSourceSwitched
		}
		updated = cmd.WithSession(AgentSessionRef{
			SessionID:      sessionID,
			Source:         source,
			TranscriptPath: transcriptPath,
			RecordedAt:     time.Now().UTC(),
		})
	}
	stored, ok := s.store.Update(commandID, func(Command) Command { return updated })
	if !ok {
		stored = updated
	}
	s.fireChanged()
	return stored, nil
}

// MarkExited transitions commandID from RUNNING to EXITED (idempotent).
func (s *CommandLifecycleService) MarkExited(commandID string, exitCode int) {
	s.finishIfRunning(commandID, apigen.CommandStatusExited, exitCode)
}

// MarkTerminated transitions commandID from RUNNING to TERMINATED (idempotent).
func (s *CommandLifecycleService) MarkTerminated(commandID string, exitCode int) {
	s.finishIfRunning(commandID, apigen.CommandStatusTerminated, exitCode)
}

func (s *CommandLifecycleService) finishIfRunning(commandID string, status apigen.CommandStatus, exitCode int) {
	transitioned := false
	s.store.Update(commandID, func(cmd Command) Command {
		if !cmd.IsRunning() {
			return cmd
		}
		transitioned = true
		return cmd.Finished(status, exitCode, time.Now().UTC())
	})
	if transitioned {
		s.fireChanged()
	}
}

func (s *CommandLifecycleService) fireChanged() {
	if s.changeListener != nil {
		s.changeListener()
	}
}

// --- CommandService (1:1 port of Java) -----------------------------------------

var (
	uuidSessionPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	otherSessionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// CommandService is the high-level entry point the daemon's HTTP API sits on.
type CommandService struct {
	store      *CommandStore
	registry   *CommandRegistry
	lifecycle  *CommandLifecycleService
	logService *CommandLogService
	checkout   CheckoutContext
	actions    ActionResolver
}

// NewCommandService creates a CommandService wiring store, registry, lifecycle,
// logging, checkout context, and action resolver.
func NewCommandService(
	store *CommandStore,
	registry *CommandRegistry,
	lifecycle *CommandLifecycleService,
	logService *CommandLogService,
	checkout CheckoutContext,
	actions ActionResolver,
) *CommandService {
	return &CommandService{
		store:      store,
		registry:   registry,
		lifecycle:  lifecycle,
		logService: logService,
		checkout:   checkout,
		actions:    actions,
	}
}

// Launch launches a declared action by id and returns its RUNNING Command.
func (s *CommandService) Launch(actionID string) (Command, error) {
	if s.actions == nil {
		return Command{}, NewInvalidCommandRequestError("No action declared in .qits-config.yml with id: " + actionID)
	}
	action, ok := s.actions.Resolve(actionID)
	if !ok {
		return Command{}, NewInvalidCommandRequestError("No action declared in .qits-config.yml with id: " + actionID)
	}
	cmd, env, err := s.prepare(launchDescriptor{
		actionID:    action.ID,
		name:        action.Name,
		script:      action.ExecuteScript,
		interactive: action.Interactive,
		environment: action.Environment,
		kind:        apigen.CommandKindTerminal,
	})
	if err != nil {
		return Command{}, err
	}
	if err := s.registry.Spawn(cmd.ID, cmd.ExecuteScript, env, s.onExit, s.logService); err != nil {
		s.lifecycle.MarkExited(cmd.ID, -1)
		return Command{}, err
	}
	return cmd, nil
}

// LaunchAgent launches a coding-agent terminal session. The real script is run
// while AgentLaunchMetadata.Redact(script) is stored.
func (s *CommandService) LaunchAgent(
	name, script string,
	interactive bool,
	environment map[string]string,
	commandID string,
	agentSession *AgentSessionRef,
	extraExitListener CommandExitListener,
	agent AgentLaunchMetadata,
) (Command, error) {
	cmd, env, err := s.prepare(launchDescriptor{
		name:         name,
		script:       script,
		interactive:  interactive,
		environment:  environment,
		kind:         apigen.CommandKindTerminal,
		commandID:    commandID,
		agentSession: agentSession,
		agent:        agent,
	})
	if err != nil {
		return Command{}, err
	}
	if err := s.registry.Spawn(cmd.ID, script, env, s.composeExit(extraExitListener), s.logService); err != nil {
		s.lifecycle.MarkExited(cmd.ID, -1)
		return Command{}, err
	}
	return cmd, nil
}

// LaunchChat launches a coding-agent chat session on plain pipes.
// A nil protocolFactory selects StreamJsonChatProtocol.
func (s *CommandService) LaunchChat(
	name, script string,
	environment map[string]string,
	commandID string,
	agentSession *AgentSessionRef,
	extraExitListener CommandExitListener,
	protocolFactory ChatProtocolFactory,
	agent AgentLaunchMetadata,
) (Command, error) {
	cmd, env, err := s.prepare(launchDescriptor{
		name:         name,
		script:       script,
		interactive:  false,
		environment:  environment,
		kind:         apigen.CommandKindChat,
		commandID:    commandID,
		agentSession: agentSession,
		agent:        agent,
	})
	if err != nil {
		return Command{}, err
	}
	if err := s.registry.SpawnChat(
		cmd.ID,
		script,
		env,
		protocolFactory,
		s.composeExit(extraExitListener),
		s.logService,
		s.logService,
	); err != nil {
		s.lifecycle.MarkExited(cmd.ID, -1)
		return Command{}, err
	}
	return cmd, nil
}

type launchDescriptor struct {
	actionID     string
	name         string
	script       string
	interactive  bool
	environment  map[string]string
	kind         apigen.CommandKind
	commandID    string
	agentSession *AgentSessionRef
	agent        AgentLaunchMetadata
}

func (s *CommandService) prepare(d launchDescriptor) (Command, map[string]string, error) {
	if err := s.registry.RequireCheckout(); err != nil {
		return Command{}, nil, err
	}
	var branch, commitHash string
	if s.checkout != nil {
		branch = s.checkout.Branch()
		commitHash = s.checkout.CommitHash()
	}
	cmd := s.lifecycle.CreateRunning(
		branch,
		commitHash,
		d.actionID,
		d.name,
		d.agent.Redact(d.script),
		d.interactive,
		d.kind,
		d.commandID,
		d.agentSession,
		d.agent,
	)
	env := make(map[string]string, len(d.environment)+1)
	env["TERM"] = "xterm-256color"
	for k, v := range d.environment {
		env[k] = v
	}
	return cmd, env, nil
}

func (s *CommandService) onExit(commandID string, exitCode int, terminatedManually bool) {
	if terminatedManually {
		s.lifecycle.MarkTerminated(commandID, exitCode)
	} else {
		s.lifecycle.MarkExited(commandID, exitCode)
	}
}

func (s *CommandService) composeExit(extra CommandExitListener) CommandExitListener {
	if extra == nil {
		return s.onExit
	}
	return func(commandID string, exitCode int, terminatedManually bool) {
		s.onExit(commandID, exitCode, terminatedManually)
		extra(commandID, exitCode, terminatedManually)
	}
}

// Terminate stops a running command and returns its updated state.
func (s *CommandService) Terminate(commandID string) (Command, error) {
	if _, err := s.Get(commandID); err != nil {
		return Command{}, err
	}
	s.registry.Terminate(commandID)
	return s.Get(commandID)
}

// Get returns the command with commandID, or ErrCommandNotFound.
func (s *CommandService) Get(commandID string) (Command, error) {
	cmd, ok := s.store.Find(commandID)
	if !ok {
		return Command{}, NewCommandNotFoundError("Command not found: " + commandID)
	}
	return cmd, nil
}

// cursorPattern is every cursor there may be, those of other versions too. What fits and is none of
// the log gets a reset, not a refusal: a caller has no other use for a cursor it was given.
var cursorPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Log answers q from commandID's log. For a CHAT command, LogChannelTranscript is the merged
// transcript with its error results (LogQuery.Chat).
func (s *CommandService) Log(commandID string, q LogQuery) (LogPage, error) {
	if q.Cursor != "" && !cursorPattern.MatchString(q.Cursor) {
		return LogPage{}, NewInvalidCommandRequestError("Invalid cursor")
	}
	cmd, err := s.Get(commandID)
	if err != nil {
		return LogPage{}, err
	}
	q.Chat = q.Channel == apigen.LogChannelTranscript && cmd.Kind == apigen.CommandKindChat
	return s.logService.Read(commandID, q), nil
}

// ReportAgentSession validates sessionID and records the SessionStart hook report.
func (s *CommandService) ReportAgentSession(commandID, sessionID, transcriptPath string) (Command, error) {
	if !uuidSessionPattern.MatchString(sessionID) && !otherSessionPattern.MatchString(sessionID) {
		return Command{}, NewInvalidCommandRequestError("Invalid session id: " + sessionID)
	}
	return s.lifecycle.RecordAgentSessionReport(commandID, sessionID, transcriptPath)
}

// List returns commands newest first, optionally narrowed by status.
func (s *CommandService) List(status apigen.CommandStatus) []Command {
	if status.IsZero() {
		return s.store.ListByLaunchedAtDesc()
	}
	return s.store.FindByStatus(status)
}
