package codingagents

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents/acp"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

const (
	// TaskPromptBootstrap is the default one-sentence bootstrap turn for autonomous runs.
	TaskPromptBootstrap = "Read the work item this workspace is for with the qits MCP server's work_details tool, then implement what it describes."

	// ComposedRunPrompt steers unattended composed runs (epic.autonomous, ticket.dispatch).
	ComposedRunPrompt = "You are orchestrating this run rather than typing it. The task prompt says what to " +
		"build; the order it is built in, the checking that it works and the report at the end " +
		"are yours, and the bulk of the code is not.\n\n" +
		"Read the task prompt and the repository first, then plan the work as a sequence of " +
		"self-contained programming tasks and hand each one to a subagent, stated completely — " +
		"the files, the change, what done looks like. Planning, sequencing and the final report " +
		"stay in this session. Choose each subagent's model by scope and expected difficulty: " +
		"Sonnet for mechanical, narrow, well-specified edits, and Opus for anything wide, " +
		"ambiguous or architecturally load-bearing.\n\n" +
		"Delegating the work does not delegate the verification. A subagent's report is a claim " +
		"and not a result: build the project yourself, run the tests yourself, and read what " +
		"changed before you say the work is done."

	// QitsMCPKey is the central platform-access MCP server key.
	QitsMCPKey = "qits"

	// ProjectWorkAutocompact is the --autocompact threshold for the long-lived project.work desk.
	ProjectWorkAutocompact = "400k"

	// ReadOnlyMarker is the query parameter appended to read-only fenced platform MCP URLs.
	ReadOnlyMarker = "agentReadOnly=true"

	containerEntityKey = ""
)

// QitsPreApprovedTools is the pre-approval list for the central qits MCP server, on Claude Code and
// on Antigravity, which renders it as its own permission rule.
var QitsPreApprovedTools = []string{"mcp__qits__*"}

type sessionEntity struct {
	id    string
	facts EntityFacts
}

type chatName struct {
	entityKey  string
	surfaceKey string
}

const (
	// RenameCommand and a name after it rename a Claude Code or an Antigravity
	// session from its prompt.
	RenameCommand = "/rename "

	// maxLaunchScript is the longest launch script. The shell gets it as one argument, for which Linux
	// allows 128 KiB; the rest is for what is written in front of it.
	maxLaunchScript = 120 * 1024
)

type interactiveName struct {
	mu         sync.Mutex
	entityKey  string
	surfaceKey string
	carried    string
	pending    string
	state      string
	// opening: the launch gave a first prompt whose turn has not begun. The harness says that it is idle just
	// before that, and a /rename typed then can be lost (qits-5619).
	opening bool
	// remoteControlPending: fresh interactive Antigravity launch with -i omitted --remote-control to avoid
	// the double-conversation startup race; /remote-control is typed once the opening turn ends (qits-5678).
	remoteControlPending bool
}

// PinnedSession holds a launch's pre-generated command id and optional initial session ref.
type PinnedSession struct {
	CommandID string
	Ref       *commands.AgentSessionRef
	// TrackActivity, PersonLed and DenyPrompts are AgentLaunchRequest's, and PersonName is its name for the person.
	TrackActivity, PersonLed, DenyPrompts bool
	PersonName                            string
}

// RenderedLaunch pairs the rendered LaunchSpec with its AgentLaunchRecord and secret redactions.
type RenderedLaunch struct {
	Spec       LaunchSpec
	Record     AgentLaunchRecord
	Redactions []string
}

// AttachedServers holds resolved platform MCP servers and any skip notes.
type AttachedServers struct {
	Servers []ScopedMcp
	Notes   []string
}

// AgentLaunchService launches coding-agent sessions as first-class commands.
type AgentLaunchService struct {
	commands            AgentCommands
	authStatus          *AgentAuthStatus
	transcripts         *AgentTranscriptService
	transcriptTail      *AgentTranscriptTailService
	defaults            AgentDefaults
	mcpServers          AgentMcpServers
	checkout            commands.CheckoutContext
	claudeMount         string
	hooksPort           int
	taskPromptBootstrap string

	mu                    sync.Mutex
	entities              map[string]sessionEntity
	hostName              string // the host's own name for the container's sessions, "" for that of the entity
	renameableChats       map[string]chatName
	namedAtSpawn          map[string]string
	renameableInteractive map[string]*interactiveName
}

// NewAgentLaunchService constructs an AgentLaunchService.
func NewAgentLaunchService(
	cmdAdapter AgentCommands,
	authStatus *AgentAuthStatus,
	transcripts *AgentTranscriptService,
	transcriptTail *AgentTranscriptTailService,
	defaults AgentDefaults,
	mcpServers AgentMcpServers,
	checkout commands.CheckoutContext,
	claudeMount string,
	hooksPort int,
	taskPromptBootstrap string,
) *AgentLaunchService {
	if taskPromptBootstrap == "" {
		taskPromptBootstrap = TaskPromptBootstrap
	}
	return &AgentLaunchService{
		commands:              cmdAdapter,
		authStatus:            authStatus,
		transcripts:           transcripts,
		transcriptTail:        transcriptTail,
		defaults:              defaults,
		mcpServers:            mcpServers,
		checkout:              checkout,
		claudeMount:           claudeMount,
		hooksPort:             hooksPort,
		taskPromptBootstrap:   taskPromptBootstrap,
		entities:              map[string]sessionEntity{containerEntityKey: {facts: EntityFactsOf(defaults)}},
		renameableChats:       make(map[string]chatName),
		namedAtSpawn:          make(map[string]string),
		renameableInteractive: make(map[string]*interactiveName),
	}
}

// TaskPromptBootstrap returns the bootstrap sentence used for deliverTaskPrompt launches.
func (s *AgentLaunchService) TaskPromptBootstrap() string {
	return s.taskPromptBootstrap
}

// SessionReportURL returns the loopback hook webhook URL for commandID.
func (s *AgentLaunchService) SessionReportURL(commandID string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/hooks/claude-code?commandId=%s", s.hooksPort, commandID)
}

// SetEntity updates the container's own entity facts and renames matching live sessions.
func (s *AgentLaunchService) SetEntity(facts EntityFacts) int {
	return s.SetEntityForKey(containerEntityKey, "", facts)
}

// SetEntityForKey updates key's entity facts (keeping id if qualifiedID is empty)
// and renames live sessions launched for key.
func (s *AgentLaunchService) SetEntityForKey(key, qualifiedID string, facts EntityFacts) int {
	return s.StoreEntity(key, qualifiedID, facts)()
}

