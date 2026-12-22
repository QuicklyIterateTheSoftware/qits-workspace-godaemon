package projectmode

import (
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	// FrontDeskInboxCapacity is the maximum number of queued turns waiting for a desk/agent.
	FrontDeskInboxCapacity = 16
	// FrontDeskStartGrace is how long a typed turn may go without a hook before checking
	// the transcript and pressing one lone Enter.
	FrontDeskStartGrace = 30 * time.Second
)

// PromptKind classifies what became of a submitted prompt.
type PromptKind int

const (
	// PromptDelivered indicates the prompt was typed into the running IDLE session now.
	PromptDelivered PromptKind = iota
	// PromptQueued indicates the prompt was appended to the FIFO queue.
	PromptQueued
	// PromptFull indicates the FIFO queue is at FrontDeskInboxCapacity.
	PromptFull
	// PromptNoDesk indicates no kept session is running (and not launching).
	PromptNoDesk
)

// PromptOutcome is the result of FrontDeskInbox.Prompt.
type PromptOutcome struct {
	Kind      PromptKind
	CommandID *string
	State     *string
	Position  *int
}

// FrontDeskAnswer is the latest assistant text after the last real user prompt.
type FrontDeskAnswer struct {
	CommandID *string
	SessionID *string
	State     *string
	Text      *string
	At        *string
}

// FrontDeskTurn reports whether a turn carrying a marker reached the transcript.
type FrontDeskTurn struct {
	CommandID     string
	KeptCommandID *string
	TakenAt       *string
	// Queued: the turn still waits, in the daemon's inbox queue or in Claude Code's own input queue.
	Queued       bool
	LastPromptAt *string
	// IdleSince is when the target transcript's last turn ended (TurnEndedAt), nil while a
	// turn is running or none was recorded.
	IdleSince *string
}

// FrontDeskSubmit reports the outcome of writing one lone Enter into the kept session.
type FrontDeskSubmit struct {
	Submitted bool
	CommandID *string
}

// DeskSession is the narrow seam FrontDeskInbox needs from the command store/registry/hooks.
// Mirrors Java DeliveryKeeper.Session.
type DeskSession interface {
	Running(commandID string) bool
	ActivityState(commandID string) (string, bool)
	Send(commandID, text string) commands.GuardedInput
	Submit(commandID string) bool
	HasDraft(commandID string) bool
}

// Scheduler runs steps on a single serialized background worker.
// Mirrors Java SessionKeeper.Scheduler.
type Scheduler interface {
	Schedule(step func(), delay time.Duration)
	Shutdown()
}

// workerScheduler implements Scheduler using a single goroutine processing tasks in order.
type workerScheduler struct {
	mu     sync.Mutex
	closed bool
	queue  chan func()
	timers map[*time.Timer]struct{}
	doneCh chan struct{}
}

// NewWorkerScheduler creates a single-goroutine Scheduler matching SessionKeeper.Scheduler.worker.
func NewWorkerScheduler() Scheduler {
	w := &workerScheduler{
		queue:  make(chan func(), 1024),
		timers: make(map[*time.Timer]struct{}),
		doneCh: make(chan struct{}),
	}
	go w.loop()
	return w
}

func (w *workerScheduler) loop() {
	defer close(w.doneCh)
	for step := range w.queue {
		if step == nil {
			continue
		}
		func() {
			defer func() { _ = recover() }()
			step()
		}()
	}
}

func (w *workerScheduler) Schedule(step func(), delay time.Duration) {
	if step == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if delay <= 0 {
		select {
		case w.queue <- step:
		default:
			// Fallback async send so callers holding locks never block on a full queue.
			go func() {
				w.mu.Lock()
				if w.closed {
					w.mu.Unlock()
					return
				}
				w.mu.Unlock()
				defer func() { _ = recover() }()
				w.enqueueSafe(step)
			}()
		}
		w.mu.Unlock()
		return
	}
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		w.mu.Lock()
		delete(w.timers, t)
		closed := w.closed
		w.mu.Unlock()
		if !closed {
			w.enqueueSafe(step)
		}
	})
	w.timers[t] = struct{}{}
	w.mu.Unlock()
}

func (w *workerScheduler) enqueueSafe(step func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	select {
	case w.queue <- step:
	default:
	}
}

func (w *workerScheduler) Shutdown() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	for t := range w.timers {
		t.Stop()
		delete(w.timers, t)
	}
	close(w.queue)
	w.mu.Unlock()
}

