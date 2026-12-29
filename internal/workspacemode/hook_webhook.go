package workspacemode

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

// Hook webhook defaults matching Java's HookWebhook.
const HooksPath = httpapi.HooksPath

type graceEntry struct {
	timer *time.Timer
}

type stopVerdict struct {
	awaitingNow           *bool
	grace                 time.Duration
	clearsInFlightOnExpir bool
}

// HookWebhook receives coding-agent lifecycle hook POSTs on loopback
// (POST /hooks/claude-code?commandId=<id>), tracks per-command activity state,
// awaitingInput, backgroundWork, and grace timers, and relays AgentActivity
// frames over the control socket.
//
// 1:1 port of Java's HookWebhook.
type HookWebhook struct {
	port                 int
	send                 func(Message)
	onHook               func(commandID string, hook HarnessHook) HookAnswer
	onActivity           func(commandID, state string)
	backgroundShellGrace time.Duration
	backgroundWorkGrace  time.Duration
	stoppedByDaemon      func(commandID string) bool
	isClaude             func(commandID string) bool
	now                  func() time.Time
	logger               *slog.Logger
	launches             http.HandlerFunc

	// frames is held from the change of a command's last frame until it is sent, so that no older frame is
	// sent after a newer one. It is taken before mu, and send must not come back here.
	frames sync.Mutex

	mu                  sync.Mutex
	lastByCommand       map[string]AgentActivity
	seenCommands        map[string]struct{}
	hookSeq             map[string]uint64
	graceTimers         map[string]*graceEntry
	backgroundByCommand map[string]struct{}
	agyCalls            map[agyConversation]map[string]struct{} // running calls that may open a dialog
	agySubagents        map[agyConversation]struct{}            // those that work, as their hooks tell
	agySubagentEnded    map[string]time.Time                    // when a command's last one did
	agySettle           time.Duration
	limits              harnessLimits
	closed              bool
	seq                 uint64

	server *httpapi.Server
}

// HookWebhookOptions configures optional overrides for HookWebhook.
type HookWebhookOptions struct {
	Port int
	Send func(Message)
	// OnHook hears each hook once, before the harness gets its answer, which is what it returns.
	OnHook               func(commandID string, hook HarnessHook) HookAnswer
	OnActivity           func(commandID, state string)
	BackgroundShellGrace time.Duration
	BackgroundWorkGrace  time.Duration
	StoppedByDaemon      func(commandID string) bool
	// IsClaude reports whether commandID is a Claude Code harness. When nil, the hook payload's
	// field style decides (camelCase hookEventName/conversationId indicates Antigravity).
	IsClaude func(commandID string) bool
	Now      func() time.Time
	Logger   *slog.Logger
	// Launches serves the registration of programs for telemetry; none when nil.
	Launches http.HandlerFunc
}

// HarnessHook is one hook as the harness sent it. AgentID is the subagent that it is about, "" for the
// main conversation.
type HarnessHook struct {
	Event, AgentID, Source, Notification, Prompt string
	PromptID                                     string // the running turn's one for a prompt that is only queued
	Title                                        string // the session's own one, not one that Claude Code made up
	TranscriptPath                               string
	At                                           time.Time

	// What a Stop tells of the background work. Subagents: one may still run. Unwatched: something
	// runs whose dialogs no hook announces, or the hook does not say what runs.
	Subagents, Unwatched bool
	// Background: anything may still run, whatever it is and however long it does, or the hook does not say.
	Background bool

	// Limited: the harness waits for the reset of a usage limit. Resumed: with this hook it goes on after one.
	Limited, Resumed bool
	// Failed: the turn ended with an error that names no quota, and may be a usage limit all the same.
	Failed bool
}

// HookAnswer is what the answer to a UserPromptSubmit tells Claude Code. The zero value is an empty answer.
type HookAnswer struct {
	Title   string // the session's new title
	Context string // added to the prompt, for the model
	Notice  string // one line for the person at the terminal
}

