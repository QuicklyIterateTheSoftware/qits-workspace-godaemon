package projectmode

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

type syncScheduler struct {
	mu    sync.Mutex
	tasks []scheduledTask
}

type scheduledTask struct {
	delay time.Duration
	fn    func()
}

func (s *syncScheduler) Schedule(step func(), delay time.Duration) {
	s.mu.Lock()
	s.tasks = append(s.tasks, scheduledTask{delay: delay, fn: step})
	s.mu.Unlock()
}

func (s *syncScheduler) Shutdown() {}

func (s *syncScheduler) drainImmediate() {
	for {
		s.mu.Lock()
		idx := -1
		for i, t := range s.tasks {
			if t.delay <= 0 {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			return
		}
		fn := s.tasks[idx].fn
		s.tasks = append(s.tasks[:idx], s.tasks[idx+1:]...)
		s.mu.Unlock()
		fn()
	}
}

func (s *syncScheduler) runNext() bool {
	s.mu.Lock()
	if len(s.tasks) == 0 {
		s.mu.Unlock()
		return false
	}
	fn := s.tasks[0].fn
	s.tasks = s.tasks[1:]
	s.mu.Unlock()
	fn()
	return true
}

func (s *syncScheduler) lastDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tasks) == 0 {
		return -1
	}
	return s.tasks[len(s.tasks)-1].delay
}

type fakeDesk struct {
	mu                sync.Mutex
	refreshed         int
	liveExists        bool
	transcripts       map[string]bool
	commands          map[string]commands.Command
	launched          []codingagents.AgentLaunchRequest
	terminated        []string
	entityUpdates     []string
	forgottenEntities []string
	nextErr           error
	nextSeq           int
}

func newFakeDesk() *fakeDesk {
	return &fakeDesk{
		transcripts: map[string]bool{},
		commands:    map[string]commands.Command{},
	}
}

func (d *fakeDesk) RefreshCredentials() {
	d.mu.Lock()
	d.refreshed++
	d.mu.Unlock()
}

func (d *fakeDesk) Launch(req codingagents.AgentLaunchRequest) (commands.Command, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nextErr != nil {
		err := d.nextErr
		d.nextErr = nil
		return commands.Command{}, err
	}
	d.nextSeq++
	id := "cmd-" + itoa(d.nextSeq)
	d.launched = append(d.launched, req)
	cmd := commands.NewRunningCommand(id, commands.CommandKindTerminal, "main", "abc", "", "Claude", "", true, "CLAUDE", req.Surface.Key(), "", time.Now().UTC())
	if req.ResumeSessionID != "" {
		cmd = cmd.WithSession(commands.AgentSessionRef{SessionID: req.ResumeSessionID, Source: commands.AgentSessionSourceResumed, RecordedAt: time.Now().UTC()})
	}
	d.commands[id] = cmd
	return cmd, nil
}

func (d *fakeDesk) Find(commandID string) (commands.Command, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.commands[commandID]
	return c, ok
}

func (d *fakeDesk) TranscriptExists(_ *commands.Command, sessionID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.transcripts[sessionID]
}

func (d *fakeDesk) Terminate(commandID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.terminated = append(d.terminated, commandID)
	if c, ok := d.commands[commandID]; ok {
		d.commands[commandID] = c.Finished(commands.CommandStatusTerminated, 0, time.Now().UTC())
		return true
	}
	return false
}

func (d *fakeDesk) SetEntity(key, qualifiedID string, facts codingagents.EntityFacts) {
	d.mu.Lock()
	d.entityUpdates = append(d.entityUpdates, key+":"+qualifiedID+":"+facts.Title)
	d.mu.Unlock()
}

func (d *fakeDesk) ForgetEntity(key string) {
	d.mu.Lock()
	d.forgottenEntities = append(d.forgottenEntities, key)
	d.mu.Unlock()
}

func (d *fakeDesk) LiveSessionExists() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.liveExists
}

type fakeDeskSession struct {
	mu       sync.Mutex
	running  map[string]bool
	states   map[string]string
	drafts   map[string]bool
	sent     []string
	submits  []string
}

func newFakeDeskSession() *fakeDeskSession {
	return &fakeDeskSession{
		running: map[string]bool{},
		states:  map[string]string{},
		drafts:  map[string]bool{},
	}
}

func (s *fakeDeskSession) Running(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[id]
}

func (s *fakeDeskSession) ActivityState(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[id]
	return st, ok
}

func (s *fakeDeskSession) Send(id, text string) commands.GuardedInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running[id] {
		return commands.GuardedInputNotRunning
	}
	if s.drafts[id] {
		return commands.GuardedInputHeldForDraft
	}
	s.sent = append(s.sent, id+":"+text)
	return commands.GuardedInputWritten
}