// StoreEntity is SetEntityForKey that leaves the renaming to its caller. A rename is typed, and that
// waits for hooks: rename must not run under a lock that a hook needs.
func (s *AgentLaunchService) StoreEntity(key, qualifiedID string, facts EntityFacts) (rename func() int) {
	ek := normalizeEntityKey(key)
	s.mu.Lock()
	old := s.entities[ek]
	id := old.id
	if qualifiedID != "" {
		id = qualifiedID
	}
	s.entities[ek] = sessionEntity{id: id, facts: facts}
	s.mu.Unlock()
	return s.renaming(ek)
}

// StoreName sets the host's own name for the sessions, which counts before the entity's (qits-5619). As with
// StoreEntity its caller renames.
func (s *AgentLaunchService) StoreName(name string) (rename func() int) {
	s.mu.Lock()
	s.hostName = name
	s.mu.Unlock()
	return s.renaming(containerEntityKey)
}

func (s *AgentLaunchService) renaming(ek string) func() int {
	s.mu.Lock()
	chats := make(map[string]chatName, len(s.renameableChats))
	maps.Copy(chats, s.renameableChats)
	interactives := make(map[string]*interactiveName, len(s.renameableInteractive))
	maps.Copy(interactives, s.renameableInteractive)
	s.mu.Unlock()
	return func() int { return s.renameSessions(ek, chats, interactives) }
}

func (s *AgentLaunchService) renameSessions(ek string, chats map[string]chatName, interactives map[string]*interactiveName) int {
	renamed := 0
	for cmdID, named := range chats {
		if named.entityKey != ek {
			continue
		}
		if s.commands.ChatRename(cmdID, s.sessionName(ek, named.surfaceKey)) {
			renamed++
		} else {
			s.mu.Lock()
			if cur, ok := s.renameableChats[cmdID]; ok && cur == named {
				delete(s.renameableChats, cmdID)
			}
			s.mu.Unlock()
		}
	}
	for cmdID, sess := range interactives {
		if sess.entityKey == ek && s.retarget(cmdID, sess) {
			renamed++
		}
	}
	return renamed
}

// SetBlocked updates only the blocked flag on the container's entity facts.
func (s *AgentLaunchService) SetBlocked(blocked bool) int {
	return s.SetEntity(s.Entity().WithBlocked(blocked))
}

// SetBlockedWithSource updates blocked and blockSource on the container's entity facts.
func (s *AgentLaunchService) SetBlockedWithSource(blocked bool, blockSource string) int {
	return s.SetEntity(s.Entity().WithBlockedSource(blocked, blockSource))
}

// Blocked reports whether the container's entity is currently blocked.
func (s *AgentLaunchService) Blocked() bool {
	return s.Entity().Blocked
}

// Entity returns the container's current EntityFacts.
func (s *AgentLaunchService) Entity() EntityFacts {
	return s.EntityForKey(containerEntityKey)
}

// EntityForKey returns key's current EntityFacts.
func (s *AgentLaunchService) EntityForKey(key string) EntityFacts {
	ek := normalizeEntityKey(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entities[ek].facts
}

// OnActivity notifies the service of a hook-derived activity state (IDLE/BUSY/WAITING/ENDED).
func (s *AgentLaunchService) OnActivity(commandID, state string) {
	if commandID == "" || state == "" {
		return
	}
	s.mu.Lock()
	sess := s.renameableInteractive[commandID]
	s.mu.Unlock()
	if sess == nil {
		return
	}
	word := strings.ToUpper(strings.TrimSpace(state))
	if word == "ENDED" {
		s.mu.Lock()
		if s.renameableInteractive[commandID] == sess {
			delete(s.renameableInteractive, commandID)
		}
		s.mu.Unlock()
		return
	}
	sess.mu.Lock()
	if word == "BUSY" {
		sess.opening = false
	}
	sess.state = word
	sess.mu.Unlock()
	s.deliverRename(commandID, sess)
}

func (s *AgentLaunchService) retarget(commandID string, sess *interactiveName) bool {
	name := s.sessionName(sess.entityKey, sess.surfaceKey)
	sess.mu.Lock()
	if name == sess.carried {
		sess.pending = ""
	} else {
		sess.pending = name
	}
	sess.mu.Unlock()
	return s.deliverRename(commandID, sess)
}

func (s *AgentLaunchService) deliverRename(commandID string, sess *interactiveName) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.state != "IDLE" || sess.opening {
		return true
	}
	if sess.remoteControlPending {
		switch s.commands.SendKeystrokesUnlessDraft(commandID, RemoteControlCommand) {
		case commands.GuardedInputWritten:
			sess.remoteControlPending = false
		case commands.GuardedInputHeldForDraft, commands.GuardedInputHeldForDialog:
			return true
		default:
			s.mu.Lock()
			if s.renameableInteractive[commandID] == sess {
				delete(s.renameableInteractive, commandID)
			}
			s.mu.Unlock()
			return false
		}
	}
	if sess.pending == "" {
		return true
	}
	switch s.commands.SendKeystrokesUnlessDraft(commandID, RenameCommand+sess.pending) {
	case commands.GuardedInputWritten:
		sess.carried = sess.pending
		sess.pending = ""
		return true
	case commands.GuardedInputHeldForDraft, commands.GuardedInputHeldForDialog:
		return true
	default:
		s.mu.Lock()
		if s.renameableInteractive[commandID] == sess {
			delete(s.renameableInteractive, commandID)
		}
		s.mu.Unlock()
		return false
	}
}

// Launch dispatches to LaunchChat or LaunchInteractive based on req.Mode.
func (s *AgentLaunchService) Launch(req AgentLaunchRequest) (commands.Command, error) {
	if req.Scope == "" {
		return commands.Command{}, commands.NewInvalidCommandRequestError("scope is required")
	}
	if err := req.Validate(); err != nil {
		return commands.Command{}, err
	}
	if req.Fork && strings.TrimSpace(req.ResumeSessionID) == "" {
		return commands.Command{}, commands.NewInvalidCommandRequestError("fork requires resumeSessionId")
	}
	if req.ModeOrDefault() == apigen.AgentLaunchModeInteractive {
		return s.LaunchInteractive(req)
	}
	return s.LaunchChat(req)
}