// raw is the answer as Claude Code reads it, nil for an empty one. A text that is no JSON would become a
// part of the prompt.
func (a HookAnswer) raw(event string) []byte {
	if a == (HookAnswer{}) {
		return nil
	}
	type output struct {
		HookEventName     string `json:"hookEventName"`
		SessionTitle      string `json:"sessionTitle,omitempty"`
		AdditionalContext string `json:"additionalContext,omitempty"`
	}
	raw, err := json.Marshal(struct {
		HookSpecificOutput output `json:"hookSpecificOutput"`
		SystemMessage      string `json:"systemMessage,omitempty"`
	}{output{event, a.Title, a.Context}, a.Notice})
	if err != nil {
		return nil
	}
	return raw
}

func (h *HookWebhook) isClaudeCommand(commandID string, body map[string]json.RawMessage) bool {
	if h.isClaude != nil {
		return h.isClaude(commandID)
	}
	return !isAgyPayload(body)
}

func isAgyPayload(body map[string]json.RawMessage) bool {
	if len(body) == 0 {
		return false
	}
	_, hasSnakeEvent := body["hook_event_name"]
	_, hasSnakeSession := body["session_id"]
	if hasSnakeEvent || hasSnakeSession {
		return false
	}
	_, hasCamelEvent := body["hookEventName"]
	_, hasCamelConv := body["conversationId"]
	return hasCamelEvent || hasCamelConv
}

// toolRuns is the HarnessHook.Event of a call that opens no dialog and is told only because it runs.
const toolRuns = "ToolRuns"

// toolOfMain reports whether the hook tells of a tool call of Claude Code's main conversation.
func toolOfMain(event string, body map[string]json.RawMessage, claude bool) bool {
	return claude && (event == "PreToolUse" || event == "PostToolBatch") && rawJSONString(body, "agent_id") == ""
}

func (h *HookWebhook) harnessHook(event string, body map[string]json.RawMessage, claude bool) HarnessHook {
	if claude && event == "PreToolUse" && rawJSONString(body, "tool_name") == "Bash" {
		event = toolRuns
	}
	return HarnessHook{
		Event:          event,
		AgentID:        rawJSONString(body, "agent_id"),
		Source:         rawJSONString(body, "source"),
		Notification:   rawJSONString(body, "notification_type"),
		Prompt:         cmp.Or(rawJSONString(body, "prompt"), rawJSONString(body, "lastUserInput")),
		PromptID:       rawJSONString(body, "prompt_id"),
		Title:          rawJSONString(body, "session_title"),
		TranscriptPath: cmp.Or(rawJSONString(body, "transcript_path"), rawJSONString(body, "transcriptPath")),
		At:             h.now(),
		Subagents:      claude && mayHaveBackgroundAgent(body) || !claude && agyBackground(body),
		Unwatched:      claude && unwatchedBackground(body),
		Background:     claude && !nothingInBackground(body) || !claude && string(body["fullyIdle"]) != "true",
	}
}

// NewHookWebhook constructs a HookWebhook using opts.
func NewHookWebhook(opts HookWebhookOptions) *HookWebhook {
	port := opts.Port
	if port == 0 {
		port = httpapi.DefaultHooksPort
	}
	shellGrace := opts.BackgroundShellGrace
	if shellGrace <= 0 {
		shellGrace = DefaultBackgroundShellGrace
	}
	workGrace := opts.BackgroundWorkGrace
	if workGrace <= 0 {
		workGrace = DefaultBackgroundWorkGrace
	}
	send := opts.Send
	if send == nil {
		send = func(Message) {}
	}
	stopped := opts.StoppedByDaemon
	if stopped == nil {
		stopped = func(string) bool { return false }
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &HookWebhook{
		port:                 port,
		send:                 send,
		onHook:               opts.OnHook,
		onActivity:           opts.OnActivity,
		backgroundShellGrace: shellGrace,
		backgroundWorkGrace:  workGrace,
		stoppedByDaemon:      stopped,
		isClaude:             opts.IsClaude,
		now:                  now,
		logger:               logger,
		launches:             opts.Launches,
		lastByCommand:        make(map[string]AgentActivity),
		seenCommands:         make(map[string]struct{}),
		hookSeq:              make(map[string]uint64),
		graceTimers:          make(map[string]*graceEntry),
		backgroundByCommand:  make(map[string]struct{}),
		agyCalls:             make(map[agyConversation]map[string]struct{}),
		agySubagents:         make(map[agyConversation]struct{}),
		agySubagentEnded:     make(map[string]time.Time),
		agySettle:            agySettleTime,
		limits:               newHarnessLimits(),
	}
}

// Start binds and starts the loopback hook HTTP server.
func (h *HookWebhook) Start() error {
	srv, err := httpapi.NewHooksServer(httpapi.HooksConfig{Port: h.port, Launches: h.launches}, h.HandleRaw)
	if err != nil {
		return err
	}
	if err := srv.Start(); err != nil {
		return err
	}
	h.mu.Lock()
	h.server = srv
	h.mu.Unlock()
	h.logger.Info("workspace-daemon hook webhook listening", "addr", srv.Addr())
	return nil
}

// Port returns the bound TCP port, or 0 if not yet started.
func (h *HookWebhook) Port() int {
	h.mu.Lock()
	srv := h.server
	h.mu.Unlock()
	if srv == nil {
		return 0
	}
	return srv.Port()
}

// HandleRaw parses a raw JSON hook webhook body and dispatches it to Handle. It returns the answer for the
// harness, nil for an empty one.
func (h *HookWebhook) HandleRaw(commandID string, raw []byte) []byte {
	body := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			h.logger.Debug("workspace-daemon dropped an undecodable hook payload", "err", err)
			return nil
		}
		if body == nil {
			body = map[string]json.RawMessage{}
		}
	}
	hookEvent := rawJSONString(body, "hook_event_name")
	if hookEvent == "" {
		hookEvent = rawJSONString(body, "hookEventName")
	}
	return h.Handle(hookEvent, body, commandID).raw(hookEvent)
}

