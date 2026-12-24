package projectmode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

// --- Daemon secret overlay & wrappers (DaemonSecrets.java) ---

// ScrubSecretOverlay sets every daemon secret key to "" and then applies overrides.
// In internal/codingagents.Overlaid, "" unsets the variable in the launch script.
func ScrubSecretOverlay(base, overrides map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overrides)+len(secrets.DefaultKeys()))
	maps.Copy(out, base)
	for _, k := range secrets.DefaultKeys() {
		out[k] = ""
	}
	maps.Copy(out, overrides)
	return out
}

// CredentialOverlay builds the QITS_TOKEN/QITS_TOKEN_SUBJECT overlay for a session.
// Blank token or subject explicitly maps to "" so any inherited value is unset.
func CredentialOverlay(token, subject string) map[string]string {
	out := map[string]string{
		secrets.Token:        "",
		secrets.TokenSubject: "",
	}
	if t := strings.TrimSpace(token); t != "" {
		out[secrets.Token] = t
	}
	if s := strings.TrimSpace(subject); s != "" {
		out[secrets.TokenSubject] = s
	}
	return out
}

// ScrubProcessRunner wraps runner so every subprocess sees daemon secrets scrubbed.
func ScrubProcessRunner(runner codingagents.ProcessRunner) codingagents.ProcessRunner {
	if runner == nil {
		return nil
	}
	return scrubbingProcessRunner{inner: runner}
}

type scrubbingProcessRunner struct {
	inner codingagents.ProcessRunner
}

func (r scrubbingProcessRunner) Exec(command []string, cwd string, env map[string]string, timeout time.Duration) (codingagents.ProcessResult, error) {
	return r.inner.Exec(command, cwd, ScrubSecretOverlay(env, nil), timeout)
}

// ScrubAgentCommands wraps inner so every agent/chat launch scrubs daemon secrets unless explicitly overlaid.
func ScrubAgentCommands(inner codingagents.AgentCommands) codingagents.AgentCommands {
	if inner == nil {
		return nil
	}
	return scrubbingAgentCommands{inner: inner}
}

type scrubbingAgentCommands struct {
	inner codingagents.AgentCommands
}

func (c scrubbingAgentCommands) LaunchAgent(
	name, script string,
	interactive bool,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	return c.inner.LaunchAgent(name, script, interactive, ScrubSecretOverlay(nil, environment), commandID, agentSession, onExit, agent)
}

func (c scrubbingAgentCommands) LaunchChat(
	name, script string,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	protocolFactory commands.ChatProtocolFactory,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	return c.inner.LaunchChat(name, script, ScrubSecretOverlay(nil, environment), commandID, agentSession, onExit, protocolFactory, agent)
}

func (c scrubbingAgentCommands) ChatSend(commandID, text string) bool {
	return c.inner.ChatSend(commandID, text)
}

func (c scrubbingAgentCommands) ChatRename(commandID, name string) bool {
	return c.inner.ChatRename(commandID, name)
}

func (c scrubbingAgentCommands) SendKeystrokes(commandID, text string) commands.GuardedInput {
	return c.inner.SendKeystrokes(commandID, text)
}

func (c scrubbingAgentCommands) HasDraft(commandID string) bool {
	return c.inner.HasDraft(commandID)
}

func (c scrubbingAgentCommands) SendKeystrokesUnlessDraft(commandID, text string) commands.GuardedInput {
	return c.inner.SendKeystrokesUnlessDraft(commandID, text)
}

func (c scrubbingAgentCommands) ReportAgentSession(commandID, sessionID, transcriptPath string) error {
	return c.inner.ReportAgentSession(commandID, sessionID, transcriptPath)
}

func (c scrubbingAgentCommands) OwnsSession(sessionID string) bool {
	return c.inner.OwnsSession(sessionID)
}

func (c scrubbingAgentCommands) AgentTypeForSession(sessionID string) (string, bool) {
	return c.inner.AgentTypeForSession(sessionID)
}

// ScrubActionResolver wraps inner so declared actions run with daemon secrets scrubbed.
func ScrubActionResolver(inner commands.ActionResolver) commands.ActionResolver {
	if inner == nil {
		return nil
	}
	return scrubbingActionResolver{inner: inner}
}

type scrubbingActionResolver struct {
	inner commands.ActionResolver
}

func (r scrubbingActionResolver) Resolve(actionID string) (commands.ResolvedAction, bool) {
	action, ok := r.inner.Resolve(actionID)
	if !ok {
		return commands.ResolvedAction{}, false
	}
	action.Environment = ScrubSecretOverlay(nil, action.Environment)
	return action, true
}

func (r scrubbingActionResolver) Actions() []commands.ResolvedAction {
	return r.inner.Actions()
}

// --- SessionCredentialStore (SessionCredentialStore.java) ---

// LegacySessionCredentialsMessage is logged once when no sessionCredentials frame arrives.
const LegacySessionCredentialsMessage = "No sessionCredentials frame from qits: sessions run as before capability 2 (the container's own token; the front desk on the delivery token while delivering)."

// AwaitingSessionCredentialsError indicates the grace window is open and no frame arrived yet.
type AwaitingSessionCredentialsError struct {
	Key string
}

func (e *AwaitingSessionCredentialsError) Error() string {
	return "Waiting for session credentials from qits; retry in a few seconds."
}

// MissingSessionCredentialError indicates per-session mode has no credential for Key.
type MissingSessionCredentialError struct {
	Key string
}

func (e *MissingSessionCredentialError) Error() string {
	return "No session credential for '" + e.Key + "': qits has not issued one to this desk, so the session is not launched."
}

// SessionCredentialStore holds per-key session tokens received over the control socket
// strictly in memory. Token values are never logged.
type SessionCredentialStore struct {
	ownToken   func() string
	ownSubject func() string
	clock      func() int64
	logger     *slog.Logger

	mu            sync.RWMutex
	grace         time.Duration
	windowEndsAt  int64 // math.MinInt64-like sentinel via hasWindow
	hasWindow     bool
	connectedOnce bool
	perSession    bool
	legacyLogged  bool
	byKey         map[string]Credential
}