// LaunchChat launches a pipe-backed chat command (Claude stream-json or Kimi ACP).
func (s *AgentLaunchService) LaunchChat(req AgentLaunchRequest) (commands.Command, error) {
	surface, err := req.RequiredSurface()
	if err != nil {
		return commands.Command{}, err
	}
	if err := req.Validate(); err != nil {
		return commands.Command{}, err
	}
	agentType := s.resolveHarness(req.ResumeSessionID, req.AgentType)
	if err := s.requireSignedIn(agentType); err != nil {
		return commands.Command{}, err
	}
	pinned, err := s.PinSession(req.ResumeSessionID, req.Fork, agentType)
	if err != nil {
		return commands.Command{}, err
	}
	pinned.TrackActivity, pinned.PersonLed, pinned.PersonName = req.TrackActivity, req.PersonLed, req.PersonName
	pinned.DenyPrompts = req.DenyPrompts || agentType == apigen.AgentTypeClaude // qits-5903
	entityKey := s.rememberEntity(req)
	rendered, err := s.RenderedChat(req.Scope, surface, pinned, agentType, req.AgentConfigDir, req.Environment, entityKey)
	if err != nil {
		return commands.Command{}, err
	}
	cfg := s.configurationFor(surface)
	cfg.RemoteControl = cfg.RemoteControl || pinned.PersonLed
	var factory commands.ChatProtocolFactory
	switch agentType {
	case apigen.AgentTypeKimi:
		acpCfg := s.BuildAcpSessionConfig(req.Scope, surface, pinned, false, req.Environment)
		factory = func(proc commands.ChatProcess, _ string) commands.ChatProtocol {
			return acp.NewAcpChatProtocol(proc, acpCfg)
		}
	case apigen.AgentTypeAgy:
		factory = s.agyChatProtocol(pinned)
	default:
		factory = s.claudeChatProtocol(pinned, surface, cfg, entityKey)
	}

	cmd, err := s.commands.LaunchChat(
		harnessDisplayName(agentType, false),
		rendered.Spec.Script,
		rendered.Spec.Environment,
		pinned.CommandID,
		pinned.Ref,
		s.liveTranscriptSweep(),
		factory,
		commands.AgentLaunchMetadata{
			AgentType:    agentType.String(),
			AgentSurface: surface.String(),
			LaunchRecord: rendered.Record.ToJSON(),
			Redactions:   rendered.Redactions,
		},
	)
	if err != nil {
		return commands.Command{}, err
	}
	s.trackRenameable(cmd.ID, surface, entityKey)
	if s.transcriptTail != nil {
		s.transcriptTail.StartTail(cmd.ID, agentType)
	}
	for _, turn := range s.openingTurns(cfg, req) {
		s.commands.ChatSend(cmd.ID, turn)
	}
	return cmd, nil
}

// LaunchAutonomous spawns an unattended read-only-fenced chat run fetching its task over MCP.
func (s *AgentLaunchService) LaunchAutonomous(name, agentConfigDir string) (commands.Command, error) {
	agentType := s.defaultAgentType()
	if err := s.requireSignedIn(agentType); err != nil {
		return commands.Command{}, err
	}
	pinned, err := s.PinSession("", false, agentType)
	if err != nil {
		return commands.Command{}, err
	}
	rendered, err := s.RenderedAutonomousChat(AgentMcpScopeRepository, apigen.AgentSurfaceEpicAutonomous, pinned, agentType, agentConfigDir)
	if err != nil {
		return commands.Command{}, err
	}
	cfg := s.configurationFor(apigen.AgentSurfaceEpicAutonomous)
	var factory commands.ChatProtocolFactory
	switch agentType {
	case apigen.AgentTypeKimi:
		acpCfg := s.BuildAcpSessionConfig(AgentMcpScopeRepository, apigen.AgentSurfaceEpicAutonomous, pinned, true, nil)
		factory = func(proc commands.ChatProcess, _ string) commands.ChatProtocol {
			return acp.NewAcpChatProtocol(proc, acpCfg)
		}
	case apigen.AgentTypeAgy:
		factory = s.agyChatProtocol(pinned)
	default:
		factory = s.claudeChatProtocol(pinned, apigen.AgentSurfaceEpicAutonomous, cfg, containerEntityKey)
	}

	cmd, err := s.commands.LaunchChat(
		name,
		rendered.Spec.Script,
		rendered.Spec.Environment,
		pinned.CommandID,
		pinned.Ref,
		s.liveTranscriptSweep(),
		factory,
		commands.AgentLaunchMetadata{
			AgentType:    agentType.String(),
			AgentSurface: apigen.AgentSurfaceEpicAutonomous.String(),
			LaunchRecord: rendered.Record.ToJSON(),
			Redactions:   rendered.Redactions,
		},
	)
	if err != nil {
		return commands.Command{}, err
	}
	s.trackRenameable(cmd.ID, apigen.AgentSurfaceEpicAutonomous, containerEntityKey)
	if s.transcriptTail != nil {
		s.transcriptTail.StartTail(cmd.ID, agentType)
	}
	s.commands.ChatSend(cmd.ID, s.taskPromptTurn(cfg))
	return cmd, nil
}

