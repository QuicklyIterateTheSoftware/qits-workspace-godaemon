package projectmode

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// DeskBrief constants matching qits-projects-daemon-protocol DeskBrief.java.
const (
	DeskBriefInstruction = "Run `qits help guide` and follow your brief"
	DeskBriefHashCheck   = "`qits help guide --hash-only` prints its current hash: re-read the guide only when that differs from the hash you last read."
	// DeskProjectEnv names this desk's project in the front desk launch overlay.
	DeskProjectEnv = "QITS_DESK_PROJECT"
	// FrontDeskSurface is the agent surface the front desk runs as.
	FrontDeskSurface = codingagents.AgentSurfaceProjectWork
)

// DeskBriefHashNote returns the guide-hash sentence for an explicit hash.
func DeskBriefHashNote(hash string) string {
	return "Its guide-hash is " + hash + ": re-read the guide only when that differs from the hash you last read."
}

// DeskBriefPointer returns the full prompt sentence pointing a session at its brief.
func DeskBriefPointer(hash string) string {
	if hash == "" {
		return DeskBriefInstruction + ". " + DeskBriefHashCheck
	}
	return DeskBriefInstruction + ". " + DeskBriefHashNote(hash)
}

// DeliverySettings holds the legacy delivery switch and token (DeliveryKeeper.Settings).
type DeliverySettings struct {
	Enabled      bool
	Token        string
	TokenSubject string
}

// Runnable reports whether delivery is on with a non-blank token.
func (s DeliverySettings) Runnable() bool {
	return s.Enabled && strings.TrimSpace(s.Token) != ""
}

// FrontDeskCredential decides the environment overlay the front desk launches with
// (FrontDeskCredential.java).
type FrontDeskCredential struct {
	settings    DeliverySettings
	credentials *SessionCredentialStore
	projectID   string
}

// NewFrontDeskCredential builds a FrontDeskCredential.
func NewFrontDeskCredential(settings DeliverySettings, credentials *SessionCredentialStore, projectID string) *FrontDeskCredential {
	if credentials == nil {
		credentials = NewSessionCredentialStore(nil, nil, nil)
	}
	return &FrontDeskCredential{
		settings:    settings,
		credentials: credentials,
		projectID:   projectID,
	}
}

// DeliveryOn reports whether the delivery switch is enabled.
func (c *FrontDeskCredential) DeliveryOn() bool { return c.settings.Enabled }

// Delivering reports whether the front desk runs the delivery loop now.
func (c *FrontDeskCredential) Delivering() bool {
	return c.settings.Enabled && (c.credentials.PerSessionMode() || c.settings.Runnable())
}

// PerSessionMode reports whether per-session credentials mode is active.
func (c *FrontDeskCredential) PerSessionMode() bool {
	return c.credentials.PerSessionMode()
}

// LaunchOverlay returns the scrubbed front-desk launch environment overlay.
func (c *FrontDeskCredential) LaunchOverlay() (map[string]string, error) {
	creds, err := c.credentials.OverlayFor(FrontDeskKey, func() (map[string]string, bool) {
		if !c.settings.Runnable() {
			return nil, false
		}
		return CredentialOverlay(c.settings.Token, c.settings.TokenSubject), true
	})
	if err != nil {
		return nil, err
	}
	overlay := ScrubSecretOverlay(nil, creds)
	if strings.TrimSpace(c.projectID) != "" {
		overlay[DeskProjectEnv] = c.projectID
	}
	return overlay, nil
}

// FrontDeskSessionRecord persists a desk or named agent's current session id on the
// shared claude volume so a restarted container can resume it even when qits lost the id.
// 1:1 port of FrontDeskSessionRecord.java.
type FrontDeskSessionRecord struct {
	path    string
	owner   string
	current string
	warned  bool
	logger  *slog.Logger
}