// NewSessionCredentialStore constructs a SessionCredentialStore.
func NewSessionCredentialStore(ownToken, ownSubject func() string, clock func() int64) *SessionCredentialStore {
	if ownToken == nil {
		ownToken = func() string { return "" }
	}
	if ownSubject == nil {
		ownSubject = func() string { return "" }
	}
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &SessionCredentialStore{
		ownToken:   ownToken,
		ownSubject: ownSubject,
		clock:      clock,
		logger:     slog.Default(),
		byKey:      map[string]Credential{},
	}
}

// OpenWindow opens the grace window from daemon start and remembers grace for ConnectionOpened.
func (s *SessionCredentialStore) OpenWindow(grace time.Duration) {
	if grace < 0 {
		grace = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grace = grace
	s.windowEndsAt = s.clock() + grace.Milliseconds()
	s.hasWindow = true
}

// ConnectionOpened restarts the grace window on the first successful control connection only.
func (s *SessionCredentialStore) ConnectionOpened() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connectedOnce || s.perSession {
		return
	}
	s.connectedOnce = true
	if s.hasWindow {
		s.windowEndsAt = s.clock() + s.grace.Milliseconds()
	}
}

// Awaiting reports whether launches should wait for qits' first sessionCredentials frame.
func (s *SessionCredentialStore) Awaiting() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.perSession && s.hasWindow && s.clock() < s.windowEndsAt
}

// Replace replaces the entire credential map and switches to per-session mode permanently.
func (s *SessionCredentialStore) Replace(frame SessionCredentials) {
	next := make(map[string]Credential, len(frame.Credentials))
	for _, c := range frame.Credentials {
		if strings.TrimSpace(c.Token) == "" {
			s.logger.Warn("sessionCredentials named key with empty token; ignored", "reason", daemonlog.NoCredential, "key", c.Key)
			continue
		}
		next[c.Key] = c
	}

	s.mu.Lock()
	first := !s.perSession
	s.perSession = true
	s.byKey = next
	s.mu.Unlock()

	s.logger.Info("session credentials replaced", "first", first,
		"count", len(next), "keys", slices.Sorted(maps.Keys(next)))
}

// PerSessionMode reports whether at least one sessionCredentials frame has arrived.
func (s *SessionCredentialStore) PerSessionMode() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.perSession
}

// Find returns the credential for key, if present.
func (s *SessionCredentialStore) Find(key string) (Credential, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.byKey[key]
	return c, ok
}

// PerSessionOverlayFor returns key's credential overlay in per-session mode only (never legacy).
func (s *SessionCredentialStore) PerSessionOverlayFor(key string) (map[string]string, error) {
	s.mu.RLock()
	awaiting := !s.perSession && s.hasWindow && s.clock() < s.windowEndsAt
	perSession := s.perSession
	cred, ok := s.byKey[key]
	s.mu.RUnlock()

	if awaiting {
		return nil, &AwaitingSessionCredentialsError{Key: key}
	}
	if !perSession || !ok {
		return nil, &MissingSessionCredentialError{Key: key}
	}
	return CredentialOverlay(cred.Token, cred.Subject), nil
}

// OverlayFor returns key's credential overlay in per-session mode, or legacy substitute / own token.
func (s *SessionCredentialStore) OverlayFor(key string, legacy func() (map[string]string, bool)) (map[string]string, error) {
	s.mu.Lock()
	if !s.perSession && s.hasWindow && s.clock() < s.windowEndsAt {
		s.mu.Unlock()
		return nil, &AwaitingSessionCredentialsError{Key: key}
	}
	if !s.perSession {
		logLegacy := !s.legacyLogged
		s.legacyLogged = true
		s.mu.Unlock()
		if logLegacy {
			s.logger.Info(LegacySessionCredentialsMessage)
		}
		if legacy != nil {
			if sub, ok := legacy(); ok {
				return sub, nil
			}
		}
		return CredentialOverlay(s.ownToken(), s.ownSubject()), nil
	}
	cred, ok := s.byKey[key]
	s.mu.Unlock()
	if !ok {
		return nil, &MissingSessionCredentialError{Key: key}
	}
	return CredentialOverlay(cred.Token, cred.Subject), nil
}

// --- SessionLadder & SessionKeeper (SessionLadder.java, SessionKeeper.java) ---

// SessionTiming configures a ladder's retry, reset, and poll intervals.
type SessionTiming struct {
	InitialBackoff   time.Duration
	MaxBackoff       time.Duration
	ResetAfter       time.Duration
	NotSignedInRetry time.Duration
	Poll             time.Duration
}

// DefaultSessionTiming matches qits-projects-daemon SessionKeeper.Timing.DEFAULT.
var DefaultSessionTiming = SessionTiming{
	InitialBackoff:   5 * time.Second,
	MaxBackoff:       300 * time.Second,
	ResetAfter:       600 * time.Second,
	NotSignedInRetry: 300 * time.Second,
	Poll:             2 * time.Second,
}

func (t SessionTiming) withDefaults() SessionTiming {
	if t.InitialBackoff <= 0 {
		t.InitialBackoff = DefaultSessionTiming.InitialBackoff
	}
	if t.MaxBackoff <= 0 {
		t.MaxBackoff = DefaultSessionTiming.MaxBackoff
	}
	if t.ResetAfter <= 0 {
		t.ResetAfter = DefaultSessionTiming.ResetAfter
	}
	if t.NotSignedInRetry <= 0 {
		t.NotSignedInRetry = DefaultSessionTiming.NotSignedInRetry
	}
	if t.Poll <= 0 {
		t.Poll = DefaultSessionTiming.Poll
	}
	return t
}