// Handle maps one hook event payload to an AgentActivity frame and relays it. It returns the
// answer for the harness.
func (h *HookWebhook) Handle(hookEvent string, body map[string]json.RawMessage, commandID string) HookAnswer {
	if !isJavaBlank(commandID) && isAgyPayload(body) && h.observeAgy(hookEvent, body, commandID) {
		return HookAnswer{}
	}
	_, answer := h.handle(hookEvent, body, commandID, false)
	return answer
}

// SyntheticSessionStart emits an IDLE SessionStart frame for commandID only if no hook has been
// seen for commandID yet. Used for harnesses like Antigravity whose SessionStart does not fire
// until the first model invocation (or at all on --conversation resume). It changes only the state
// that is shown: the harness may show a sign-in dialog, so it allows no typing and OnHook does not
// hear it (qits-5269).
func (h *HookWebhook) SyntheticSessionStart(commandID, sessionID string) bool {
	body := map[string]json.RawMessage{
		"source": json.RawMessage(`"startup"`),
	}
	if !isJavaBlank(sessionID) {
		if raw, err := json.Marshal(sessionID); err == nil {
			body["session_id"] = raw
		}
	}
	handled, _ := h.handle("SessionStart", body, commandID, true)
	return handled
}

func (h *HookWebhook) handle(hookEvent string, body map[string]json.RawMessage, commandID string, synthetic bool) (handled bool, answer HookAnswer) {
	if isJavaBlank(commandID) {
		return false, answer
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return false, answer
	}
	if synthetic {
		if _, seen := h.seenCommands[commandID]; seen {
			h.mu.Unlock()
			return false, answer
		}
	} else {
		h.hookSeq[commandID]++
	}
	if hookEvent != "" {
		h.seenCommands[commandID] = struct{}{}
	}
	h.mu.Unlock()

	claude := h.isClaudeCommand(commandID, body)
	resumed, onError := h.observeLimit(hookEvent, body, commandID, claude)
	if h.onHook != nil && !synthetic {
		hook := h.harnessHook(hookEvent, body, claude)
		hook.Limited, hook.Resumed, hook.Failed = h.limitedNow(commandID), resumed, onError
		answer = h.onHook(commandID, hook)
	}
	state := mapHookState(hookEvent)
	if quotaNotice(hookEvent, body) {
		if !resumed {
			return true, answer
		}
		state = StateBusy
	}
	// After a check of its goal that says "not yet", Claude Code works on without a UserPromptSubmit (qits-5771).
	goesOn := toolOfMain(hookEvent, body, claude) && h.restsNow(commandID)
	if goesOn {
		state = StateBusy
	}
	if state == "" {
		return true, answer
	}
	// A compaction also happens in the middle of a turn, and no other hook of that turn says BUSY
	// again: read as IDLE, the agent's container is replaced while it works (qits-5433).
	if hookEvent == "SessionStart" && rawJSONString(body, "source") == "compact" {
		return true, answer
	}

	var toSend *AgentActivity
	var forwardState string

	h.frames.Lock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.frames.Unlock()
		return false, answer
	}
	if hookEvent != "Notification" || resumed {
		h.cancelGraceLocked(commandID)
	}
	// A StopFailure ends the turn on an API error. It carries no task list (qits-4745).
	failed := hookEvent == "StopFailure"
	isStop := hookEvent == "Stop" || failed
	var verdict stopVerdict
	if isStop && !failed && !claude && agyBackground(body) {
		// Its subagents or background commands go on, as after a Stop of Claude Code that lists some (qits-5626).
		verdict = h.agyStopVerdictLocked(commandID)
		h.backgroundByCommand[commandID] = struct{}{}
	} else if failed || (isStop && !claude) {
		// Other harnesses (Antigravity, Kimi) list no background_tasks/session_crons on Stop; when it fires
		// without agyBackground their execution loop has ended and the prompt awaits input.
		verdict.awaitingNow = boolPtr(true)
		delete(h.backgroundByCommand, commandID)
	} else if isStop {
		verdict = h.computeStopVerdict(body)
		if verdict.grace > 0 {
			h.backgroundByCommand[commandID] = struct{}{}
		} else {
			delete(h.backgroundByCommand, commandID)
		}
	} else if hookEvent == "UserPromptSubmit" || hookEvent == "PreInvocation" || resumed || goesOn || state == StateEnded {
		delete(h.backgroundByCommand, commandID)
	}

	// Hold Stop only while stored state is WAITING *and* awaitingInput is explicitly true
	// (permission_prompt / elicitation_dialog) *and* a background agent may still run: only its
	// dialog can be open after the main turn ended (qits-4736). An idle_prompt Notification
	// carries nil awaitingInput and must NOT hold a subsequent Stop (qits-1511).
	current, hasCurrent := h.lastByCommand[commandID]
	if isStop && hasCurrent && claude && mayHaveBackgroundAgent(body) &&
		V(current.State) == StateWaiting &&
		current.AwaitingInput != nil && *current.AwaitingInput {
		forwardState = V(current.State)
		if verdict.grace > 0 {
			h.armGraceLocked(commandID, verdict.grace, verdict.clearsInFlightOnExpir)
		}
		limit := h.limits.of(commandID)
		moved := (limit == nil) != (current.UsageLimit == nil)
		if moved { // the dialog stays, and so does the rest of its frame
			h.seq++
			current.Seq, current.At, current.UsageLimit = h.seq, h.now().UnixMilli(), limit
			h.lastByCommand[commandID] = current
		}
		h.mu.Unlock()
		if moved {
			h.send(current)
		}
		h.frames.Unlock()
		h.forward(commandID, forwardState)
		return true, answer
	}

	var awaiting *bool
	if isStop {
		awaiting = verdict.awaitingNow
	} else if resumed || goesOn {
		awaiting = boolPtr(false)
	} else {
		awaiting = h.awaitingInputFor(hookEvent, body, commandID)
	}
	_, bg := h.backgroundByCommand[commandID]
	h.seq++
	sessionID := optJSONString(body, "session_id")
	if sessionID == nil {
		sessionID = optJSONString(body, "conversationId")
	}
	transcriptPath := optJSONString(body, "transcript_path")
	if transcriptPath == nil {
		transcriptPath = optJSONString(body, "transcriptPath")
	}
	activity := AgentActivity{
		Seq:            h.seq,
		CommandID:      S(commandID),
		SessionID:      sessionID,
		State:          S(state),
		HookEvent:      S(hookEvent),
		Source:         optJSONString(body, "source"),
		TranscriptPath: transcriptPath,
		At:             h.now().UnixMilli(),
		AwaitingInput:  awaiting,
		BackgroundWork: boolPtr(bg),
		Synthetic:      synthetic,
		UsageLimit:     h.limits.of(commandID),
		StoppedOnError: onError,
		PromptID:       rawJSONString(body, "prompt_id"),
	}
	if hookEvent == "UserPromptSubmit" || hookEvent == "PreInvocation" {
		activity.Prompt = rawJSONString(body, "prompt")
		if activity.Prompt == "" {
			activity.Prompt = rawJSONString(body, "lastUserInput")
		}
	}
	if hookEvent == "Notification" {
		activity.Notification = rawJSONString(body, "notification_type")
	}
	if state == StateEnded {
		delete(h.lastByCommand, commandID)
		delete(h.seenCommands, commandID)
		delete(h.hookSeq, commandID)
	} else {
		h.lastByCommand[commandID] = activity
	}
	toSend = &activity
	forwardState = state
	if verdict.grace > 0 {
		h.armGraceLocked(commandID, verdict.grace, verdict.clearsInFlightOnExpir)
	}
	h.mu.Unlock()

	h.send(*toSend)
	h.frames.Unlock()
	h.forward(commandID, forwardState)
	return true, answer
}