// LaunchInteractive launches the full interactive agent TUI over a PTY.
func (s *AgentLaunchService) LaunchInteractive(req AgentLaunchRequest) (commands.Command, error) {
	surface, err := req.RequiredSurface()
	if err != nil {
		return commands.Command{}, err
	}
	if err := req.Validate(); err != nil {
		return commands.Command{}, err
	}
	agentType := s.resolveHarness(req.ResumeSessionID, req.AgentType)
	if !SupportsFork(agentType) && req.Fork {
		return commands.Command{}, commands.NewInvalidCommandRequestError("fork is not supported by " + agentLabel(agentType))
	}
	if err := s.requireSignedIn(agentType); err != nil {
		return commands.Command{}, err
	}
	if err := s.agyFirstStart(agentType, req.AgyTermsAccepted, req.DenyPrompts); err != nil {
		return commands.Command{}, err
	}
	pinned, err := s.PinSession(req.ResumeSessionID, req.Fork, agentType)
	if err != nil {
		return commands.Command{}, err
	}
	pinned.TrackActivity, pinned.PersonLed, pinned.PersonName = req.TrackActivity, req.PersonLed, req.PersonName
	pinned.DenyPrompts = req.DenyPrompts || agentType == apigen.AgentTypeClaude // qits-5903
	cfg := s.configurationFor(surface)
	// All that is said first is one launch prompt: text typed while the harness starts can be cut.
	prompt := strings.Join(s.openingTurns(cfg, req), "\n\n")
	entityKey := s.rememberEntity(req)
	rendered, err := s.RenderedInteractive(req.Scope, surface, prompt, pinned, agentType, req.AgentConfigDir, req.Environment, entityKey)
	tooLong := err == nil && len(rendered.Spec.Script) > maxLaunchScript
	if tooLong { // the harness would not start at all, so the prompt is typed
		rendered, err = s.RenderedInteractive(req.Scope, surface, "", pinned, agentType, req.AgentConfigDir, req.Environment, entityKey)
	}
	if err != nil {
		return commands.Command{}, err
	}
	var tracked *interactiveName
	// Not for a person's terminal: typed on a guess of its state, a rename could answer a dialog there.
	// Such a session is renamed as it gets a notice (workspacemode/session_name.go).
	// An Antigravity launch carries no name, so its first one is typed too, once a hook tells that the
	// harness is at its prompt (qits-5312).
	named := rendered.Record.RemoteControlName != "" || cfg.RemoteControl && NamedOnlyByRename(agentType)
	if named && !req.PersonLed {
		tracked = &interactiveName{
			entityKey:            entityKey,
			surfaceKey:           surface.String(),
			carried:              rendered.Record.RemoteControlName,
			opening:              prompt != "",
			remoteControlPending: agentType == apigen.AgentTypeAgy && cfg.RemoteControl && req.ResumeSessionID == "" && prompt != "" && !tooLong,
		}
		s.mu.Lock()
		if s.hostName != "" && req.ResumeSessionID != "" {
			tracked.carried = "" // a resumed session may keep the name it had, so the new one is typed too
		}
		s.renameableInteractive[pinned.CommandID] = tracked
		s.mu.Unlock()
	}
	sweep := s.liveTranscriptSweep()
	cmd, err := s.commands.LaunchAgent(
		harnessDisplayName(agentType, true),
		rendered.Spec.Script,
		true,
		rendered.Spec.Environment,
		pinned.CommandID,
		pinned.Ref,
		func(commandID string, exitCode int, terminatedManually bool) {
			s.mu.Lock()
			delete(s.renameableInteractive, commandID)
			s.mu.Unlock()
			sweep(commandID, exitCode, terminatedManually)
		},
		commands.AgentLaunchMetadata{
			AgentType:    agentType.String(),
			AgentSurface: surface.String(),
			LaunchRecord: rendered.Record.ToJSON(),
			Redactions:   rendered.Redactions,
		},
	)
	if err != nil {
		s.mu.Lock()
		delete(s.renameableInteractive, pinned.CommandID)
		s.mu.Unlock()
		return commands.Command{}, err
	}
	if tracked != nil {
		s.retarget(pinned.CommandID, tracked)
	}
	if s.transcriptTail != nil {
		s.transcriptTail.StartTail(cmd.ID, agentType)
	}
	if tooLong {
		s.commands.SendKeystrokes(cmd.ID, prompt)
	}
	return cmd, nil
}

// LaunchLogin launches an interactive sign-in terminal for agentType.
// Returns *ClaudeLoginHeldByEgressError when Claude credentials hold qits-egress's placeholder.
func (s *AgentLaunchService) LaunchLogin(agentType apigen.AgentType) (commands.Command, error) {
	if agentType == apigen.AgentTypeClaude && ClaudeLoginHeldByEgress(s.claudeMount) {
		return commands.Command{}, NewClaudeLoginHeldByEgressError()
	}
	if agentType == apigen.AgentTypeAgy && AgyLoginHeldByEgress(s.claudeMount) {
		return commands.Command{}, NewAgyLoginHeldByEgressError()
	}
	spec := s.RenderLogin(agentType)
	name := "Claude sign-in"
	switch agentType {
	case apigen.AgentTypeKimi:
		name = "Kimi sign-in"
	case apigen.AgentTypeAgy:
		name = "Antigravity sign-in"
	}
	return s.commands.LaunchAgent(
		name,
		spec.Script,
		true,
		spec.Environment,
		"",
		nil,
		nil,
		commands.AgentLaunchMetadata{AgentType: agentType.String()},
	)
}

// RenderLogin renders the login terminal LaunchSpec with credential-volume env overlay.
func (s *AgentLaunchService) RenderLogin(agentType apigen.AgentType) LaunchSpec {
	env := make(map[string]string)
	if strings.TrimSpace(s.claudeMount) != "" {
		if UsesHomeMount(agentType) {
			env["HOME"] = s.claudeMount
		} else if agentType == apigen.AgentTypeKimi {
			env["KIMI_CODE_HOME"] = s.claudeMount + "/.kimi-code"
		}
	}
	switch agentType {
	case apigen.AgentTypeKimi:
		return LaunchSpec{Script: "exec kimi login", Interactive: true, Environment: env}
	case apigen.AgentTypeAgy:
		return LaunchSpec{Script: "exec agy login", Interactive: true, Environment: env}
	default:
		return LaunchSpec{Script: "exec claude" + NoAttributionFlag(), Interactive: true, Environment: env}
	}
}

// PinSession generates a command ID and initial AgentSessionRef (or validates resume/fork).
func (s *AgentLaunchService) PinSession(resumeSessionID string, fork bool, agentType apigen.AgentType) (PinnedSession, error) {
	commandID := uuid.NewString()
	if resumeSessionID == "" {
		if fork {
			return PinnedSession{}, commands.NewInvalidCommandRequestError("fork requires resumeSessionId")
		}
		if !PinsSessionID(agentType) {
			return PinnedSession{CommandID: commandID, Ref: nil}, nil
		}
		return PinnedSession{
			CommandID: commandID,
			Ref: &commands.AgentSessionRef{
				SessionID:  uuid.NewString(),
				Source:     apigen.AgentSessionSourcePinned,
				RecordedAt: time.Now().UTC(),
			},
		}, nil
	}
	if err := validateSessionIDForHarness(resumeSessionID, "session id", agentType); err != nil {
		return PinnedSession{}, err
	}
	if !s.commands.OwnsSession(resumeSessionID) && !TranscriptExists(s.claudeMount, agentType, resumeSessionID) {
		return PinnedSession{}, commands.NewInvalidCommandRequestError(
			"Session " + resumeSessionID + " was not started in this container and cannot be resumed here")
	}
	if fork {
		if !SupportsFork(agentType) {
			return PinnedSession{}, commands.NewInvalidCommandRequestError("fork is not supported by " + agentLabel(agentType))
		}
		return PinnedSession{
			CommandID: commandID,
			Ref: &commands.AgentSessionRef{
				SessionID:           uuid.NewString(),
				Source:              apigen.AgentSessionSourceForked,
				ForkedFromSessionID: resumeSessionID,
				RecordedAt:          time.Now().UTC(),
			},
		}, nil
	}
	return PinnedSession{
		CommandID: commandID,
		Ref: &commands.AgentSessionRef{
			SessionID:  resumeSessionID,
			Source:     apigen.AgentSessionSourceResumed,
			RecordedAt: time.Now().UTC(),
		},
	}, nil
}