// KeeperDesk is the seam SessionLadder/SessionKeeper need from the agent surface.
type KeeperDesk interface {
	RefreshCredentials()
	Launch(req codingagents.AgentLaunchRequest) (commands.Command, error)
	Find(commandID string) (commands.Command, bool)
	TranscriptExists(cmd *commands.Command, sessionID string) bool
	Terminate(commandID string) bool
	SetEntity(key, qualifiedID string, facts codingagents.EntityFacts)
	ForgetEntity(key string)
}

type productionKeeperDesk struct {
	launch      *codingagents.AgentLaunchService
	store       *commands.CommandStore
	registry    *commands.CommandRegistry
	claudeMount string
	preflight   *ClaudeTokenPreflight
}

// NewProductionKeeperDesk constructs the production KeeperDesk over launch/store/registry/preflight.
func NewProductionKeeperDesk(
	launch *codingagents.AgentLaunchService,
	store *commands.CommandStore,
	registry *commands.CommandRegistry,
	claudeMount string,
	preflight *ClaudeTokenPreflight,
) KeeperDesk {
	return &productionKeeperDesk{
		launch:      launch,
		store:       store,
		registry:    registry,
		claudeMount: claudeMount,
		preflight:   preflight,
	}
}

func (d *productionKeeperDesk) RefreshCredentials() {
	if d.preflight != nil {
		d.preflight.EnsureFresh(context.Background())
	}
}

func (d *productionKeeperDesk) Launch(req codingagents.AgentLaunchRequest) (commands.Command, error) {
	return d.launch.Launch(req)
}

func (d *productionKeeperDesk) Find(commandID string) (commands.Command, bool) {
	return d.store.Find(commandID)
}

func (d *productionKeeperDesk) TranscriptExists(cmd *commands.Command, sessionID string) bool {
	return TranscriptExists(d.claudeMount, cmd, sessionID)
}

func (d *productionKeeperDesk) Terminate(commandID string) bool {
	return d.registry.Terminate(commandID)
}

func (d *productionKeeperDesk) SetEntity(key, qualifiedID string, facts codingagents.EntityFacts) {
	d.launch.SetEntityForKey(key, qualifiedID, facts)
}

func (d *productionKeeperDesk) ForgetEntity(key string) {
	d.launch.ForgetEntity(key)
}

// Restart reason constants matching SessionLadder.Reason.
const (
	ReasonCredentialChanged  = "its session credential changed"
	ReasonContainerRecreated = "the desk container was restarted or recreated"
	ReasonWantedAgain        = "the session was stopped and is wanted again"
)

func reasonExited(exitCode int) string {
	return fmt.Sprintf("the session exited (exit %d)", exitCode)
}

type ladderSpec interface {
	Key() string
	Label() string
	Wanted() bool
	HoldOff() string
	Overlay() (map[string]string, error)
	RestartsOnCredentialChange() bool
	PreferredResume() string
	Request(resumeSessionID string, overlay map[string]string) codingagents.AgentLaunchRequest
	Launched(resumedSessionID, reason string)
	RecordedSession() string
	RecordSession(sessionID string)
}

// SessionLadder supervises one session key's lifecycle on its scheduler's single goroutine.
type SessionLadder struct {
	spec      ladderSpec
	desk      KeeperDesk
	timing    SessionTiming
	scheduler Scheduler
	clock     func() int64
	send      func(Message)
	report    func(ReportedSession)
	logger    *slog.Logger

	stopped   atomic.Bool
	commandID atomic.Pointer[string]

	// Scheduler goroutine only.
	generation        int64
	climbing          bool
	launchedOverlay   map[string]string
	restarting        bool
	stopping          bool
	launchedAt        int64
	backoff           time.Duration
	previousSessionID string
	previousCommand   *commands.Command
	refusedResume     string
	refusal           string
	launchedBefore    bool
	seeded            bool
	hasPendingExit    bool
	pendingExitCode   int
	lastReport        *ReportedSession
}