func (s *fakeDeskSession) Submit(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running[id] {
		return false
	}
	s.submits = append(s.submits, id)
	return true
}

func (s *fakeDeskSession) HasDraft(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drafts[id]
}

func TestSessionCredentialStoreGraceLegacyAndPerSession(t *testing.T) {
	now := int64(1000)
	store := NewSessionCredentialStore(
		func() string { return "own-tok" },
		func() string { return "own-sub" },
		func() int64 { return now },
	)
	store.OpenWindow(20 * time.Second)

	// Inside grace window: awaiting.
	if _, err := store.OverlayFor(DeskAgentsKey, nil); err == nil {
		t.Fatalf("expected awaiting error")
	} else {
		var awaitErr *AwaitingSessionCredentialsError
		if !errors.As(err, &awaitErr) {
			t.Fatalf("expected AwaitingSessionCredentialsError, got %T", err)
		}
	}

	// First connection restarts the grace window.
	now = 15000
	store.ConnectionOpened()
	now = 30000
	if !store.Awaiting() {
		t.Fatalf("expected grace window restarted on first connect")
	}

	// After grace passes: legacy mode uses own token.
	now = 40000
	overlay, err := store.OverlayFor(DeskAgentsKey, nil)
	if err != nil || overlay["QITS_TOKEN"] != "own-tok" {
		t.Fatalf("expected legacy own token, got %v, %v", overlay, err)
	}
	// PerSessionOverlayFor fails closed even in legacy mode.
	if _, err := store.PerSessionOverlayFor("entity-1"); err == nil {
		t.Fatalf("expected missing credential in legacy for PerSessionOverlayFor")
	}

	// First sessionCredentials frame flips permanently to per-session mode.
	store.Replace(SessionCredentials{Credentials: []Credential{
		{Key: FrontDeskKey, Token: "fd-tok", Subject: "fd-sub"},
		{Key: "empty", Token: "   ", Subject: "ignored"},
	}})
	if !store.PerSessionMode() {
		t.Fatalf("expected per-session mode")
	}
	if _, ok := store.Find("empty"); ok {
		t.Fatalf("blank token entry must be ignored")
	}
	fdOverlay, err := store.OverlayFor(FrontDeskKey, nil)
	if err != nil || fdOverlay["QITS_TOKEN"] != "fd-tok" {
		t.Fatalf("expected fd-tok, got %v, %v", fdOverlay, err)
	}
	if _, err := store.OverlayFor(DeskAgentsKey, nil); err == nil {
		t.Fatalf("missing key in per-session mode must fail closed")
	}
}

func TestFrontDeskKeeperPreflightResumeCredentialChangeAndSignIn(t *testing.T) {
	now := int64(1000)
	creds := NewSessionCredentialStore(func() string { return "own" }, func() string { return "own-s" }, func() int64 { return now })
	creds.Replace(SessionCredentials{Credentials: []Credential{
		{Key: FrontDeskKey, Token: "tok-v1", Subject: "sub-1"},
	}})

	desk := newFakeDesk()
	desk.transcripts["prev-sess-1"] = true

	sched := &syncScheduler{}
	var messages []Message
	var resumes []string

	recordPath := filepath.Join(t.TempDir(), "front-desk.session")
	record := NewSessionRecordAt(recordPath)
	record.Write("prev-sess-1")

	cred := NewFrontDeskCredential(DeliverySettings{}, creds, "proj-1")
	fk := NewFrontDeskKeeper(
		LifecycleAlwaysOn,
		cred,
		desk,
		SessionTiming{InitialBackoff: 5 * time.Second, MaxBackoff: 30 * time.Second, ResetAfter: 60 * time.Second, NotSignedInRetry: 300 * time.Second, Poll: 2 * time.Second},
		sched,
		func() int64 { return now },
		func(m Message) { messages = append(messages, m) },
		record,
	)
	fk.PromptResumesTo(func(text string) { resumes = append(resumes, text) })
	fk.Start()
	sched.drainImmediate()

	if desk.refreshed != 1 {
		t.Fatalf("expected token preflight before launch, got %d", desk.refreshed)
	}
	if len(desk.launched) != 1 || desk.launched[0].ResumeSessionID != "prev-sess-1" {
		t.Fatalf("expected resume of prev-sess-1, got %+v", desk.launched)
	}
	if desk.launched[0].Environment[DeskProjectEnv] != "proj-1" {
		t.Fatalf("expected QITS_DESK_PROJECT=proj-1, got %v", desk.launched[0].Environment)
	}
	if len(resumes) != 1 || !strings.Contains(resumes[0], DeskBriefInstruction) {
		t.Fatalf("expected interrupted prompt with DeskBrief, got %v", resumes)
	}

	// Rotate credential: next poll terminates running desk and relaunches immediately onto tok-v2.
	creds.Replace(SessionCredentials{Credentials: []Credential{
		{Key: FrontDeskKey, Token: "tok-v2", Subject: "sub-2"},
	}})
	sched.runNext() // poll detects credential change and terminates cmd-1
	if len(desk.terminated) != 1 || desk.terminated[0] != "cmd-1" {
		t.Fatalf("expected cmd-1 terminated on credential change, got %v", desk.terminated)
	}
	sched.runNext() // poll sees exited cmd-1, schedules attempt with delay 0
	if sched.lastDelay() != 0 {
		t.Fatalf("expected immediate relaunch (delay 0) after credential change, got %v", sched.lastDelay())
	}
	sched.drainImmediate()
	if len(desk.launched) != 2 || desk.launched[1].Environment["QITS_TOKEN"] != "tok-v2" {
		t.Fatalf("expected relaunch with tok-v2, got %+v", desk.launched)
	}

	// Not signed in retries after NotSignedInRetry (5 min) with WARN DaemonLog.
	desk.Terminate("cmd-2")
	desk.nextErr = codingagents.NewAgentNotSignedInError(codingagents.AgentTypeClaude)
	sched.runNext() // poll sees exited cmd-2
	sched.runNext() // attempt fails not-signed-in
	if sched.lastDelay() != 300*time.Second {
		t.Fatalf("expected 5min retry on not-signed-in, got %v", sched.lastDelay())
	}
	foundWarn := false
	for _, m := range messages {
		if dl, ok := m.(DaemonLog); ok && dl.Level == "WARN" && strings.Contains(dl.Message, "not signed in") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected WARN DaemonLog for not signed in")
	}
}