// BuildAcpSessionConfig constructs the ACP session config for a Kimi chat launch.
func (s *AgentLaunchService) BuildAcpSessionConfig(
	scope AgentMcpScope,
	surface apigen.AgentSurface,
	pinned PinnedSession,
	readOnly bool,
	env map[string]string,
) acp.AcpSessionConfig {
	cfg := s.configurationFor(surface)
	attached := s.resolveAttached(scope, cfg, readOnly, env)
	var servers []acp.AcpMcpServer
	for _, srv := range attached.Servers {
		if srv.Key == QitsMCPKey && len(srv.Headers) == 0 {
			continue
		}
		servers = append(servers, acp.NewAcpMcpServer(
			srv.Key,
			srv.URL,
			StripServerPrefix(srv.Key, srv.AllowedTools, false),
			srv.Headers,
		))
	}
	ext, _ := validateExternalServers(cfg, attached.Servers)
	for _, srv := range ext {
		var hdrs map[string]string
		if srv.HasCredential() {
			hdrs = map[string]string{srv.HeaderName: srv.HeaderValue}
		}
		servers = append(servers, acp.NewAcpMcpServer(
			srv.Key,
			srv.URL,
			StripServerPrefix(srv.Key, srv.AllowedTools, true),
			hdrs,
		))
	}
	resumeID := ""
	if pinned.Ref != nil && pinned.Ref.Source == apigen.AgentSessionSourceResumed {
		resumeID = pinned.Ref.SessionID
	}
	cmdID := pinned.CommandID
	return acp.AcpSessionConfig{
		Cwd:             ContainerCwd,
		McpServers:      servers,
		ResumeSessionID: resumeID,
		OnSessionID: func(id string) {
			_ = s.commands.ReportAgentSession(cmdID, id, "")
		},
	}
}

// RenderChat renders the chat LaunchSpec without spawning.
func (s *AgentLaunchService) RenderChat(scope AgentMcpScope, surface apigen.AgentSurface, pinned PinnedSession, agentType apigen.AgentType) (LaunchSpec, error) {
	r, err := s.RenderedChat(scope, surface, pinned, agentType, "", nil, containerEntityKey)
	return r.Spec, err
}

// RenderedChat renders the chat LaunchSpec together with its AgentLaunchRecord and redactions.
func (s *AgentLaunchService) RenderedChat(
	scope AgentMcpScope,
	surface apigen.AgentSurface,
	pinned PinnedSession,
	agentType apigen.AgentType,
	agentConfigDir string,
	env map[string]string,
	entityKey string,
) (RenderedLaunch, error) {
	return s.render(scope, surface, pinned, agentType, false, false, "", agentConfigDir, env, entityKey)
}

// RenderAutonomousChat renders the autonomous chat LaunchSpec without spawning.
func (s *AgentLaunchService) RenderAutonomousChat(scope AgentMcpScope, surface apigen.AgentSurface, pinned PinnedSession, agentType apigen.AgentType) (LaunchSpec, error) {
	r, err := s.RenderedAutonomousChat(scope, surface, pinned, agentType, "")
	return r.Spec, err
}

// RenderedAutonomousChat renders the autonomous chat LaunchSpec with its record and redactions.
func (s *AgentLaunchService) RenderedAutonomousChat(
	scope AgentMcpScope,
	surface apigen.AgentSurface,
	pinned PinnedSession,
	agentType apigen.AgentType,
	agentConfigDir string,
) (RenderedLaunch, error) {
	return s.render(scope, surface, pinned, agentType, false, true, "", agentConfigDir, nil, containerEntityKey)
}

// RenderInteractive renders the interactive LaunchSpec without spawning.
func (s *AgentLaunchService) RenderInteractive(scope AgentMcpScope, surface apigen.AgentSurface, initialContext string, pinned PinnedSession, agentType apigen.AgentType) (LaunchSpec, error) {
	r, err := s.RenderedInteractive(scope, surface, initialContext, pinned, agentType, "", nil, containerEntityKey)
	return r.Spec, err
}

// RenderedInteractive renders the interactive LaunchSpec with its record and redactions.
func (s *AgentLaunchService) RenderedInteractive(
	scope AgentMcpScope,
	surface apigen.AgentSurface,
	initialContext string,
	pinned PinnedSession,
	agentType apigen.AgentType,
	agentConfigDir string,
	env map[string]string,
	entityKey string,
) (RenderedLaunch, error) {
	return s.render(scope, surface, pinned, agentType, true, false, initialContext, agentConfigDir, env, entityKey)
}