func newSessionLadder(
	spec ladderSpec,
	desk KeeperDesk,
	timing SessionTiming,
	scheduler Scheduler,
	clock func() int64,
	send func(Message),
	report func(ReportedSession),
	logger *slog.Logger,
) *SessionLadder {
	timing = timing.withDefaults()
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	if send == nil {
		send = func(Message) {}
	}
	if report == nil {
		report = func(ReportedSession) {}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &SessionLadder{
		spec:      spec,
		desk:      desk,
		timing:    timing,
		scheduler: scheduler,
		clock:     clock,
		send:      send,
		report:    report,
		logger:    logger,
		backoff:   timing.InitialBackoff,
	}
}

// Reconsider converges the ladder on spec.Wanted(). Runs on the scheduler goroutine.
func (l *SessionLadder) Reconsider() {
	if l.stopped.Load() {
		return
	}
	wanted := l.spec.Wanted()
	if wanted && !l.climbing {
		l.climbing = true
		l.generation++
		l.attempt()
	} else if !wanted && l.climbing {
		if l.currentCommandID() == "" {
			l.retire()
		} else {
			l.terminate()
		}
	}
}

// CommandID returns the command ID currently launched by this ladder.
func (l *SessionLadder) CommandID() (string, bool) {
	p := l.commandID.Load()
	if p == nil || *p == "" {
		return "", false
	}
	return *p, true
}

func (l *SessionLadder) currentCommandID() string {
	id, _ := l.CommandID()
	return id
}

func (l *SessionLadder) setCommandID(id string) {
	if id == "" {
		l.commandID.Store(nil)
		return
	}
	cp := id
	l.commandID.Store(&cp)
}

func (l *SessionLadder) idle() bool {
	return !l.climbing && l.currentCommandID() == ""
}

// Stop stops further supervision.
func (l *SessionLadder) Stop() {
	l.stopped.Store(true)
}

func (l *SessionLadder) attempt() {
	if !l.spec.Wanted() {
		l.retire()
		return
	}
	if hold := l.spec.HoldOff(); hold != "" {
		l.emitReport(ReportedStarting, "", "", hold)
		l.later(l.attempt, l.timing.Poll)
		return
	}
	overlay, err := l.spec.Overlay()
	if err != nil {
		var awaitErr *AwaitingSessionCredentialsError
		if errors.As(err, &awaitErr) {
			l.logger.Debug("session waits for session credentials", "label", l.spec.Label(), "key", awaitErr.Key)
			l.emitReport(ReportedStarting, "", "", "waiting for session credentials")
			l.later(l.attempt, l.timing.Poll)
			return
		}
		var missErr *MissingSessionCredentialError
		if errors.As(err, &missErr) {
			msg := fmt.Sprintf("%s not launched: no session credential for '%s'", l.spec.Label(), missErr.Key)
			l.logger.Warn("session not launched: no session credential",
				"label", l.spec.Label(), "reason", daemonlog.NoCredential, "key", missErr.Key)
			l.send(DaemonLog{Level: "WARN", Message: msg})
			l.emitReport(ReportedFailed, "", "", msg)
			l.later(l.attempt, l.nextBackoff())
			return
		}
		msg := fmt.Sprintf("%s not launched: %v", l.spec.Label(), err)
		l.logger.Warn("session not launched: its credentials failed", "label", l.spec.Label(), "reason", daemonlog.LaunchFailed, "err", err)
		l.emitReport(ReportedFailed, "", "", msg)
		l.later(l.attempt, l.nextBackoff())
		return
	}

	if l.desk != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					l.logger.Warn("token preflight panicked; launching anyway",
						"label", l.spec.Label(), "reason", daemonlog.Panicked, "panic", daemonlog.Panic(r))
				}
			}()
			l.desk.RefreshCredentials()
		}()
	}

	l.seedFromRecord()
	resume, whyFresh := l.resumableSession()
	reason := l.reason()
	cmd, err := l.desk.Launch(l.spec.Request(resume, overlay))
	if err != nil {
		var notSignedIn *codingagents.AgentNotSignedInError
		if errors.As(err, &notSignedIn) {
			msg := l.spec.Label() + " not signed in: run the login command on the runners page"
			l.logger.Warn("session not launched: harness not signed in", "label", l.spec.Label(), "reason", daemonlog.NotSignedIn)
			l.send(DaemonLog{Level: "WARN", Message: msg})
			l.emitReport(ReportedFailed, "", "", msg)
			l.later(l.attempt, l.timing.NotSignedInRetry)
			return
		}
		l.logger.Warn("did not launch session", "label", l.spec.Label(),
			"reason", daemonlog.Because(err, daemonlog.LaunchFailed), "err", err)
		if resume != "" && resume == l.spec.PreferredResume() {
			l.refusedResume = resume
		}
		if resume != "" {
			l.refusal = "resume of " + resume + " refused: " + err.Error()
		}
		l.previousSessionID = ""
		l.previousCommand = nil
		l.emitReport(ReportedFailed, "", "", l.spec.Label()+" did not launch: "+err.Error())
		l.later(l.attempt, l.nextBackoff())
		return
	}

	l.setCommandID(cmd.ID)
	l.launchedOverlay = maps.Clone(overlay)
	l.launchedAt = l.clock()
	l.stopping = false
	first := !l.launchedBefore
	l.launchedBefore = true
	l.refusal = ""

	switch {
	case l.restarting:
		l.restarting = false
		l.hasPendingExit = false
		msg := l.spec.Label() + " restarted on its new session credential"
		l.logger.Info("session restarted on its new session credential", "label", l.spec.Label(), "commandId", cmd.ID)
		l.send(DaemonLog{Level: "INFO", Message: msg})
	case l.hasPendingExit:
		msg := fmt.Sprintf("%s relaunched (exit %d)", l.spec.Label(), l.pendingExitCode)
		l.logger.Info("session relaunched", "label", l.spec.Label(), "commandId", cmd.ID, "exitCode", l.pendingExitCode)
		l.send(DaemonLog{Level: "INFO", Message: msg})
		l.hasPendingExit = false
	default:
		l.logger.Info("session launched", "label", l.spec.Label(), "commandId", cmd.ID)
	}
	if resume == "" && (first || whyFresh != "") {
		why, code := whyFresh, daemonlog.SessionNotResumed
		if why == "" {
			why, code = "no previous session", daemonlog.NoPreviousSession
		}
		msg := l.spec.Label() + " launched fresh: " + why
		l.logger.Info("session launched fresh", "label", l.spec.Label(), "commandId", cmd.ID, "reason", code, "detail", why)
		l.send(DaemonLog{Level: "INFO", Message: msg})
	}
	l.reportRunning(sessionIDOf(&cmd, resume), "")
	l.spec.Launched(resume, reason)
	l.later(l.poll, l.timing.Poll)
}

func (l *SessionLadder) poll() {
	cmdID := l.currentCommandID()
	if cmdID == "" {
		l.attempt()
		return
	}
	cmd, found := l.desk.Find(cmdID)
	now := l.clock()
	if found && cmd.Status == commands.CommandStatusRunning {
		if now-l.launchedAt >= l.timing.ResetAfter.Milliseconds() {
			l.backoff = l.timing.InitialBackoff
		}
		if !l.spec.Wanted() {
			l.terminate()
		} else if !l.restarting && !l.stopping && l.credentialChanged() {
			l.restarting = true
			l.logger.Info("session credential changed; restarting", "label", l.spec.Label(), "commandId", cmdID)
			l.desk.Terminate(cmdID)
		}
		detail := ""
		if l.stopping {
			detail = "stopping"
		}
		l.reportRunning(sessionIDOf(&cmd, ""), detail)
		l.later(l.poll, l.timing.Poll)
		return
	}

	if now-l.launchedAt >= l.timing.ResetAfter.Milliseconds() {
		l.backoff = l.timing.InitialBackoff
	}
	exitCode := -1
	if found {
		if sess := cmd.CurrentSession(); sess != nil && sess.SessionID != "" {
			l.previousSessionID = sess.SessionID
			cp := cmd
			l.previousCommand = &cp
		}
		if cmd.ExitCode != nil {
			exitCode = *cmd.ExitCode
		}
	}
	l.setCommandID("")
	if !l.spec.Wanted() {
		l.logger.Info("session stopped", "label", l.spec.Label(), "exitCode", exitCode)
		l.retire()
		return
	}
	l.hasPendingExit = true
	l.pendingExitCode = exitCode
	var delay time.Duration
	if l.restarting || l.stopping {
		delay = 0
	} else {
		delay = l.nextBackoff()
	}
	l.stopping = false
	l.emitReport(ReportedStarting, "", "", fmt.Sprintf("exited (exit %d); relaunching in %d ms", exitCode, delay.Milliseconds()))
	l.later(l.attempt, delay)
}