// FrontDeskInbox serializes turns typed into the kept front desk (or a named agent)
// using InputUnlessDraft so queued turns never clobber a human's unsent draft.
//
// 1:1 port of qits-projects-daemon FrontDeskInbox.java.
type FrontDeskInbox struct {
	target     func() (string, bool)
	launching  func() bool
	label      string
	session    DeskSession
	transcript func(commandID string) []string
	scheduler  Scheduler
	clock      func() int64
	logger     *slog.Logger

	mu           sync.Mutex
	queue        []string
	typedAt      int64 // -1 when no typed turn is awaiting start
	graceFrom    int64
	enterPressed bool
	heldLogged   bool
	retryPending bool // one scheduled FlushOne retry is outstanding
}

// NewFrontDeskInbox creates an inbox for the kept front desk session.
func NewFrontDeskInbox(
	frontDesk func() (string, bool),
	session DeskSession,
	transcript func(commandID string) []string,
	scheduler Scheduler,
	clock func() int64,
) *FrontDeskInbox {
	return NewNamedAgentInbox(
		frontDesk,
		func() bool { return false },
		"Front desk",
		session,
		transcript,
		scheduler,
		clock,
	)
}

// NewNamedAgentInbox creates an inbox over any kept command (front desk or named agent).
// When launching returns true and no session is running yet, prompts queue for the first IDLE.
func NewNamedAgentInbox(
	target func() (string, bool),
	launching func() bool,
	label string,
	session DeskSession,
	transcript func(commandID string) []string,
	scheduler Scheduler,
	clock func() int64,
) *FrontDeskInbox {
	if target == nil {
		target = func() (string, bool) { return "", false }
	}
	if launching == nil {
		launching = func() bool { return false }
	}
	if label == "" {
		label = "Front desk"
	}
	if transcript == nil {
		transcript = func(string) []string { return nil }
	}
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &FrontDeskInbox{
		target:     target,
		launching:  launching,
		label:      label,
		session:    session,
		transcript: transcript,
		scheduler:  scheduler,
		clock:      clock,
		logger:     slog.Default(),
		typedAt:    -1,
		graceFrom:  -1,
	}
}

// Prompt types text into the target immediately if it is running and IDLE with nothing ahead
// of it and no unsent draft, otherwise appends it to the FIFO queue.
func (in *FrontDeskInbox) Prompt(text string) PromptOutcome {
	in.mu.Lock()
	defer in.mu.Unlock()

	commandID, ok := in.target()
	if !ok || !in.session.Running(commandID) {
		if !in.launching() {
			return PromptOutcome{Kind: PromptNoDesk}
		}
		if len(in.queue) >= FrontDeskInboxCapacity {
			in.logger.Info(in.label+" prompt refused: inbox full", "capacity", FrontDeskInboxCapacity)
			return PromptOutcome{Kind: PromptFull}
		}
		in.queue = append(in.queue, text)
		pos := len(in.queue)
		in.logger.Debug(in.label+" prompt queued while launching", "position", pos)
		in.scheduleRetryLocked()
		return PromptOutcome{Kind: PromptQueued, Position: &pos}
	}

	var statePtr *string
	stateStr := ""
	if s, has := in.session.ActivityState(commandID); has {
		stateStr = s
		cp := s
		statePtr = &cp
	}

	if len(in.queue) == 0 && !in.awaitingStartLocked() && in.idleLocked(commandID, stateStr) {
		started := in.clock()
		written := in.session.Send(commandID, text)
		switch written {
		case commands.GuardedInputWritten:
			in.typedLocked(started)
			in.logger.Debug(in.label+" prompt typed", "commandId", commandID)
			id := commandID
			return PromptOutcome{Kind: PromptDelivered, CommandID: &id, State: statePtr}
		case commands.GuardedInputNotRunning:
			return PromptOutcome{Kind: PromptNoDesk}
		default:
			// Held for a person's draft: queue it so it waits for the next IDLE.
		}
	}

	if len(in.queue) >= FrontDeskInboxCapacity {
		in.logger.Info(in.label+" prompt refused: inbox full", "capacity", FrontDeskInboxCapacity)
		id := commandID
		return PromptOutcome{Kind: PromptFull, CommandID: &id, State: statePtr}
	}
	in.queue = append(in.queue, text)
	pos := len(in.queue)
	id := commandID
	in.logger.Debug(in.label+" prompt queued", "position", pos, "state", stateStr)
	in.scheduleRetryLocked()
	return PromptOutcome{Kind: PromptQueued, CommandID: &id, State: statePtr, Position: &pos}
}