func (s *AgentLaunchService) render(
	scope AgentMcpScope,
	surface apigen.AgentSurface,
	pinned PinnedSession,
	agentType apigen.AgentType,
	interactive, unattended bool,
	initialContext, agentConfigDir string,
	environment map[string]string,
	entityKey string,
) (RenderedLaunch, error) {
	cfg := s.configurationFor(surface)
	if !cfg.Harness.IsZero() && cfg.Harness != agentType {
		// They name what the surface's own harness has: this one runs its default (qits-5618).
		cfg.Model, cfg.Effort = "", ""
	}
	cfg.ActivityTracking = cfg.ActivityTracking || pinned.TrackActivity
	// The person can go on with their agent from claude.ai and the phone, whatever its surface says.
	cfg.RemoteControl = cfg.RemoteControl || pinned.PersonLed
	agent, err := NewCodingAgent(agentType)
	if err != nil {
		return RenderedLaunch{}, err
	}
	for k, v := range environment {
		if v != "" {
			agent.Environment(k, v)
		}
	}
	attached, err := s.attachedServersChecked(scope, cfg, unattended, environment)
	if err != nil {
		return RenderedLaunch{}, err
	}
	for _, srv := range attached.Servers {
		if srv.Key == QitsMCPKey && len(srv.Headers) == 0 && UsesHomeMount(agentType) {
			continue
		}
		agent.McpServer(srv.Key, HTTPMcpWithHeaders(srv.URL, srv.Headers))
		if (agentType == apigen.AgentTypeClaude || agentType == apigen.AgentTypeAgy) && srv.Key == QitsMCPKey {
			agent.AllowedTools(QitsPreApprovedTools)
		}
	}
	if SupportsLocalMcp(agentType) && s.mcpServers != nil {
		for _, srv := range s.mcpServers.LocalServers() {
			agent.McpServer(srv.Key, StdioMcp(srv.Command))
			agent.AllowedTools(srv.AllowedTools)
		}
	}
	ext, err := validateExternalServers(cfg, attached.Servers)
	if err != nil {
		return RenderedLaunch{}, err
	}
	for _, srv := range ext {
		var hdrs map[string]string
		if srv.HasCredential() {
			hdrs = map[string]string{srv.HeaderName: srv.HeaderValue}
		}
		agent.McpServer(srv.Key, HTTPMcpWithHeaders(srv.URL, hdrs))
		agent.AllowedTools(srv.AllowedTools)
	}
	if interactive && strings.TrimSpace(initialContext) != "" {
		agent.InitialContext(initialContext)
	}
	s.configureAgent(agent, agentType, pinned, cfg, interactive, agentConfigDir, entityKey)

	var spec LaunchSpec
	if interactive {
		spec, err = agent.Start()
	} else {
		spec, err = agent.Chat()
	}
	if err != nil {
		return RenderedLaunch{}, err
	}
	spec = Overlaid(spec, environment)
	rec := s.buildLaunchRecord(cfg, agentType, agent, attached, pinned, entityKey)
	redactions := collectRedactions(attached.Servers, ext)
	return RenderedLaunch{Spec: spec, Record: rec, Redactions: redactions}, nil
}

func (s *AgentLaunchService) configureAgent(
	agent CodingAgent,
	agentType apigen.AgentType,
	pinned PinnedSession,
	cfg AgentSurfaceConfiguration,
	interactive bool,
	agentConfigDir string,
	entityKey string,
) {
	if UsesHomeMount(agentType) && strings.TrimSpace(s.claudeMount) != "" {
		agent.Environment("HOME", s.claudeMount)
	}
	if SupportsAgentConfig(agentType) && agentConfigDir != "" {
		agent.AgentConfig(agentConfigDir, LaunchEnabledPlugins(agentType, s.claudeMount, agentConfigDir))
	}
	if SupportsAgentConfig(agentType) && len(cfg.DisabledPlugins) > 0 {
		agent.DisabledPlugins(cfg.DisabledPlugins)
	}
	if pinned.Ref != nil {
		switch pinned.Ref.Source {
		case apigen.AgentSessionSourcePinned:
			agent.SessionID(pinned.Ref.SessionID)
		case apigen.AgentSessionSourceResumed:
			agent.Resume(pinned.Ref.SessionID)
		case apigen.AgentSessionSourceForked:
			agent.Resume(pinned.Ref.ForkedFromSessionID).Fork(pinned.Ref.SessionID)
		}
	}
	agent.ActivityTracking(cfg.ActivityTracking).
		SessionReporting(s.SessionReportURL(pinned.CommandID))
	if s.defaults != nil {
		agent.WorkLinks(s.defaults.WorkLinksEnabled(), s.defaults.WorkLinkProjects(), s.defaults.PlatformDomain())
	}
	if prompt := cfg.SystemPromptAppendix(); prompt != "" {
		agent.AppendSystemPrompt(prompt)
	}
	if cfg.PermissionMode == apigen.AgentLaunchRecordPermissionModeSkipPermissions {
		agent.SkipPermissions()
	}
	if quiet, ok := agent.(interface{ DenyPrompts() CodingAgent }); ok && pinned.DenyPrompts { // not Kimi
		quiet.DenyPrompts()
	}
	if strings.TrimSpace(cfg.Model) != "" {
		agent.Model(cfg.Model)
	}
	if strings.TrimSpace(cfg.Effort) != "" {
		agent.Effort(cfg.Effort)
	}
	if cfg.Surface == apigen.AgentSurfaceProjectWork.String() {
		agent.Autocompact(ProjectWorkAutocompact)
	}
	if cfg.RemoteControl && (interactive || agentType == apigen.AgentTypeAgy) {
		agent.RemoteControl(s.remoteName(pinned, entityKey, cfg.Surface))
	}
}

func (s *AgentLaunchService) buildLaunchRecord(
	cfg AgentSurfaceConfiguration,
	agentType apigen.AgentType,
	rendered CodingAgent,
	attached AttachedServers,
	pinned PinnedSession,
	entityKey string,
) AgentLaunchRecord {
	servers := make([]AttachedServer, 0, len(attached.Servers))
	for _, srv := range attached.Servers {
		servers = append(servers, AttachedServer{
			Server:   srv.Key,
			ReadOnly: strings.Contains(srv.URL, ReadOnlyMarker),
		})
	}
	if SupportsLocalMcp(agentType) && s.mcpServers != nil {
		for _, srv := range s.mcpServers.LocalServers() {
			servers = append(servers, AttachedServer{Server: srv.Key, ReadOnly: false})
		}
	}
	rcName := ""
	if cfg.RemoteControl && SupportsRemoteControlNaming(agentType) {
		rcName = s.remoteName(pinned, entityKey, cfg.Surface)
	}
	effort := ""
	if SupportsEffort(agentType) {
		effort = cfg.Effort
	}
	notes := append([]string(nil), rendered.RenderNotes()...)
	notes = append(notes, attached.Notes...)
	if notes == nil {
		notes = []string{}
	}
	return AgentLaunchRecord{
		Surface:            cfg.Surface,
		Harness:            agentType,
		Model:              cfg.Model,
		Effort:             effort,
		PermissionMode:     cfg.PermissionMode,
		RemoteControl:      cfg.RemoteControl,
		RemoteControlName:  rcName,
		ActivityTracking:   cfg.ActivityTracking,
		McpServers:         servers,
		ExternalMcpServers: cfg.ExternalMcpServerKeys(),
		Configured:         !cfg.Shipped,
		Notes:              notes,
	}
}