func (l *SessionLadder) terminate() {
	if l.stopping {
		return
	}
	l.stopping = true
	cmdID := l.currentCommandID()
	l.logger.Info("session is no longer wanted; stopping", "label", l.spec.Label(), "commandId", cmdID)
	l.desk.Terminate(cmdID)
	lastSID := ""
	if l.lastReport != nil && l.lastReport.SessionID != nil {
		lastSID = *l.lastReport.SessionID
	}
	l.emitReport(ReportedRunning, cmdID, lastSID, "stopping")
}

func (l *SessionLadder) retire() {
	l.generation++
	l.climbing = false
	l.stopping = false
	l.restarting = false
	l.hasPendingExit = false
	l.emitReport(ReportedStopped, "", "", "")
}

func (l *SessionLadder) later(step func(), delay time.Duration) {
	if l.scheduler == nil {
		return
	}
	gen := l.generation
	l.scheduler.Schedule(func() {
		if !l.stopped.Load() && gen == l.generation {
			step()
		}
	}, delay)
}

func (l *SessionLadder) emitReport(state, commandID, sessionID, detail string) {
	next := ReportedSession{
		Key:       l.spec.Key(),
		State:     state,
		CommandID: optString(commandID),
		SessionID: optString(sessionID),
		Detail:    optString(detail),
	}
	if l.lastReport != nil && reportedEqual(*l.lastReport, next) {
		return
	}
	cp := next
	l.lastReport = &cp
	l.report(next)
}

func (l *SessionLadder) reportRunning(sessionID, detail string) {
	l.emitReport(ReportedRunning, l.currentCommandID(), sessionID, detail)
	if sessionID != "" {
		l.spec.RecordSession(sessionID)
	}
}

func (l *SessionLadder) seedFromRecord() {
	if l.seeded {
		return
	}
	l.seeded = true
	if l.previousSessionID != "" {
		return
	}
	if rec := strings.TrimSpace(l.spec.RecordedSession()); rec != "" {
		l.previousSessionID = rec
		l.previousCommand = nil
	}
}

func (l *SessionLadder) credentialChanged() bool {
	if l.launchedOverlay == nil || !l.spec.RestartsOnCredentialChange() {
		return false
	}
	next, err := l.spec.Overlay()
	if err != nil {
		return false
	}
	return !maps.Equal(next, l.launchedOverlay)
}

func (l *SessionLadder) nextBackoff() time.Duration {
	delay := l.backoff
	next := l.backoff * 2
	if next < 1*time.Millisecond {
		next = 1 * time.Millisecond
	}
	if next > l.timing.MaxBackoff {
		next = l.timing.MaxBackoff
	}
	l.backoff = next
	return delay
}

func (l *SessionLadder) reason() string {
	if l.restarting {
		return ReasonCredentialChanged
	}
	if l.hasPendingExit {
		return reasonExited(l.pendingExitCode)
	}
	if l.launchedBefore {
		return ReasonWantedAgain
	}
	return ReasonContainerRecreated
}

func (l *SessionLadder) resumableSession() (string, string) {
	missing := ""
	preferred := strings.TrimSpace(l.spec.PreferredResume())
	if preferred != "" && preferred != l.refusedResume {
		var owner *commands.Command
		if preferred == l.previousSessionID {
			owner = l.previousCommand
		}
		if l.desk.TranscriptExists(owner, preferred) {
			return preferred, ""
		}
		missing = preferred
	}
	if l.previousSessionID != "" {
		if l.desk.TranscriptExists(l.previousCommand, l.previousSessionID) {
			return l.previousSessionID, ""
		}
		if missing == "" {
			missing = l.previousSessionID
		}
		l.previousSessionID = ""
		l.previousCommand = nil
	}
	if l.refusal != "" {
		return "", l.refusal
	}
	if missing != "" {
		return "", "transcript of " + missing + " missing"
	}
	return "", ""
}

func sessionIDOf(cmd *commands.Command, fallback string) string {
	if cmd != nil {
		if sess := cmd.CurrentSession(); sess != nil && sess.SessionID != "" {
			return sess.SessionID
		}
	}
	return fallback
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	cp := s
	return &cp
}

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func reportedEqual(a, b ReportedSession) bool {
	return a.Key == b.Key &&
		a.State == b.State &&
		strPtrEqual(a.CommandID, b.CommandID) &&
		strPtrEqual(a.SessionID, b.SessionID) &&
		strPtrEqual(a.Detail, b.Detail)
}

// SessionKeeper manages the desired sessions list (front-desk, refinement entity keys,
// and named agents `agent:<name>`) and emits SessionReport frames.
//
// 1:1 port of qits-projects-daemon SessionKeeper.java.
type SessionKeeper struct {
	frontDesk   *FrontDeskKeeper
	credentials *SessionCredentialStore
	desk        KeeperDesk
	timing      SessionTiming
	scheduler   Scheduler
	clock       func() int64
	send        func(Message)
	records     func(key string) *FrontDeskSessionRecord
	logger      *slog.Logger

	// Scheduler goroutine only.
	keyed map[string]*keyedSession

	keysMu        sync.RWMutex
	keysByCommand map[string]string
	latest        map[string]ReportedSession

	reportMu sync.Mutex
	desired  atomic.Pointer[[]Session]
	started  atomic.Bool
	stopped  atomic.Bool
	applying atomic.Bool
	refusal  atomic.Pointer[string]
}