// OnActivity handles a HookWebhook activity notification. A non-IDLE state clears any pending
// typed turn; an IDLE state schedules FlushOne on the inbox's worker.
func (in *FrontDeskInbox) OnActivity(commandID, state string) {
	if commandID == "" {
		return
	}
	kept, ok := in.target()
	if !ok || kept != commandID {
		return
	}
	if !strings.EqualFold(state, AgentStateIdle) {
		in.mu.Lock()
		in.typedAt = -1
		in.mu.Unlock()
		return
	}
	if in.scheduler != nil {
		in.scheduler.Schedule(in.FlushOne, 0)
	}
}

// FlushOne types the head of the queue if the session is running and idle (see idleLocked)
// without an unsent draft. While the queue stays non-empty it schedules itself again after
// FrontDeskStartGrace, so a stale hook state never strands a queued turn.
func (in *FrontDeskInbox) FlushOne() {
	in.mu.Lock()
	defer in.mu.Unlock()
	defer in.scheduleRetryLocked()

	if len(in.queue) == 0 || in.awaitingStartLocked() {
		return
	}
	commandID, ok := in.target()
	if !ok || !in.session.Running(commandID) {
		return
	}
	state, _ := in.session.ActivityState(commandID)
	if !in.idleLocked(commandID, state) {
		return
	}
	started := in.clock()
	written := in.session.Send(commandID, in.queue[0])
	if written == commands.GuardedInputWritten {
		in.queue = in.queue[1:]
		in.typedLocked(started)
		in.logger.Debug(in.label+" queued turn typed", "commandId", commandID, "remaining", len(in.queue))
		return
	}
	in.logger.Debug(in.label+" queued turn kept", "result", written.String())
}

// Turn reports whether a turn carrying marker reached commandID's transcript (or the kept
// command's when commandID is blank) and whether one still waits: untyped in the daemon's
// inbox queue, or in Claude Code's own input queue (queue-operation lines in the transcript).
// A prompt that was taken is never reported waiting.
func (in *FrontDeskInbox) Turn(marker, commandID string) (FrontDeskTurn, bool) {
	kept, hasKept := in.target()
	target := strings.TrimSpace(commandID)
	if target == "" {
		if !hasKept {
			return FrontDeskTurn{}, false
		}
		target = kept
	}
	in.mu.Lock()
	queued := false
	for _, text := range in.queue {
		if strings.Contains(text, marker) {
			queued = true
			break
		}
	}
	in.mu.Unlock()

	lines := in.transcriptOf(target)
	takenAt := PromptAt(lines, marker)
	if takenAt == nil && !queued {
		queued = HarnessQueued(lines, marker)
	}
	var keptPtr *string
	var lastPromptAt *string
	if hasKept {
		k := kept
		keptPtr = &k
		if kept == target {
			lastPromptAt = LastPromptAt(lines)
		} else {
			lastPromptAt = LastPromptAt(in.transcriptOf(kept))
		}
	}
	var idleSince *string
	state, _ := in.session.ActivityState(target)
	// While WAITING a dialog may be open (a background subagent's), so the desk is not
	// reported idle: the sweep would answer that with a lone Enter.
	if ended := TurnEndedAt(lines); ended != nil && !strings.EqualFold(state, AgentStateWaiting) {
		formatted := ended.UTC().Format(instantLayout)
		idleSince = &formatted
	}
	return FrontDeskTurn{
		CommandID:     target,
		KeptCommandID: keptPtr,
		TakenAt:       takenAt,
		Queued:        queued && takenAt == nil,
		LastPromptAt:  lastPromptAt,
		IdleSince:     idleSince,
	}, true
}

// Submit writes one lone Enter into the kept command under the inbox lock.
func (in *FrontDeskInbox) Submit() FrontDeskSubmit {
	in.mu.Lock()
	defer in.mu.Unlock()
	commandID, ok := in.target()
	if !ok || !in.session.Running(commandID) {
		return FrontDeskSubmit{Submitted: false}
	}
	written := in.session.Submit(commandID)
	id := commandID
	in.logger.Info(in.label+": lone Enter sent", "commandId", commandID, "submitted", written)
	return FrontDeskSubmit{Submitted: written, CommandID: &id}
}