var sessionRecordSegmentRE = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`)

// NoSessionRecord records nothing and remembers nothing.
var NoSessionRecord = &FrontDeskSessionRecord{owner: "front desk"}

// NewFrontDeskSessionRecord builds <claudeMount>/.qits/front-desk/<projectID>.session.
func NewFrontDeskSessionRecord(claudeMount, projectID string) *FrontDeskSessionRecord {
	if strings.TrimSpace(claudeMount) == "" || !sessionRecordSegmentRE.MatchString(projectID) {
		return NoSessionRecord
	}
	return NewSessionRecordAt(filepath.Join(claudeMount, ".qits", "front-desk", projectID+".session"))
}

// NewNamedAgentSessionRecord builds <claudeMount>/.qits/named-agents/<projectID>/<name>.session.
func NewNamedAgentSessionRecord(claudeMount, projectID, name string) *FrontDeskSessionRecord {
	if strings.TrimSpace(claudeMount) == "" || !sessionRecordSegmentRE.MatchString(projectID) || !ValidNamedAgentName(name) {
		return NoSessionRecord
	}
	return &FrontDeskSessionRecord{
		path:   filepath.Join(claudeMount, ".qits", "named-agents", projectID, name+".session"),
		owner:  "named agent " + name,
		logger: slog.Default(),
	}
}

// SessionRecordForKey returns a named agent's session record, or NoSessionRecord for any other key.
func SessionRecordForKey(claudeMount, projectID, key string) *FrontDeskSessionRecord {
	name, ok := NamedAgentName(key)
	if !ok {
		return NoSessionRecord
	}
	return NewNamedAgentSessionRecord(claudeMount, projectID, name)
}

// NewSessionRecordAt builds a front desk session record at an explicit file path.
func NewSessionRecordAt(path string) *FrontDeskSessionRecord {
	return &FrontDeskSessionRecord{
		path:   path,
		owner:  "front desk",
		logger: slog.Default(),
	}
}

// Path returns the record file path, or "" for NoSessionRecord.
func (r *FrontDeskSessionRecord) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// Read returns the recorded session id, or "" if absent/unreadable.
func (r *FrontDeskSessionRecord) Read() string {
	if r == nil || r.path == "" {
		return ""
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		if !os.IsNotExist(err) {
			r.warnOnce("read", err)
		}
		return ""
	}
	id := strings.TrimSpace(string(data))
	if id == "" || strings.ContainsAny(id, " \t\r\n") {
		return ""
	}
	r.current = id
	return id
}

// Write atomically persists sessionID (mode 0644) if changed. Never returns an error.
func (r *FrontDeskSessionRecord) Write(sessionID string) {
	if r == nil || r.path == "" || strings.TrimSpace(sessionID) == "" || sessionID == r.current {
		return
	}
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.warnOnce("write", err)
		return
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(r.path)+".*.tmp")
	if err != nil {
		r.warnOnce("write", err)
		return
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.WriteString(sessionID + "\n"); err != nil {
		_ = tmp.Close()
		r.warnOnce("write", err)
		return
	}
	if err := tmp.Close(); err != nil {
		r.warnOnce("write", err)
		return
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, r.path); err != nil {
		r.warnOnce("write", err)
		return
	}
	cleanup = false
	r.current = sessionID
	r.log().Debug("recorded session id", "owner", r.owner, "sessionId", sessionID, "path", r.path)
}

func (r *FrontDeskSessionRecord) warnOnce(op string, err error) {
	if r.warned {
		r.log().Debug("could not use session record", "op", op, "owner", r.owner, "path", r.path, "err", err)
		return
	}
	r.warned = true
	r.log().Warn("could not use session record; a new daemon process resumes only what qits names",
		"reason", daemonlog.IOFailed, "op", op, "owner", r.owner, "path", r.path, "err", err)
}

func (r *FrontDeskSessionRecord) log() *slog.Logger {
	if r.logger != nil {
		return r.logger
	}
	return slog.Default()
}

// FrontDeskDesk is the seam FrontDeskKeeper needs from the agent surface.
type FrontDeskDesk interface {
	KeeperDesk
	LiveSessionExists() bool
}

type productionFrontDeskDesk struct {
	KeeperDesk
	store    *commands.CommandStore
	registry *commands.CommandRegistry
}

// NewProductionFrontDeskDesk constructs the production FrontDeskDesk over launch/store/registry/preflight.
func NewProductionFrontDeskDesk(
	launch *codingagents.AgentLaunchService,
	store *commands.CommandStore,
	registry *commands.CommandRegistry,
	claudeMount string,
	preflight *ClaudeTokenPreflight,
) FrontDeskDesk {
	return &productionFrontDeskDesk{
		KeeperDesk: NewProductionKeeperDesk(launch, store, registry, claudeMount, preflight),
		store:      store,
		registry:   registry,
	}
}

func (d *productionFrontDeskDesk) LiveSessionExists() bool {
	if d.store == nil || d.registry == nil {
		return false
	}
	for _, cmd := range d.store.FindByStatus(commands.CommandStatusRunning) {
		if cmd.AgentSurface == FrontDeskSurface.Key() && d.registry.IsRunning(cmd.ID) {
			return true
		}
	}
	return false
}

// FrontDeskKeeper keeps this project's interactive project.work front desk running
// according to lifecycle, delivery settings, and qits' sessions frames.
//
// 1:1 port of qits-projects-daemon FrontDeskKeeper.java.
type FrontDeskKeeper struct {
	lifecycle  string
	credential *FrontDeskCredential
	desk       FrontDeskDesk
	scheduler  Scheduler
	record     *FrontDeskSessionRecord
	logger     *slog.Logger
	ladder     *SessionLadder

	mu           sync.RWMutex
	inbox        func(string)
	reporter     func(ReportedSession)
	sessionsMode bool
	desired      *Session

	armed         atomic.Bool
	stopped       atomic.Bool
	waitingLogged bool // scheduler goroutine only
}

// NewFrontDeskKeeper creates a FrontDeskKeeper.
func NewFrontDeskKeeper(
	lifecycle string,
	credential *FrontDeskCredential,
	desk FrontDeskDesk,
	timing SessionTiming,
	scheduler Scheduler,
	clock func() int64,
	send func(Message),
	record *FrontDeskSessionRecord,
) *FrontDeskKeeper {
	if lifecycle != LifecycleAlwaysOn {
		lifecycle = LifecycleOnDemand
	}
	if credential == nil {
		credential = NewFrontDeskCredential(DeliverySettings{}, nil, "")
	}
	if record == nil {
		record = NoSessionRecord
	}
	if send == nil {
		send = func(Message) {}
	}
	fk := &FrontDeskKeeper{
		lifecycle:  lifecycle,
		credential: credential,
		desk:       desk,
		scheduler:  scheduler,
		record:     record,
		logger:     slog.Default(),
		inbox:      func(string) {},
		reporter:   func(ReportedSession) {},
	}
	fk.ladder = newSessionLadder(
		&frontDeskSpec{keeper: fk},
		desk,
		timing,
		scheduler,
		clock,
		send,
		func(rep ReportedSession) {
			fk.mu.RLock()
			r := fk.reporter
			fk.mu.RUnlock()
			if r != nil {
				r(rep)
			}
		},
		fk.logger,
	)
	return fk
}

// Start arms the keeper and schedules its first reconsider when wanted.
func (k *FrontDeskKeeper) Start() {
	if k.stopped.Load() || !k.armed.CompareAndSwap(false, true) {
		return
	}
	if !k.Wanted() {
		k.logger.Debug("Lifecycle ON_DEMAND: no front desk is kept; the SPA launches one when asked.")
		return
	}
	if k.credential.DeliveryOn() {
		k.logger.Info("Keeping the project.work front desk running with delivery rights; it delivers when prompted.")
	} else {
		k.logger.Info("Keeping the project.work front desk running.")
	}
	if k.scheduler != nil {
		k.scheduler.Schedule(k.ladder.Reconsider, 0)
	}
}

// Desire applies the front-desk entry from a sessions frame (nil when omitted).
func (k *FrontDeskKeeper) Desire(entry *Session) {
	k.mu.Lock()
	k.sessionsMode = true
	if entry == nil {
		k.desired = nil
	} else {
		cp := *entry
		k.desired = &cp
	}
	k.mu.Unlock()
	if k.armed.Load() && !k.stopped.Load() && k.scheduler != nil {
		k.scheduler.Schedule(k.ladder.Reconsider, 0)
	}
}

// ReportTo sets the callback receiving ReportedSession updates.
func (k *FrontDeskKeeper) ReportTo(listener func(ReportedSession)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if listener == nil {
		k.reporter = func(ReportedSession) {}
		return
	}
	k.reporter = listener
}

// PromptResumesTo sets the callback receiving the interrupted prompt on resumed launches.
func (k *FrontDeskKeeper) PromptResumesTo(inbox func(string)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if inbox == nil {
		k.inbox = func(string) {}
		return
	}
	k.inbox = inbox
}

// InterruptedPrompt renders the resume turn handed to a restarted front desk.
func InterruptedPrompt(reason string) string {
	return "You were interrupted (reason: " + reason + "). " + DeskBriefPointer("") + " Then carry on where you stopped."
}

// Wanted reports whether the front desk should be kept running.
func (k *FrontDeskKeeper) Wanted() bool {
	return k.credential.DeliveryOn() || k.keptForTheDesk()
}

// Started reports whether Start has been called.
func (k *FrontDeskKeeper) Started() bool {
	return k.armed.Load()
}

// KeptCommandID returns the command ID currently kept by the front desk ladder.
func (k *FrontDeskKeeper) KeptCommandID() (string, bool) {
	return k.ladder.CommandID()
}

// Stop stops supervision and shuts down the scheduler. Live sessions are left to CommandRegistry.Shutdown.
func (k *FrontDeskKeeper) Stop() {
	k.stopped.Store(true)
	k.ladder.Stop()
	if k.scheduler != nil {
		k.scheduler.Shutdown()
	}
}

func (k *FrontDeskKeeper) keptForTheDesk() bool {
	k.mu.RLock()
	sessionsMode := k.sessionsMode
	desired := k.desired
	k.mu.RUnlock()
	if sessionsMode {
		return desired != nil && desired.Running()
	}
	return k.lifecycle == LifecycleAlwaysOn
}

type frontDeskSpec struct {
	keeper *FrontDeskKeeper
}

func (s *frontDeskSpec) Key() string   { return FrontDeskKey }
func (s *frontDeskSpec) Label() string { return "front desk" }

func (s *frontDeskSpec) Wanted() bool {
	return !s.keeper.stopped.Load() && s.keeper.Wanted()
}

func (s *frontDeskSpec) HoldOff() string {
	k := s.keeper
	if !k.keptForTheDesk() && !k.credential.Delivering() {
		if !k.waitingLogged {
			k.waitingLogged = true
			k.logger.Info("The front desk waits for delivery rights before it launches.")
		}
		return "waiting for delivery rights"
	}
	if !k.credential.Delivering() && k.desk != nil && k.desk.LiveSessionExists() {
		return "a project.work session started from the desk panel is live; launching when it ends"
	}
	return ""
}

func (s *frontDeskSpec) Overlay() (map[string]string, error) {
	return s.keeper.credential.LaunchOverlay()
}

func (s *frontDeskSpec) RestartsOnCredentialChange() bool {
	return s.keeper.credential.PerSessionMode()
}

func (s *frontDeskSpec) PreferredResume() string {
	s.keeper.mu.RLock()
	d := s.keeper.desired
	s.keeper.mu.RUnlock()
	if d == nil || d.ResumeSessionID == nil {
		return ""
	}
	return *d.ResumeSessionID
}

func (s *frontDeskSpec) Request(resumeSessionID string, overlay map[string]string) codingagents.AgentLaunchRequest {
	return codingagents.AgentLaunchRequest{
		Scope:           codingagents.AgentMcpScopeRepository,
		Surface:         FrontDeskSurface,
		Mode:            codingagents.AgentLaunchModeInteractive,
		ResumeSessionID: resumeSessionID,
		Environment:     maps.Clone(overlay),
	}
}

func (s *frontDeskSpec) Launched(resumedSessionID, reason string) {
	if resumedSessionID == "" {
		return
	}
	s.keeper.mu.RLock()
	inbox := s.keeper.inbox
	s.keeper.mu.RUnlock()
	if inbox != nil {
		inbox(InterruptedPrompt(reason))
	}
}

func (s *frontDeskSpec) RecordedSession() string {
	return s.keeper.record.Read()
}

func (s *frontDeskSpec) RecordSession(sessionID string) {
	s.keeper.record.Write(sessionID)
}

// TranscriptExists checks whether sessionID's transcript exists on the shared credential volume.
func TranscriptExists(claudeMount string, cmd *commands.Command, sessionID string) bool {
	return codingagents.TranscriptExistsForCommand(claudeMount, cmd, sessionID)
}

// Compile-time check that ClaudeTokenPreflight.EnsureFresh accepts context.Context.
var _ func(*ClaudeTokenPreflight, context.Context) TokenOutcome = (*ClaudeTokenPreflight).EnsureFresh