// restsNow reports whether the command's last frame says that its turn has ended, and that no dialog is open.
func (h *HookWebhook) restsNow(commandID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	last, ok := h.lastByCommand[commandID]
	return ok && (V(last.State) == StateIdle || V(last.State) == StateWaiting && (last.AwaitingInput == nil || !*last.AwaitingInput))
}

// Killed relays the terminal end of an agent that died without firing a hook.
func (h *HookWebhook) Killed(commandID, hookEvent string, exitCode int, message string) {
	if isJavaBlank(commandID) {
		return
	}
	h.frames.Lock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.frames.Unlock()
		return
	}
	h.cancelGraceLocked(commandID)
	delete(h.backgroundByCommand, commandID)
	last, hadLast := h.lastByCommand[commandID]
	delete(h.lastByCommand, commandID)
	delete(h.seenCommands, commandID)
	delete(h.hookSeq, commandID)
	h.limits.forget(commandID)
	maps.DeleteFunc(h.agyCalls, func(c agyConversation, _ map[string]struct{}) bool { return c.command == commandID })
	h.noAgySubagentsLocked(commandID)
	var sessionID, transcriptPath *string
	if hadLast {
		sessionID = last.SessionID
		transcriptPath = last.TranscriptPath
	}
	ec := exitCode
	msg := message
	_, bg := h.backgroundByCommand[commandID]
	activity := AgentActivity{
		CommandID:      S(commandID),
		SessionID:      sessionID,
		State:          S(StateEnded),
		HookEvent:      S(hookEvent),
		TranscriptPath: transcriptPath,
		At:             h.now().UnixMilli(),
		ExitCode:       &ec,
		Message:        &msg,
		AwaitingInput:  h.endVerdict(commandID),
		BackgroundWork: boolPtr(bg),
	}
	h.mu.Unlock()

	h.send(activity)
	h.frames.Unlock()
	h.forward(commandID, StateEnded)
}