// LastAnswer returns the kept command's latest answer, or (zero, false) when none is kept.
func (in *FrontDeskInbox) LastAnswer() (FrontDeskAnswer, bool) {
	commandID, ok := in.target()
	if !ok {
		return FrontDeskAnswer{}, false
	}
	return in.AnswerFor(commandID), true
}

// AnswerFor reads commandID's latest answer even if it is no longer the kept command.
func (in *FrontDeskInbox) AnswerFor(commandID string) FrontDeskAnswer {
	var statePtr *string
	if s, ok := in.session.ActivityState(commandID); ok {
		cp := s
		statePtr = &cp
	}
	return AnswerOf(commandID, statePtr, in.transcriptOf(commandID))
}

// Pending reports whether any turn is queued or typed and awaiting start.
func (in *FrontDeskInbox) Pending() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.queue) > 0 || in.awaitingStartLocked()
}

// Queued returns the number of queued untyped turns.
func (in *FrontDeskInbox) Queued() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.queue)
}

// Stop shuts down the inbox scheduler.
func (in *FrontDeskInbox) Stop() {
	if in.scheduler != nil {
		in.scheduler.Shutdown()
	}
}

// idleLocked reports whether commandID may take a typed turn: its hook state is IDLE, or its
// transcript shows the last turn ended at least FrontDeskStartGrace ago and the hook state is
// not WAITING. The second case covers a BUSY left stale (a StopFailure on an older daemon) while
// Claude Code sits idle; WAITING is never overridden, since a dialog may still be open.
func (in *FrontDeskInbox) idleLocked(commandID, state string) bool {
	if strings.EqualFold(state, AgentStateIdle) {
		return true
	}
	if strings.EqualFold(state, AgentStateWaiting) {
		// A dialog may be open even though the main turn ended: a background subagent's
		// permission prompt shows in the main session, and typing a prompt and Enter there
		// could approve it. Only a hook that ends WAITING (idle_prompt, qits-4736) may.
		return false
	}
	ended := TurnEndedAt(in.transcriptOf(commandID))
	if ended == nil || in.clock()-ended.UnixMilli() < FrontDeskStartGrace.Milliseconds() {
		return false
	}
	in.logger.Info(in.label+": transcript shows the turn ended; overriding stale hook state",
		"commandId", commandID, "hookState", state, "turnEndedAt", ended.UTC().Format(instantLayout))
	return true
}

// scheduleRetryLocked schedules one FlushOne after FrontDeskStartGrace while the queue is
// non-empty, unless a retry is already pending or no scheduler is wired.
func (in *FrontDeskInbox) scheduleRetryLocked() {
	if in.scheduler == nil || in.retryPending || len(in.queue) == 0 {
		return
	}
	in.retryPending = true
	in.scheduler.Schedule(in.retryFlush, FrontDeskStartGrace)
}

func (in *FrontDeskInbox) retryFlush() {
	in.mu.Lock()
	in.retryPending = false
	in.mu.Unlock()
	in.FlushOne()
}

func (in *FrontDeskInbox) typedLocked(started int64) {
	in.typedAt = started
	in.graceFrom = started
	in.enterPressed = false
	in.heldLogged = false
}

func (in *FrontDeskInbox) awaitingStartLocked() bool {
	if in.typedAt < 0 {
		return false
	}
	now := in.clock()
	graceMs := FrontDeskStartGrace.Milliseconds()
	if now-in.graceFrom < graceMs {
		return true
	}
	commandID, ok := in.target()
	if !ok || !in.session.Running(commandID) {
		in.typedAt = -1
		return false
	}
	if PromptSince(in.transcriptOf(commandID), in.typedAt) {
		in.logger.Debug(in.label + ": typed turn reached transcript without a hook")
		in.typedAt = -1
		return false
	}
	if !in.enterPressed && !in.session.HasDraft(commandID) {
		in.enterPressed = true
		written := in.session.Submit(commandID)
		in.logger.Info(in.label+": turn did not start in grace window; lone Enter pressed",
			"commandId", commandID, "graceMs", graceMs, "submitted", written)
		in.graceFrom = now
		return true
	}
	if !in.heldLogged {
		in.heldLogged = true
		in.logger.Warn(in.label+": typed turn is still unsent in input line; holding subsequent turns",
			"commandId", commandID)
	}
	return true
}