// NewSessionKeeper constructs a SessionKeeper.
func NewSessionKeeper(
	frontDesk *FrontDeskKeeper,
	credentials *SessionCredentialStore,
	desk KeeperDesk,
	timing SessionTiming,
	scheduler Scheduler,
	clock func() int64,
	send func(Message),
	records func(key string) *FrontDeskSessionRecord,
) *SessionKeeper {
	if credentials == nil {
		credentials = NewSessionCredentialStore(nil, nil, nil)
	}
	if send == nil {
		send = func(Message) {}
	}
	if records == nil {
		records = func(string) *FrontDeskSessionRecord { return NoSessionRecord }
	}
	sk := &SessionKeeper{
		frontDesk:     frontDesk,
		credentials:   credentials,
		desk:          desk,
		timing:        timing.withDefaults(),
		scheduler:     scheduler,
		clock:         clock,
		send:          send,
		records:       records,
		logger:        slog.Default(),
		keyed:         make(map[string]*keyedSession),
		keysByCommand: make(map[string]string),
		latest:        make(map[string]ReportedSession),
	}
	if frontDesk != nil {
		frontDesk.ReportTo(sk.onReport)
	}
	return sk
}

// Apply schedules convergence on frame (full replacement desired list).
func (k *SessionKeeper) Apply(frame Sessions) {
	if k.stopped.Load() || k.scheduler == nil {
		return
	}
	cp := Sessions{Sessions: append([]Session(nil), frame.Sessions...)}
	k.scheduler.Schedule(func() {
		k.applyNow(cp)
	}, 0)
}

// Start allows non-front-desk ladders to launch once provisioning succeeded.
func (k *SessionKeeper) Start() {
	if k.stopped.Load() || k.scheduler == nil {
		return
	}
	k.scheduler.Schedule(func() {
		if !k.started.CompareAndSwap(false, true) {
			return
		}
		k.applying.Store(true)
		for _, entry := range k.keyed {
			entry.ladder.Reconsider()
		}
		k.applying.Store(false)
		k.sendReport()
	}, 0)
}

// Refuse marks every wanted key as FAILED with reason (e.g. failed boot provision).
func (k *SessionKeeper) Refuse(reason string) {
	cp := reason
	k.refusal.Store(&cp)
	k.sendReport()
}

// ReportCurrent re-emits the current SessionReport (e.g. on reconnect). No-op before first frame.
func (k *SessionKeeper) ReportCurrent() {
	k.sendReport()
}

// NamedAgents returns every named agent in the last sessions frame with its reported state.
func (k *SessionKeeper) NamedAgents() []NamedAgent {
	dp := k.desired.Load()
	if dp == nil {
		return []NamedAgent{}
	}
	out := make([]NamedAgent, 0)
	for _, s := range *dp {
		name, ok := NamedAgentName(s.Key)
		if !ok {
			continue
		}
		state := k.stateOf(s.Key, s.Running())
		out = append(out, NamedAgent{
			Name:      name,
			Key:       s.Key,
			Surface:   s.Surface,
			State:     state.State,
			CommandID: state.CommandID,
			SessionID: state.SessionID,
		})
	}
	return out
}

// SessionKeyOf returns the session key that launched commandID, or "" for any other command.
func (k *SessionKeeper) SessionKeyOf(commandID string) string {
	if commandID == "" {
		return ""
	}
	k.keysMu.RLock()
	defer k.keysMu.RUnlock()
	return k.keysByCommand[commandID]
}

// Stop stops supervision and shuts down the scheduler.
func (k *SessionKeeper) Stop() {
	k.stopped.Store(true)
	if k.scheduler != nil {
		k.scheduler.Shutdown()
	}
}

// seedFixture installs desired sessions and reported states directly (for contract fixtures).
func (k *SessionKeeper) seedFixture(frame Sessions, reports []ReportedSession) {
	entries := append([]Session(nil), frame.Sessions...)
	k.desired.Store(&entries)
	k.keysMu.Lock()
	for _, rep := range reports {
		k.latest[rep.Key] = rep
		if rep.State == ReportedRunning && rep.CommandID != nil && *rep.CommandID != "" {
			k.keysByCommand[*rep.CommandID] = rep.Key
		}
	}
	k.keysMu.Unlock()
	k.started.Store(true)
}

func (k *SessionKeeper) applyNow(frame Sessions) {
	if k.stopped.Load() {
		return
	}
	next := make(map[string]Session, len(frame.Sessions))
	order := make([]Session, 0, len(frame.Sessions))
	for _, s := range frame.Sessions {
		if _, dup := next[s.Key]; dup {
			k.logger.Warn("sessions named key twice; keeping first entry", "reason", daemonlog.DuplicateKey, "key", s.Key)
			continue
		}
		next[s.Key] = s
		order = append(order, s)
	}
	first := k.desired.Load() == nil
	k.desired.Store(&order)
	if first {
		k.logger.Info("Session multiplex on", "count", len(order))
	}

	k.applying.Store(true)
	if k.frontDesk != nil {
		if fd, ok := next[FrontDeskKey]; ok {
			k.frontDesk.Desire(&fd)
		} else {
			k.frontDesk.Desire(nil)
		}
	}
	delete(next, FrontDeskKey)

	for key, s := range next {
		entry, ok := k.keyed[key]
		if !ok {
			entry = k.newKeyedSession(key)
			k.keyed[key] = entry
		}
		cp := s
		entry.desire(&cp)
	}
	for key, entry := range k.keyed {
		if _, ok := next[key]; !ok {
			entry.desire(nil)
		}
	}
	for key, entry := range k.keyed {
		if entry.desired == nil && entry.ladder.idle() {
			delete(k.keyed, key)
		}
	}
	k.applying.Store(false)
	k.sendReport()
}