// InFlight reports whether commandID's harness has work in flight according to its hooks.
func (h *HookWebhook) InFlight(commandID string) bool {
	if commandID == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, bg := h.backgroundByCommand[commandID]; bg {
		return true
	}
	last, ok := h.lastByCommand[commandID]
	if !ok {
		return false
	}
	return V(last.State) == StateBusy || (last.AwaitingInput != nil && !*last.AwaitingInput)
}

// BusySeq returns commandID's current hook sequence and true iff it is currently BUSY.
func (h *HookWebhook) BusySeq(commandID string) (uint64, bool) {
	if isJavaBlank(commandID) {
		return 0, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, false
	}
	last, ok := h.lastByCommand[commandID]
	if !ok || V(last.State) != StateBusy {
		return 0, false
	}
	return h.hookSeq[commandID], true
}

// InterruptIdle transitions a BUSY command to IDLE with HookEvent "Interrupt" iff no hook has
// started processing for commandID since expectedHookSeq.
func (h *HookWebhook) InterruptIdle(commandID string, expectedHookSeq uint64) bool {
	if isJavaBlank(commandID) {
		return false
	}
	h.frames.Lock()
	h.mu.Lock()
	last, ok := h.lastByCommand[commandID]
	if h.closed || !ok || h.hookSeq[commandID] != expectedHookSeq || V(last.State) != StateBusy {
		h.mu.Unlock()
		h.frames.Unlock()
		return false
	}
	h.cancelGraceLocked(commandID)
	delete(h.backgroundByCommand, commandID)
	h.seq++
	activity := AgentActivity{
		Seq:            h.seq,
		CommandID:      last.CommandID,
		SessionID:      last.SessionID,
		State:          S(StateIdle),
		HookEvent:      S("Interrupt"),
		Source:         last.Source,
		TranscriptPath: last.TranscriptPath,
		At:             h.now().UnixMilli(),
		AwaitingInput:  boolPtr(true),
		BackgroundWork: boolPtr(false),
		UsageLimit:     h.limits.of(commandID),
	}
	h.lastByCommand[commandID] = activity
	h.mu.Unlock()

	h.send(activity)
	h.frames.Unlock()
	h.forward(commandID, StateIdle)
	return true
}