func (in *FrontDeskInbox) transcriptOf(commandID string) []string {
	lines := in.transcript(commandID)
	if lines == nil {
		return []string{}
	}
	return lines
}

// AnswerOf extracts the latest main-chain assistant text after the last real user prompt
// from raw Claude JSONL transcript lines.
func AnswerOf(commandID string, state *string, lines []string) FrontDeskAnswer {
	var texts []string
	var at *string
	var sessionID *string
	for _, line := range lines {
		entry := parseTranscriptLine(line)
		if entry == nil || jsonBool(entry["isSidechain"]) {
			continue
		}
		if sid, ok := entry["sessionId"].(string); ok && strings.TrimSpace(sid) != "" {
			cp := sid
			sessionID = &cp
		}
		entryType, _ := entry["type"].(string)
		msg, _ := entry["message"].(map[string]any)
		content := any(nil)
		if msg != nil {
			content = msg["content"]
		}
		switch entryType {
		case "user":
			if !jsonBool(entry["isMeta"]) && isPromptContent(content) {
				texts = texts[:0]
				at = nil
			}
		case "assistant":
			blocks := extractTextBlocks(content)
			if len(blocks) > 0 {
				texts = append(texts, blocks...)
				if ts, ok := entry["timestamp"].(string); ok {
					cp := ts
					at = &cp
				}
			}
		}
	}
	var cmdPtr *string
	if commandID != "" {
		cp := commandID
		cmdPtr = &cp
	}
	var textPtr *string
	if len(texts) > 0 {
		joined := strings.Join(texts, "\n\n")
		textPtr = &joined
	} else {
		at = nil
	}
	return FrontDeskAnswer{
		CommandID: cmdPtr,
		SessionID: sessionID,
		State:     state,
		Text:      textPtr,
		At:        at,
	}
}

// PromptAt returns the timestamp of the first real user prompt whose text contains marker.
// A prompt Claude Code absorbed mid-turn (a queued_command attachment) counts as one.
func PromptAt(lines []string, marker string) *string {
	for _, line := range lines {
		text, ts, ok := parsePrompt(line)
		if ok && strings.Contains(text, marker) {
			if ts == "" {
				return nil
			}
			return &ts
		}
	}
	return nil
}

// LastPromptAt returns the timestamp of the last real user prompt.
func LastPromptAt(lines []string) *string {
	var at *string
	for _, line := range lines {
		if _, ts, ok := parsePrompt(line); ok && ts != "" {
			cp := ts
			at = &cp
		}
	}
	return at
}

// PromptSince reports whether a real user prompt was recorded at or after sinceMs (epoch ms).
func PromptSince(lines []string, sinceMs int64) bool {
	for _, line := range lines {
		_, ts, ok := parsePrompt(line)
		if !ok || ts == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		if t.UnixMilli() >= sinceMs {
			return true
		}
	}
	return false
}

// instantLayout renders an instant as ISO-8601 UTC with milliseconds, as transcripts do.
const instantLayout = "2006-01-02T15:04:05.000Z"

// TurnEndedAt returns when the transcript's last turn ended, or nil while one is running.
// It looks at the last main-chain (non-sidechain, non-meta) user or assistant entry and the
// entries after it: a later system turn_duration or stop_hook_summary entry ends the turn at
// its timestamp, and so does that last entry being an assistant end_turn. A user line last,
// an assistant tool_use last, or a prompt still pending in Claude Code's input queue after it
// is a running turn. Other entry types are ignored.
func TurnEndedAt(lines []string) *time.Time {
	entries := make([]map[string]any, 0, len(lines))
	last := -1
	for _, line := range lines {
		entry := parseTranscriptLine(line)
		if entry == nil {
			continue
		}
		entries = append(entries, entry)
		if jsonBool(entry["isSidechain"]) || jsonBool(entry["isMeta"]) {
			continue
		}
		if t, _ := entry["type"].(string); t == "user" || t == "assistant" {
			last = len(entries) - 1
		}
	}
	if last < 0 {
		return nil
	}
	after := entries[last+1:]
	pending := 0
	for _, entry := range after {
		if t, _ := entry["type"].(string); t != "queue-operation" {
			continue
		}
		switch op, _ := entry["operation"].(string); op {
		case "enqueue":
			pending++
		case "dequeue", "remove":
			if pending > 0 {
				pending--
			}
		case "popAll", "clear":
			pending = 0
		}
	}
	if pending > 0 {
		return nil
	}
	for _, entry := range after {
		if t, _ := entry["type"].(string); t != "system" {
			continue
		}
		if st, _ := entry["subtype"].(string); st != "turn_duration" && st != "stop_hook_summary" {
			continue
		}
		if at := entryTime(entry); at != nil {
			return at
		}
	}
	entry := entries[last]
	if t, _ := entry["type"].(string); t != "assistant" {
		return nil
	}
	msg, _ := entry["message"].(map[string]any)
	if msg == nil {
		return nil
	}
	if reason, _ := msg["stop_reason"].(string); reason != "end_turn" {
		return nil
	}
	return entryTime(entry)
}