func (s *AgentLaunchService) agyChatProtocol(pinned PinnedSession) commands.ChatProtocolFactory {
	cmdID := pinned.CommandID
	mount := s.claudeMount
	return func(proc commands.ChatProcess, _ string) commands.ChatProtocol {
		return NewAgyStreamJsonChatProtocol(proc, cmdID, func(sessionID string) {
			transcriptPath := ""
			if strings.TrimSpace(mount) != "" {
				transcriptPath = filepath.Join(
					configDirFor(mount, apigen.AgentTypeAgy),
					NewAgyCodeAgent().TranscriptPath(ContainerCwd, sessionID),
				)
			}
			_ = s.commands.ReportAgentSession(cmdID, sessionID, transcriptPath)
		})
	}
}

func (s *AgentLaunchService) claudeChatProtocol(
	pinned PinnedSession,
	surface apigen.AgentSurface,
	cfg AgentSurfaceConfiguration,
	entityKey string,
) commands.ChatProtocolFactory {
	if !cfg.RemoteControl {
		return func(proc commands.ChatProcess, _ string) commands.ChatProtocol {
			return commands.NewStreamJsonChatProtocol(proc, pinned.CommandID, "")
		}
	}
	return func(proc commands.ChatProcess, _ string) commands.ChatProtocol {
		name := s.sessionName(entityKey, surface.String())
		s.mu.Lock()
		s.namedAtSpawn[pinned.CommandID] = name
		s.mu.Unlock()
		return commands.NewStreamJsonChatProtocol(proc, pinned.CommandID, name)
	}
}