// ReportCurrent replays the last known AgentActivity for every still-tracked command.
func (h *HookWebhook) ReportCurrent() {
	h.frames.Lock()
	defer h.frames.Unlock()
	h.mu.Lock()
	snapshot := make([]AgentActivity, 0, len(h.lastByCommand))
	for _, act := range h.lastByCommand {
		snapshot = append(snapshot, act)
	}
	h.mu.Unlock()
	for _, act := range snapshot {
		h.send(act)
	}
}

// Report sends commandID's last frame again: send adds to it what has changed since, such as a dialog.
func (h *HookWebhook) Report(commandID string) {
	h.frames.Lock()
	defer h.frames.Unlock()
	h.mu.Lock()
	last, ok := h.lastByCommand[commandID]
	ok = ok && !h.closed
	h.mu.Unlock()
	if ok {
		h.send(last)
	}
}

// Close cancels all pending grace timers and shuts down the HTTP server if started.
func (h *HookWebhook) Close() {
	h.mu.Lock()
	h.closed = true
	for id := range h.graceTimers {
		h.cancelGraceLocked(id)
	}
	srv := h.server
	h.server = nil
	h.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}
}

func (h *HookWebhook) armGraceLocked(commandID string, grace time.Duration, clearOnExpiry bool) {
	if grace < time.Millisecond {
		grace = time.Millisecond
	}
	entry := &graceEntry{}
	entry.timer = time.AfterFunc(grace, func() {
		h.graceExpired(commandID, entry, clearOnExpiry)
	})
	h.graceTimers[commandID] = entry
}

func (h *HookWebhook) cancelGraceLocked(commandID string) {
	entry, ok := h.graceTimers[commandID]
	if !ok {
		return
	}
	delete(h.graceTimers, commandID)
	if entry.timer != nil {
		entry.timer.Stop()
	}
}

func (h *HookWebhook) graceExpired(commandID string, entry *graceEntry, clearOnExpiry bool) {
	h.frames.Lock()
	defer h.frames.Unlock()
	h.mu.Lock()
	if h.closed || h.graceTimers[commandID] != entry {
		h.mu.Unlock()
		return
	}
	delete(h.graceTimers, commandID)
	if clearOnExpiry {
		delete(h.backgroundByCommand, commandID)
	}
	last, ok := h.lastByCommand[commandID]
	if !ok || (last.AwaitingInput != nil && *last.AwaitingInput) {
		h.mu.Unlock()
		return
	}
	_, bg := h.backgroundByCommand[commandID]
	h.seq++
	waiting := AgentActivity{
		Seq:            h.seq,
		CommandID:      last.CommandID,
		SessionID:      last.SessionID,
		State:          last.State,
		HookEvent:      S("Stop"),
		Source:         last.Source,
		TranscriptPath: last.TranscriptPath,
		At:             h.now().UnixMilli(),
		AwaitingInput:  boolPtr(true),
		BackgroundWork: boolPtr(bg),
		UsageLimit:     last.UsageLimit,
		StoppedOnError: last.StoppedOnError,
	}
	h.lastByCommand[commandID] = waiting
	h.mu.Unlock()

	h.send(waiting)
}

func (h *HookWebhook) forward(commandID, state string) {
	if h.onActivity == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			h.logger.Warn("workspace-daemon activity listener panicked", "reason", daemonlog.Panicked,
				"commandId", commandID, "panic", daemonlog.Panic(r))
		}
	}()
	h.onActivity(commandID, state)
}

func mapHookState(hookEvent string) string {
	switch hookEvent {
	case "SessionStart":
		return StateIdle
	case "UserPromptSubmit", "PreInvocation":
		return StateBusy
	case "Stop", "StopFailure":
		return StateIdle
	case "Notification":
		return StateWaiting
	case "SessionEnd":
		return StateEnded
	default:
		return ""
	}
}