func TestFrontDeskInboxDraftGuardQueueAndTurnCheck(t *testing.T) {
	now := int64(1_700_000_000_000)
	keptID := "fd-1"
	sess := newFakeDeskSession()
	sess.running[keptID] = true
	sess.states[keptID] = AgentStateIdle
	sess.drafts[keptID] = true

	sched := &syncScheduler{}
	var transcript []string

	inbox := NewFrontDeskInbox(
		func() (string, bool) { return keptID, true },
		sess,
		func(string) []string { return transcript },
		sched,
		func() int64 { return now },
	)

	// Human has an unsent draft: prompt MUST queue rather than clobbering it!
	out1 := inbox.Prompt("first queued turn")
	if out1.Kind != PromptQueued || out1.Position == nil || *out1.Position != 1 {
		t.Fatalf("expected queued at pos 1 due to draft, got %+v", out1)
	}
	if len(sess.sent) != 0 {
		t.Fatalf("must not write while human holds draft: %v", sess.sent)
	}

	// Clearing the draft + IDLE hook flushes exactly one queued turn.
	sess.drafts[keptID] = false
	inbox.OnActivity(keptID, AgentStateIdle)
	sched.drainImmediate()
	if len(sess.sent) != 1 || sess.sent[0] != "fd-1:first queued turn" {
		t.Fatalf("expected queued turn flushed, got %v", sess.sent)
	}

	// While awaiting Start hook within grace window, second turn queues instead of concatenating.
	out2 := inbox.Prompt("second turn marker-xyz")
	if out2.Kind != PromptQueued || out2.Position == nil || *out2.Position != 1 {
		t.Fatalf("expected second turn queued while first awaits UserPromptSubmit, got %+v", out2)
	}

	// Turn reports queued=true while still in queue.
	turn, ok := inbox.Turn("marker-xyz", "")
	if !ok || !turn.Queued || turn.TakenAt != nil {
		t.Fatalf("expected queued turn before transcript entry, got %+v (%v)", turn, ok)
	}

	// After grace window elapses with no hook and no transcript prompt, ONE lone Enter is pressed
	// when FlushOne runs (e.g. on the next IDLE hook).
	now += FrontDeskStartGrace.Milliseconds() + 100
	inbox.FlushOne()
	if !inbox.Pending() {
		t.Fatalf("expected still pending after lone Enter")
	}
	if len(sess.submits) != 1 || sess.submits[0] != keptID {
		t.Fatalf("expected one lone Enter pressed after grace, got %v", sess.submits)
	}

	// Once UserPromptSubmit arrives, typedAt clears and next IDLE flushes second turn.
	inbox.OnActivity(keptID, AgentStateBusy)
	inbox.OnActivity(keptID, AgentStateIdle)
	sched.drainImmediate()
	if len(sess.sent) != 2 || sess.sent[1] != "fd-1:second turn marker-xyz" {
		t.Fatalf("expected second turn flushed after BUSY->IDLE, got %v", sess.sent)
	}

	// Transcript parsing ignores tool_result/meta/sidechain and joins assistant text blocks.
	transcript = []string{
		`{"type":"user","timestamp":"2026-10-01T12:00:00.000Z","sessionId":"s-1","message":{"content":"second turn marker-xyz"}}`,
		`{"type":"user","isMeta":true,"message":{"content":"meta ignored"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"sidechain ignored"}]}}`,
		`{"type":"assistant","timestamp":"2026-10-01T12:00:05.000Z","sessionId":"s-1","message":{"content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Part one."},{"type":"text","text":"Part two."}]}}`,
	}
	ans, ok := inbox.LastAnswer()
	if !ok || ans.Text == nil || *ans.Text != "Part one.\n\nPart two." {
		t.Fatalf("unexpected answer: %+v (%v)", ans, ok)
	}
	turn2, ok := inbox.Turn("marker-xyz", "")
	if !ok || turn2.TakenAt == nil || *turn2.TakenAt != "2026-10-01T12:00:00.000Z" || turn2.Queued {
		t.Fatalf("unexpected taken turn: %+v (%v)", turn2, ok)
	}
}