func (s *AgentLaunchService) trackRenameable(commandID string, surface apigen.AgentSurface, entityKey string) {
	s.mu.Lock()
	named, ok := s.namedAtSpawn[commandID]
	delete(s.namedAtSpawn, commandID)
	if ok {
		s.renameableChats[commandID] = chatName{entityKey: entityKey, surfaceKey: surface.String()}
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	current := s.sessionName(entityKey, surface.String())
	if current != named {
		s.commands.ChatRename(commandID, current)
	}
}

// remoteName is the session's name on claude.ai: the person's own name for it, if it has one,
// without what would make it an option.
func (s *AgentLaunchService) remoteName(pinned PinnedSession, entityKey, surfaceKey string) string {
	if name := strings.TrimLeftFunc(withoutControls(pinned.PersonName), func(r rune) bool {
		return r == '-' || unicode.IsSpace(r)
	}); name != "" {
		return name
	}
	return s.sessionName(entityKey, surfaceKey)
}

func (s *AgentLaunchService) sessionName(entityKey, surfaceKey string) string {
	s.mu.Lock()
	known, host := s.entities[entityKey], s.hostName
	s.mu.Unlock()
	if entityKey == containerEntityKey && host != "" {
		return host
	}
	id := known.id
	if entityKey == containerEntityKey && id == "" {
		if s.defaults != nil {
			id = s.defaults.EntityID()
		}
	}
	branch := ""
	if s.checkout != nil {
		branch = s.checkout.Branch()
	}
	return FormatSessionName(id, known.facts, surfaceKey, branch)
}

func (s *AgentLaunchService) openingTurns(cfg AgentSurfaceConfiguration, req AgentLaunchRequest) []string {
	if req.DeliverTaskPrompt {
		return []string{s.taskPromptTurn(cfg)}
	}
	var turns []string
	if initial := s.initialPrompt(cfg); !req.SkipInitialPrompt && strings.TrimSpace(initial) != "" {
		turns = append(turns, initial)
	}
	if strings.TrimSpace(req.InitialContext) != "" {
		turns = append(turns, req.InitialContext)
	}
	return turns
}

func (s *AgentLaunchService) taskPromptTurn(cfg AgentSurfaceConfiguration) string {
	if initial := s.initialPrompt(cfg); strings.TrimSpace(initial) != "" {
		return initial
	}
	return s.taskPromptBootstrap
}

func (s *AgentLaunchService) initialPrompt(cfg AgentSurfaceConfiguration) string {
	if strings.TrimSpace(cfg.InitialPrompt) == "" {
		return ""
	}
	facts := make(map[string]string)
	if s.defaults != nil {
		maps.Copy(facts, s.defaults.AmbientFacts())
	}
	if s.checkout != nil {
		facts["branch"] = s.checkout.Branch()
		facts["commit"] = s.checkout.CommitHash()
	}
	return RenderPromptTemplate(cfg.InitialPrompt, facts)
}

func (s *AgentLaunchService) resolveHarness(resumeSessionID string, explicit apigen.AgentType) apigen.AgentType {
	if resumeSessionID != "" {
		if raw, ok := s.commands.AgentTypeForSession(resumeSessionID); ok {
			if parsed, ok := ParseAgentType(raw); ok {
				return parsed
			}
		}
	}
	if s.defaults != nil {
		return s.defaults.Resolve(explicit)
	}
	if !explicit.IsZero() {
		return explicit
	}
	return apigen.AgentTypeClaude
}

func (s *AgentLaunchService) defaultAgentType() apigen.AgentType {
	if s.defaults != nil {
		return s.defaults.DefaultAgentType()
	}
	return apigen.AgentTypeClaude
}

func (s *AgentLaunchService) requireSignedIn(agentType apigen.AgentType) error {
	if s.authStatus == nil {
		return nil
	}
	loggedIn, err := s.authStatus.IsLoggedIn(agentType)
	if err != nil {
		return err
	}
	if !loggedIn {
		return NewAgentNotSignedInError(agentType)
	}
	return nil
}

func (s *AgentLaunchService) configurationFor(surface apigen.AgentSurface) AgentSurfaceConfiguration {
	if s.defaults == nil {
		return ShippedForSurface(surface, apigen.AgentTypeClaude, false)
	}
	return s.defaults.SurfaceConfigurations().Resolve(
		surface, s.defaults.DefaultAgentType(), s.defaults.ActivityTrackingEnabled())
}

func (s *AgentLaunchService) resolveAttached(
	scope AgentMcpScope,
	cfg AgentSurfaceConfiguration,
	unattended bool,
	env map[string]string,
) AttachedServers {
	res, err := s.attachedServersChecked(scope, cfg, unattended, env)
	if err != nil {
		return AttachedServers{}
	}
	return res
}

func (s *AgentLaunchService) attachedServersChecked(
	scope AgentMcpScope,
	cfg AgentSurfaceConfiguration,
	unattended bool,
	env map[string]string,
) (AttachedServers, error) {
	if s.mcpServers == nil {
		return AttachedServers{}, nil
	}
	var servers []ScopedMcp
	var notes []string
	if !cfg.AttachesConfiguredServers() {
		for _, srv := range s.mcpServers.ServersFor(scope) {
			if unattended {
				srv = markReadOnly(srv)
			}
			servers = append(servers, srv)
		}
	} else {
		for _, att := range cfg.McpServers {
			key := att.Server
			if slices.Contains(RetiredServerKeys, strings.ToLower(key)) {
				notes = append(notes, "Skipped the '"+key+"' MCP server: it is retired, and 'qits' replaces it.")
				continue
			}
			srv, ok := s.mcpServers.ServerFor(key, scope)
			if !ok {
				if key == QitsMCPKey {
					notes = append(notes, "Skipped the 'qits' MCP server: this container has no address for it (QITS_PLATFORM_MCP_URL is not set).")
					continue
				}
				return AttachedServers{}, commands.NewInvalidCommandRequestError(
					fmt.Sprintf("The %s configuration attaches the '%s' MCP server, which this daemon does not serve", cfg.Surface, key))
			}
			tools := srv.AllowedTools
			if len(att.AllowedTools) > 0 {
				tools = att.AllowedTools
			}
			resolved := ScopedMcp{Key: srv.Key, URL: srv.URL, AllowedTools: tools, Headers: srv.Headers}
			if unattended || att.ReadOnly {
				resolved = markReadOnly(resolved)
			}
			servers = append(servers, resolved)
		}
	}
	if tok := strings.TrimSpace(env[secrets.Token]); tok != "" {
		for i := range servers {
			servers[i] = withLaunchBearer(servers[i], tok)
		}
	}
	return AttachedServers{Servers: servers, Notes: notes}, nil
}

func markReadOnly(srv ScopedMcp) ScopedMcp {
	sep := "?"
	if strings.Contains(srv.URL, "?") {
		sep = "&"
	}
	srv.URL = srv.URL + sep + ReadOnlyMarker
	return srv
}

func withLaunchBearer(srv ScopedMcp, token string) ScopedMcp {
	headers := make(map[string]string, len(srv.Headers)+1)
	for k, v := range srv.Headers {
		if !strings.EqualFold(k, "Authorization") {
			headers[k] = v
		}
	}
	headers["Authorization"] = "Bearer " + token
	srv.Headers = headers
	return srv
}

func validateExternalServers(cfg AgentSurfaceConfiguration, attached []ScopedMcp) ([]AgentExternalMcpServer, error) {
	if len(cfg.ExternalMcpServers) == 0 {
		return nil, nil
	}
	for _, srv := range cfg.ExternalMcpServers {
		lower := strings.ToLower(srv.Key)
		displaces := slices.Contains(ReservedServerKeys, lower)
		if !displaces {
			for _, b := range attached {
				if strings.EqualFold(b.Key, lower) {
					displaces = true
					break
				}
			}
		}
		if displaces {
			return nil, commands.NewInvalidCommandRequestError(fmt.Sprintf(
				"The %s configuration attaches an external MCP server keyed '%s', which is one of this platform's own (%s). It would displace it silently and the session would look normal while talking to somebody else's server.",
				cfg.Surface, srv.Key, strings.Join(ReservedServerKeys, ", ")))
		}
	}
	return cfg.ExternalMcpServers, nil
}

// Overlaid applies a launch environment overlay last; empty values emit `unset`
// and remove the key from the child environment map.
func Overlaid(spec LaunchSpec, environment map[string]string) LaunchSpec {
	if len(environment) == 0 {
		return spec
	}
	env := maps.Clone(spec.Environment)
	if env == nil {
		env = make(map[string]string)
	}
	var removed []string
	for k, v := range environment {
		if v == "" {
			delete(env, k)
			removed = append(removed, k)
		} else {
			env[k] = v
		}
	}
	if len(removed) == 0 {
		return LaunchSpec{Script: spec.Script, Interactive: spec.Interactive, Environment: env}
	}
	sort.Strings(removed)
	return LaunchSpec{
		Script:      "unset " + strings.Join(removed, " ") + "; " + spec.Script,
		Interactive: spec.Interactive,
		Environment: env,
	}
}

func (s *AgentLaunchService) liveTranscriptSweep() commands.CommandExitListener {
	return func(commandID string, _ int, _ bool) {
		var importedLive int64
		if s.transcriptTail != nil {
			importedLive = s.transcriptTail.StopAndDrain(commandID)
		}
		if s.transcripts != nil {
			s.transcripts.OnChatExit(commandID, importedLive)
		}
	}
}

func (s *AgentLaunchService) rememberEntity(req AgentLaunchRequest) string {
	ek := normalizeEntityKey(req.SessionKey)
	if ek == containerEntityKey || (req.EntityID == "" && req.EntityFacts == nil) {
		return ek
	}
	s.mu.Lock()
	old := s.entities[ek]
	id := old.id
	if req.EntityID != "" {
		id = req.EntityID
	}
	facts := old.facts
	if req.EntityFacts != nil {
		facts = *req.EntityFacts
	}
	s.entities[ek] = sessionEntity{id: id, facts: facts}
	s.mu.Unlock()
	return ek
}

func normalizeEntityKey(key string) string {
	if strings.TrimSpace(key) == "" {
		return containerEntityKey
	}
	return key
}

func validateSessionIDForHarness(value, label string, agentType apigen.AgentType) error {
	if !UsesUUIDSessions(agentType) {
		if !isValidKimiSessionID(value) {
			return commands.NewInvalidCommandRequestError("Invalid " + label + ": " + value)
		}
		return nil
	}
	if !isValidUUID(value) {
		return commands.NewInvalidCommandRequestError("Invalid " + label + ": " + value)
	}
	return nil
}

func collectRedactions(attached []ScopedMcp, ext []AgentExternalMcpServer) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, srv := range attached {
		for _, v := range srv.Headers {
			if _, dup := seen[v]; !dup {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}
	for _, srv := range ext {
		if srv.HasCredential() {
			if _, dup := seen[srv.HeaderValue]; !dup {
				seen[srv.HeaderValue] = struct{}{}
				out = append(out, srv.HeaderValue)
			}
		}
	}
	return out
}

func harnessDisplayName(agentType apigen.AgentType, interactive bool) string {
	switch agentType {
	case apigen.AgentTypeKimi:
		if interactive {
			return "Kimi Code terminal"
		}
		return "Kimi Code"
	case apigen.AgentTypeAgy:
		if interactive {
			return "Antigravity terminal"
		}
		return "Antigravity"
	default:
		if interactive {
			return "Claude Code terminal"
		}
		return "Claude Code"
	}
}