func (h *HookWebhook) awaitingInputFor(hookEvent string, body map[string]json.RawMessage, commandID string) *bool {
	switch hookEvent {
	case "Stop":
		return h.computeStopVerdict(body).awaitingNow
	case "Notification":
		return awaitingInputForNotification(body)
	case "UserPromptSubmit", "PreInvocation":
		return boolPtr(false)
	case "SessionEnd":
		return h.endVerdict(commandID)
	case "SessionStart":
		return nil
	default:
		return nil
	}
}

func (h *HookWebhook) endVerdict(commandID string) *bool {
	if h.stoppedByDaemon != nil && h.stoppedByDaemon(commandID) {
		return nil
	}
	return boolPtr(true)
}

func (h *HookWebhook) computeStopVerdict(body map[string]json.RawMessage) stopVerdict {
	tasks, tasksOK := rawJSONArray(body, "background_tasks")
	crons, cronsOK := rawJSONArray(body, "session_crons")
	if !tasksOK || !cronsOK {
		return stopVerdict{}
	}
	if len(tasks) == 0 && len(crons) == 0 {
		return stopVerdict{awaitingNow: boolPtr(true)}
	}
	onlyShells := len(crons) == 0
	if onlyShells {
		for _, item := range tasks {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(item, &obj); err != nil || obj == nil {
				onlyShells = false
				break
			}
			if rawJSONString(obj, "type") != "shell" {
				onlyShells = false
				break
			}
		}
	}
	if onlyShells {
		return stopVerdict{
			awaitingNow:           boolPtr(false),
			grace:                 h.backgroundShellGrace,
			clearsInFlightOnExpir: true,
		}
	}
	return stopVerdict{
		awaitingNow:           boolPtr(false),
		grace:                 h.backgroundWorkGrace,
		clearsInFlightOnExpir: false,
	}
}

// mayHaveBackgroundAgent reports whether a background task that can own a dialog may still run:
// anything but a shell or a monitor. An unknown type or an unreadable or missing list counts as one.
func mayHaveBackgroundAgent(body map[string]json.RawMessage) bool {
	tasks, ok := rawJSONArray(body, "background_tasks")
	if !ok {
		return true
	}
	for _, item := range tasks {
		var task map[string]json.RawMessage
		if err := json.Unmarshal(item, &task); err != nil {
			return true
		}
		if t := rawJSONString(task, "type"); t != "shell" && t != "monitor" {
			return true
		}
	}
	return false
}

// unwatchedBackground reports whether something may run in the background whose dialogs no hook
// announces. A subagent's are announced (codingagents, withDialogHooks); a shell, a monitor and a
// schedule have none. It is not known for any other type, nor without both lists.
func unwatchedBackground(body map[string]json.RawMessage) bool {
	tasks, ok := rawJSONArray(body, "background_tasks")
	if _, crons := rawJSONArray(body, "session_crons"); !ok || !crons {
		return true
	}
	for _, item := range tasks {
		var task map[string]json.RawMessage
		if err := json.Unmarshal(item, &task); err != nil {
			return true
		}
		switch rawJSONString(task, "type") {
		case "subagent", "shell", "monitor":
		default:
			return true
		}
	}
	return false
}

// nothingInBackground reports whether Claude Code's Stop lists no background task and no schedule.
func nothingInBackground(body map[string]json.RawMessage) bool {
	tasks, told := rawJSONArray(body, "background_tasks")
	crons, cronsTold := rawJSONArray(body, "session_crons")
	return told && cronsTold && len(tasks) == 0 && len(crons) == 0
}

func awaitingInputForNotification(body map[string]json.RawMessage) *bool {
	t := rawJSONString(body, "notification_type")
	if t == "permission_prompt" || t == "elicitation_dialog" {
		return boolPtr(true)
	}
	return nil
}

func rawJSONString(body map[string]json.RawMessage, key string) string {
	raw, ok := body[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func optJSONString(body map[string]json.RawMessage, key string) *string {
	raw, ok := body[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil
	}
	return &s
}

func rawJSONArray(body map[string]json.RawMessage, key string) ([]json.RawMessage, bool) {
	raw, ok := body[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil || arr == nil {
		return nil, false
	}
	return arr, true
}

func boolPtr(b bool) *bool {
	v := b
	return &v
}