func (k *SessionKeeper) onReport(rep ReportedSession) {
	k.keysMu.Lock()
	if rep.State == ReportedRunning && rep.CommandID != nil && *rep.CommandID != "" {
		k.keysByCommand[*rep.CommandID] = rep.Key
	}
	k.latest[rep.Key] = rep
	k.keysMu.Unlock()
	if !k.applying.Load() {
		k.sendReport()
	}
}

func (k *SessionKeeper) sendReport() {
	dp := k.desired.Load()
	if dp == nil || k.stopped.Load() {
		return
	}
	k.reportMu.Lock()
	defer k.reportMu.Unlock()

	sessions := make([]ReportedSession, 0, len(*dp)+1)
	sessions = append(sessions, k.frontDeskState())
	for _, s := range *dp {
		if s.Key != FrontDeskKey {
			sessions = append(sessions, k.stateOf(s.Key, s.Running()))
		}
	}
	k.send(SessionReport{Sessions: sessions})
}

func (k *SessionKeeper) frontDeskState() ReportedSession {
	if k.frontDesk == nil {
		return ReportedSession{Key: FrontDeskKey, State: ReportedStopped}
	}
	return k.stateOf(FrontDeskKey, k.frontDesk.Wanted())
}

func (k *SessionKeeper) stateOf(key string, wanted bool) ReportedSession {
	if wanted {
		if ref := k.refusal.Load(); ref != nil && *ref != "" {
			cp := *ref
			return ReportedSession{Key: key, State: ReportedFailed, Detail: &cp}
		}
	}
	k.keysMu.RLock()
	rep, hasRep := k.latest[key]
	k.keysMu.RUnlock()

	launching := k.started.Load()
	if key == FrontDeskKey && k.frontDesk != nil {
		launching = k.frontDesk.Started()
	}
	if hasRep && (launching || !wanted) {
		return rep
	}
	if wanted {
		detail := "waiting for the checkout"
		return ReportedSession{Key: key, State: ReportedStarting, Detail: &detail}
	}
	return ReportedSession{Key: key, State: ReportedStopped}
}

type keyedSession struct {
	keeper  *SessionKeeper
	key     string
	record  *FrontDeskSessionRecord
	desired *Session
	ladder  *SessionLadder
}

func (k *SessionKeeper) newKeyedSession(key string) *keyedSession {
	rec := k.records(key)
	if rec == nil {
		rec = NoSessionRecord
	}
	ks := &keyedSession{
		keeper: k,
		key:    key,
		record: rec,
	}
	ks.ladder = newSessionLadder(
		ks,
		k.desk,
		k.timing,
		k.scheduler,
		k.clock,
		k.send,
		k.onReport,
		k.logger,
	)
	return ks
}

func (s *keyedSession) desire(next *Session) {
	before := s.desired
	s.desired = next
	wasRunning := before != nil && before.Running()
	isRunning := next != nil && next.Running()
	if wasRunning && !isRunning {
		if s.keeper.desk != nil {
			s.keeper.desk.ForgetEntity(s.key)
		}
	} else if isRunning && before != nil && next.Entity != nil && !entityEqual(before.Entity, next.Entity) {
		if _, hasCmd := s.ladder.CommandID(); hasCmd && s.keeper.desk != nil {
			qid := ""
			if next.Entity.QualifiedID != nil {
				qid = *next.Entity.QualifiedID
			}
			s.keeper.desk.SetEntity(s.key, qid, entityFactsOf(next.Entity))
		}
	}
	if s.keeper.started.Load() {
		s.ladder.Reconsider()
	}
}

func (s *keyedSession) Key() string { return s.key }

func (s *keyedSession) Label() string {
	surface := "session"
	if s.desired != nil && s.desired.Surface != nil && *s.desired.Surface != "" {
		surface = *s.desired.Surface
	}
	about := s.key
	if s.desired != nil && s.desired.Entity != nil && s.desired.Entity.QualifiedID != nil && *s.desired.Entity.QualifiedID != "" {
		about = *s.desired.Entity.QualifiedID
	}
	return surface + " session " + about
}

func (s *keyedSession) Wanted() bool {
	return s.keeper.started.Load() &&
		!s.keeper.stopped.Load() &&
		s.keeper.refusal.Load() == nil &&
		s.desired != nil &&
		s.desired.Running()
}

func (s *keyedSession) HoldOff() string { return "" }

func (s *keyedSession) Overlay() (map[string]string, error) {
	creds, err := s.keeper.credentials.PerSessionOverlayFor(s.key)
	if err != nil {
		return nil, err
	}
	return ScrubSecretOverlay(nil, creds), nil
}

func (s *keyedSession) RestartsOnCredentialChange() bool { return true }

func (s *keyedSession) PreferredResume() string {
	if s.desired == nil || s.desired.ResumeSessionID == nil {
		return ""
	}
	return *s.desired.ResumeSessionID
}

func (s *keyedSession) Request(resumeSessionID string, overlay map[string]string) codingagents.AgentLaunchRequest {
	surfaceStr := ""
	var entity *Entity
	if s.desired != nil {
		if s.desired.Surface != nil {
			surfaceStr = *s.desired.Surface
		}
		entity = s.desired.Entity
	}
	surface, _ := codingagents.AgentSurfaceOf(surfaceStr)
	req := codingagents.AgentLaunchRequest{
		Scope:           codingagents.AgentMcpScopeRepository,
		Surface:         surface,
		Mode:            codingagents.AgentLaunchModeInteractive,
		ResumeSessionID: resumeSessionID,
		Environment:     maps.Clone(overlay),
	}
	if entity == nil {
		return req.WithSessionKey(s.key, "", nil)
	}
	qid := ""
	if entity.QualifiedID != nil {
		qid = *entity.QualifiedID
	}
	facts := entityFactsOf(entity)
	return req.WithSessionKey(s.key, qid, &facts)
}