func TestSessionKeeperNamedAgentsQueueWhileStartingAndEntityRename(t *testing.T) {
	creds := NewSessionCredentialStore(nil, nil, nil)
	creds.Replace(SessionCredentials{Credentials: []Credential{
		{Key: "agent:ui-builder", Token: "ui-tok", Subject: "ui-sub"},
		{Key: "entity-1", Token: "e1-tok", Subject: "e1-sub"},
	}})
	desk := newFakeDesk()
	sched := &syncScheduler{}
	var reports []SessionReport
	sk := NewSessionKeeper(nil, creds, desk, DefaultSessionTiming, sched, nil, func(m Message) {
		if r, ok := m.(SessionReport); ok {
			reports = append(reports, r)
		}
	}, nil)

	surface := "project.ui-builder"
	epicSurface := "epic.chat"
	qid := "qits-42"
	title1 := "Old Title"
	title2 := "New Title"

	// Apply before Start: wanted keys report STARTING ("waiting for the checkout").
	sk.Apply(Sessions{Sessions: []Session{
		{Key: "agent:ui-builder", Surface: &surface, State: DesiredRunning},
		{Key: "entity-1", Surface: &epicSurface, State: DesiredRunning, Entity: &Entity{QualifiedID: &qid, Title: &title1}},
	}})
	sched.drainImmediate()

	if len(reports) == 0 {
		t.Fatalf("expected initial SessionReport")
	}
	agents := sk.NamedAgents()
	if len(agents) != 1 || agents[0].Name != "ui-builder" || agents[0].State != ReportedStarting {
		t.Fatalf("expected ui-builder STARTING, got %+v", agents)
	}

	// NamedAgentHost queues prompt while agent is STARTING (instead of 409 NO_DESK).
	sess := newFakeDeskSession()
	host := NewNamedAgentHost(sk.NamedAgents, sess, nil, sched, nil)
	out, ok := host.Prompt("ui-builder", "Pitch a calmer header.")
	if !ok || out.Kind != PromptQueued || out.Position == nil || *out.Position != 1 {
		t.Fatalf("expected named agent prompt queued while STARTING, got %+v (%v)", out, ok)
	}
	if _, ok := host.Prompt("unknown-agent", "hi"); ok {
		t.Fatalf("expected unknown named agent to return ok=false")
	}

	// Start launches both ladders and updates reports.
	sk.Start()
	sched.drainImmediate()
	if len(desk.launched) != 2 {
		t.Fatalf("expected 2 launches, got %d", len(desk.launched))
	}

	// Changing entity title renames running entity session in place.
	sk.Apply(Sessions{Sessions: []Session{
		{Key: "agent:ui-builder", Surface: &surface, State: DesiredRunning},
		{Key: "entity-1", Surface: &epicSurface, State: DesiredRunning, Entity: &Entity{QualifiedID: &qid, Title: &title2}},
	}})
	sched.drainImmediate()
	if len(desk.entityUpdates) != 1 || !strings.Contains(desk.entityUpdates[0], "New Title") {
		t.Fatalf("expected entity rename to New Title, got %v", desk.entityUpdates)
	}

	// Dropping entity-1 forgets it and terminates its session.
	sk.Apply(Sessions{Sessions: []Session{
		{Key: "agent:ui-builder", Surface: &surface, State: DesiredRunning},
	}})
	sched.drainImmediate()
	if len(desk.forgottenEntities) != 1 || desk.forgottenEntities[0] != "entity-1" {
		t.Fatalf("expected entity-1 forgotten, got %v", desk.forgottenEntities)
	}
}