func entryTime(entry map[string]any) *time.Time {
	ts, _ := entry["timestamp"].(string)
	if ts == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return nil
	}
	return &t
}

// parsePrompt recognises a main-chain prompt line: an ordinary user line, or the
// queued_command attachment Claude Code writes when it takes a typed prompt mid-turn
// (no user line is written then). It returns the prompt text and the line's timestamp
// ("" when it has none).
func parsePrompt(line string) (text, ts string, ok bool) {
	entry := parseTranscriptLine(line)
	if entry == nil || jsonBool(entry["isSidechain"]) || jsonBool(entry["isMeta"]) {
		return "", "", false
	}
	ts, _ = entry["timestamp"].(string)
	switch t, _ := entry["type"].(string); t {
	case "user":
		msg, _ := entry["message"].(map[string]any)
		var content any
		if msg != nil {
			content = msg["content"]
		}
		if !isPromptContent(content) {
			return "", "", false
		}
		return strings.Join(extractTextBlocks(content), "\n"), ts, true
	case "attachment":
		att, _ := entry["attachment"].(map[string]any)
		if att == nil {
			return "", "", false
		}
		if at, _ := att["type"].(string); at != "queued_command" {
			return "", "", false
		}
		text := strings.Join(extractTextBlocks(att["prompt"]), "\n")
		if strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if ts == "" {
			ts, _ = att["timestamp"].(string)
		}
		return text, ts, true
	}
	return "", "", false
}

// HarnessQueued reports whether a prompt containing marker still waits in Claude Code's own
// input queue: it replays the transcript's queue-operation lines over a FIFO list of contents
// (enqueue appends, dequeue pops the head, remove drops the matching entry, popAll/clear empty
// it) and looks for marker in what is left.
func HarnessQueued(lines []string, marker string) bool {
	if marker == "" {
		return false
	}
	var queue []string
	drop := func(i int) { queue = append(queue[:i], queue[i+1:]...) }
	for _, line := range lines {
		entry := parseTranscriptLine(line)
		if entry == nil {
			continue
		}
		if t, _ := entry["type"].(string); t != "queue-operation" {
			continue
		}
		op, _ := entry["operation"].(string)
		content, _ := entry["content"].(string)
		switch op {
		case "enqueue":
			queue = append(queue, content)
		case "dequeue":
			if len(queue) > 0 {
				queue = queue[1:]
			}
		case "popAll", "clear":
			queue = nil
		case "remove":
			if content == "" {
				continue
			}
			idx := -1
			for i, q := range queue {
				if q == content {
					idx = i
					break
				}
			}
			if idx < 0 {
				for i, q := range queue {
					if strings.Contains(q, content) || strings.Contains(content, q) {
						idx = i
						break
					}
				}
			}
			if idx >= 0 {
				drop(idx)
			}
		}
	}
	for _, q := range queue {
		if strings.Contains(q, marker) {
			return true
		}
	}
	return false
}

func isPromptContent(content any) bool {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c) != ""
	case []any:
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := block["type"].(string); t != "tool_result" {
				return true
			}
		}
	}
	return false
}

func extractTextBlocks(content any) []string {
	var out []string
	switch c := content.(type) {
	case string:
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	case []any:
		for _, item := range c {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := block["type"].(string); t == "text" {
				if text, ok := block["text"].(string); ok && strings.TrimSpace(text) != "" {
					out = append(out, text)
				}
			}
		}
	}
	return out
}

func parseTranscriptLine(line string) map[string]any {
	if strings.TrimSpace(line) == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return nil
	}
	return obj
}

func jsonBool(v any) bool {
	b, _ := v.(bool)
	return b
}