func (s *keyedSession) Launched(_, _ string) {}

func (s *keyedSession) RecordedSession() string { return s.record.Read() }

func (s *keyedSession) RecordSession(sessionID string) { s.record.Write(sessionID) }

func entityFactsOf(e *Entity) codingagents.EntityFacts {
	if e == nil {
		return codingagents.EntityFactsNone
	}
	facts := codingagents.EntityFacts{Blocked: e.Blocked}
	if e.Title != nil {
		facts.Title = *e.Title
	}
	if e.Status != nil {
		facts.Status = *e.Status
	}
	if e.BlockSource != nil {
		facts.BlockSource = *e.BlockSource
	}
	return facts
}

func entityEqual(a, b *Entity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Blocked == b.Blocked &&
		strPtrEqual(a.QualifiedID, b.QualifiedID) &&
		strPtrEqual(a.Title, b.Title) &&
		strPtrEqual(a.Status, b.Status) &&
		strPtrEqual(a.BlockSource, b.BlockSource)
}

// --- NamedAgentHost (NamedAgentHost.java) ---

// NamedAgent describes one named agent from the sessions frame and its reported state.
type NamedAgent struct {
	Name      string
	Key       string
	Surface   *string
	State     string
	CommandID *string
	SessionID *string
}

// RunningCommand returns the command ID if State is RUNNING.
func (a NamedAgent) RunningCommand() (string, bool) {
	if a.State != ReportedRunning || a.CommandID == nil || *a.CommandID == "" {
		return "", false
	}
	return *a.CommandID, true
}

// Launching reports whether the named agent is in STARTING state.
func (a NamedAgent) Launching() bool {
	return a.State == ReportedStarting
}

// NamedAgentHost exposes per-agent inboxes over SessionKeeper's `agent:<name>` sessions.
type NamedAgentHost struct {
	roster     func() []NamedAgent
	session    DeskSession
	transcript func(commandID string) []string
	scheduler  Scheduler
	clock      func() int64

	mu           sync.Mutex
	inboxes      map[string]*FrontDeskInbox
	lastCommands map[string]string
}

// NewNamedAgentHost constructs a NamedAgentHost.
func NewNamedAgentHost(
	roster func() []NamedAgent,
	session DeskSession,
	transcript func(commandID string) []string,
	scheduler Scheduler,
	clock func() int64,
) *NamedAgentHost {
	if roster == nil {
		roster = func() []NamedAgent { return nil }
	}
	return &NamedAgentHost{
		roster:       roster,
		session:      session,
		transcript:   transcript,
		scheduler:    scheduler,
		clock:        clock,
		inboxes:      make(map[string]*FrontDeskInbox),
		lastCommands: make(map[string]string),
	}
}

// Agents returns every named agent in the current sessions frame, updating lastCommands.
func (h *NamedAgentHost) Agents() []NamedAgent {
	agents := h.roster()
	if agents == nil {
		return []NamedAgent{}
	}
	h.mu.Lock()
	for _, a := range agents {
		if cmdID, ok := a.RunningCommand(); ok {
			h.lastCommands[a.Name] = cmdID
		}
	}
	h.mu.Unlock()
	return agents
}

// Find returns the named agent with name if present in the current sessions frame.
func (h *NamedAgentHost) Find(name string) (NamedAgent, bool) {
	for _, a := range h.Agents() {
		if a.Name == name {
			return a, true
		}
	}
	return NamedAgent{}, false
}

// Prompt types text into name's inbox or queues it (including while STARTING).
// Returns (zero, false) when no such named agent is in the current frame.
func (h *NamedAgentHost) Prompt(name, text string) (PromptOutcome, bool) {
	if _, ok := h.Find(name); !ok {
		return PromptOutcome{}, false
	}
	return h.inbox(name).Prompt(text), true
}

// LastAnswer returns name's running session's answer, else its last session's answer,
// else an all-nil answer. Returns (zero, false) when name is unknown.
func (h *NamedAgentHost) LastAnswer(name string) (FrontDeskAnswer, bool) {
	if _, ok := h.Find(name); !ok {
		return FrontDeskAnswer{}, false
	}
	in := h.inbox(name)
	if ans, ok := in.LastAnswer(); ok {
		return ans, true
	}
	h.mu.Lock()
	last := h.lastCommands[name]
	h.mu.Unlock()
	if last == "" {
		return FrontDeskAnswer{}, true
	}
	return in.AnswerFor(last), true
}

// OnActivity fans HookWebhook activity events out to every agent inbox.
func (h *NamedAgentHost) OnActivity(commandID, state string) {
	h.mu.Lock()
	snapshot := make([]*FrontDeskInbox, 0, len(h.inboxes))
	for _, in := range h.inboxes {
		snapshot = append(snapshot, in)
	}
	h.mu.Unlock()
	for _, in := range snapshot {
		in.OnActivity(commandID, state)
	}
}

// Stop shuts down the shared named-agents scheduler.
func (h *NamedAgentHost) Stop() {
	if h.scheduler != nil {
		h.scheduler.Shutdown()
	}
}

func (h *NamedAgentHost) inbox(name string) *FrontDeskInbox {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.inboxes[name]; ok {
		return existing
	}
	agentName := name
	in := NewNamedAgentInbox(
		func() (string, bool) {
			a, ok := h.current(agentName)
			if !ok {
				return "", false
			}
			return a.RunningCommand()
		},
		func() bool {
			a, ok := h.current(agentName)
			return ok && a.Launching()
		},
		"Named agent "+agentName,
		h.session,
		h.transcript,
		h.scheduler,
		h.clock,
	)
	h.inboxes[agentName] = in
	return in
}

func (h *NamedAgentHost) current(name string) (NamedAgent, bool) {
	for _, a := range h.roster() {
		if a.Name == name {
			return a, true
		}
	}
	return NamedAgent{}, false
}
