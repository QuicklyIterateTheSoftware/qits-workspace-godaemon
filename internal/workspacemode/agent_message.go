package workspacemode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

const (
	// DefaultMessagePatience is how long an idle harness may leave a typed message alone before a lone
	// Enter is pressed, and then again before the message is typed once more.
	DefaultMessagePatience = 30 * time.Second
	// maxMessageTypings is how often one harness gets the same message.
	maxMessageTypings = 3
	// messageLineWait is how long one call waits for the input line. A rename has it for under a second.
	messageLineWait  = 3 * time.Second
	messageLineRetry = 50 * time.Millisecond
)

// agentMessage is the one message with an id that an agent is being told. It moves only when a caller
// asks, or when a hook shows that it was taken.
type agentMessage struct {
	id, text string
	told     time.Time // when the daemon heard of it
	goal     bool      // typed as the harness's /goal, where it has one (qits-5415)
	state    string
	takenAt  time.Time

	// giving: a call is typing it, or starting a harness with it. commandID is then "" for a start.
	giving    bool
	commandID string    // the harness that it was given to
	since     time.Time // when that began: what shows it as taken is not older
	typedAt   time.Time
	typings   int // by that harness
	entered   time.Time
	gated     bool      // too long for the command line: the launch left it to the terminal turn gate
	handedAt  time.Time // when the answer to a hook gave it to that harness, since it was typed last (hand_over.go)
	left      bool      // a dialog left the whole text in the input line, where the person can send it

	// The session file when it was typed, what was read of it last, and whether the text then waited
	// in Claude Code's own queue.
	file, read string
	offset     int64
	queued     bool

	turn *heldTurn // an ad-hoc agent's, once it had to wait for the person
}

// harnessHooks is what the hooks of one harness tell about its prompt.
type harnessHooks struct {
	lastSeq   uint64
	idleSince time.Time // zero while it works or asks
	file      string    // its session file
	from      int64     // how long that was when the session began in it
	stopped   string    // the prompt whose turn ended last
	stops     uint64    // how many Stop/StopFailure hooks arrived
}

// observeHook keeps agent.hooks. It reports whether the hook is news and not a replay.
func (a *runtimeAgent) observeHook(commandID string, activity AgentActivity) bool {
	h := a.hooks[commandID]
	if h == nil {
		if a.hooks == nil {
			a.hooks = make(map[string]*harnessHooks)
		}
		h = &harnessHooks{}
		a.hooks[commandID] = h
	}
	if activity.Seq != 0 {
		if activity.Seq <= h.lastSeq {
			return false // the control socket is back and replays
		}
		h.lastSeq = activity.Seq
	}
	if path := V(activity.TranscriptPath); filepath.IsAbs(path) && strings.HasSuffix(path, ".jsonl") {
		if h.file != path {
			h.from = transcript.Size(path)
		}
		h.file = path
	}
	idle := func() {
		if h.idleSince.IsZero() {
			h.idleSince = time.Now()
		}
	}
	switch event := V(activity.HookEvent); {
	case V(activity.State) == StateEnded:
		delete(a.hooks, commandID)
	case event == "PreToolUse", event == "PostToolBatch": // sent on only when it works again without a prompt
		h.idleSince = time.Time{}
	case event == "SessionStart":
		if V(activity.Source) != "compact" { // that one also happens in the middle of a turn
			idle()
		}
		if V(activity.Source) == "resume" { // that conversation has its prompts again, or is another one
			a.taken = nil
		}
	case event == "UserPromptSubmit", event == "PreInvocation", activity.Notification == quotaResumed:
		h.idleSince = time.Time{}
	case event == "Stop", event == "StopFailure", event == "Interrupt", activity.Notification == "idle_prompt":
		if event == "Stop" || event == "StopFailure" {
			h.stopped = activity.PromptID
			h.stops++
		}
		idle()
	case activity.AwaitingInput != nil && *activity.AwaitingInput: // a Notification of a dialog
		h.idleSince = time.Time{}
	}
	return true
}

func (a *runtimeAgent) hooksOf(commandID string) harnessHooks {
	if h := a.hooks[commandID]; h != nil {
		return *h
	}
	return harnessHooks{}
}

// Say tells the agent the message id, and answers what became of it. The same id again never types a
// message twice that its session took: it only asks, and moves a message on that is not taken.
func (r *AgentRuntime) Say(agentID, id, text string) (AgentTurnResult, error) {
	return r.sayMessage(agentID, id, text, false)
}

// SayGoal is Say for a text that a running session gets as its goal. A harness without goals, one that
// has to be started for it, and a chat get the text as an ordinary message. So does a session whose
// person set a goal of their own, which a /goal would replace.
//
// A goal that cannot be typed now is not kept, since it is outdated soon: Dropped tells the caller to
// send one again, with what holds then.
func (r *AgentRuntime) SayGoal(agentID, id, text string) (AgentTurnResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	goal := true
	if agent := r.agents[agentID]; agent != nil && (agent.message == nil || agent.message.id != id || agent.message.typings == 0) {
		goal = !r.personsGoalLocked(agent)
	}
	res, err := r.sayLocked(agentID, id, text, goal)
	if err != nil || res.State != apigen.AgentMessageStateHeld.String() {
		return res, err
	}
	agent := r.agents[agentID]
	if agent == nil {
		return res, nil
	}
	if m := agent.message; m != nil && m.id == id {
		if m.giving {
			return res, nil // another call types it
		}
		r.dropLocked(agent, m)
	}
	res.Dropped, res.Held = true, false
	return res, nil
}

// dropLocked forgets the agent's message m, which waits. What an attempt left of it in a person's input
// line is noted as a rename's rest is: the next text takes its place.
func (r *AgentRuntime) dropLocked(agent *runtimeAgent, m *agentMessage) {
	p := &agent.person
	if t := m.turn; t != nil {
		p.held = slices.DeleteFunc(p.held, func(h *heldTurn) bool { return h == t })
		if t.typed != "" {
			p.rename = heldTurn{typed: t.typed, typedIn: t.typedIn, keys: t.keys}
		}
	}
	agent.message = nil
}

func (r *AgentRuntime) sayMessage(agentID, id, text string, goal bool) (AgentTurnResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sayLocked(agentID, id, text, goal)
}

func (r *AgentRuntime) sayLocked(agentID, id, text string, goal bool) (AgentTurnResult, error) {
	agent, err := r.knownLocked(agentID)
	if err != nil {
		return AgentTurnResult{}, err
	}
	m, known := r.messageLocked(agent, id, text)
	if !known {
		// Another one is being typed.
		return r.toldLocked(agent, &agentMessage{state: apigen.AgentMessageStateHeld.String()}, givingReason(agent.message)), nil
	}
	if m.typings == 0 { // typed again, it is the same line
		m.goal = goal
	}
	if m.state == apigen.AgentMessageStateTaken.String() {
		return r.toldLocked(agent, m, ""), nil
	}
	if m.giving {
		return r.toldLocked(agent, m, givingReason(m)), nil
	}
	r.lookCameBackLocked(agent, agent.commandID)
	if r.lookLocked(agent, m); r.agents[agentID] != agent || agent.message != m || m.giving {
		return r.toldLocked(agent, m, apigen.AgentTurnResultReasonLineBusy.String()), nil // another call was faster
	}
	if m.state == apigen.AgentMessageStateTaken.String() {
		return r.toldLocked(agent, m, ""), nil
	}

	if m.state == apigen.AgentMessageStateHeld.String() && agent.holdsMessages() {
		r.queueLocked(agent, m)
		return r.toldLocked(agent, m, apigen.AgentTurnResultReasonNotificationsBlocked.String()), nil
	}
	cmd := r.runningLocked(agent)
	if cmd == nil {
		return r.openWithLocked(agent, m)
	}
	if err := r.chatStoppingLocked(cmd); err != nil {
		return AgentTurnResult{}, err
	}
	if cmd.Kind == apigen.CommandKindChat {
		if !r.registry.ChatSend(cmd.ID, m.text) {
			return r.openWithLocked(agent, m)
		}
		r.givenLocked(agent, m, cmd.ID)
		return r.toldLocked(agent, m, ""), nil
	}
	if m.state == apigen.AgentMessageStateTyped.String() && m.gated && r.terminalTurns.Holds(cmd.ID) {
		return r.toldLocked(agent, &agentMessage{state: apigen.AgentMessageStateHeld.String()}, apigen.AgentTurnResultReasonStarting.String()), nil
	}
	if m.state == apigen.AgentMessageStateTyped.String() && !r.sayAgainLocked(agent, m, cmd.ID) {
		return r.toldLocked(agent, m, ""), nil
	}
	if agent.adhoc {
		return r.sayToPersonLocked(agent, m), nil
	}
	return r.typeMessageLocked(agent, m, *cmd)
}

// messageLocked finds the agent's message id, or makes it the agent's message. known is false, and
// nothing changes, while another message is being typed.
func (r *AgentRuntime) messageLocked(agent *runtimeAgent, id, text string) (m *agentMessage, known bool) {
	if m = agent.message; m != nil && m.id == id {
		return m, true
	}
	if id == agent.lastTaken { // the agent's message may be a newer one, and stays
		at, _ := time.Parse(time.RFC3339Nano, agent.lastTakenAt)
		return &agentMessage{id: id, text: text, state: apigen.AgentMessageStateTaken.String(), takenAt: at}, true
	}
	if m != nil && m.giving {
		return nil, false
	}
	m = &agentMessage{id: id, text: text, told: time.Now(), state: apigen.AgentMessageStateHeld.String()}
	agent.message = m
	return m, true
}

func (r *AgentRuntime) toldLocked(agent *runtimeAgent, m *agentMessage, reason string) AgentTurnResult {
	told := AgentTurnResult{State: m.state, Delivered: m.state != apigen.AgentMessageStateHeld.String(), CommandID: m.commandID}
	switch m.state {
	case apigen.AgentMessageStateHeld.String():
		told.Reason, told.CommandID = reason, agent.commandID
		told.Held = agent.adhoc
	case apigen.AgentMessageStateTaken.String():
		if !m.takenAt.IsZero() {
			told.TakenAt = m.takenAt.UTC().Format(transcript.InstantLayout)
		}
	}
	if cmd, ok := r.store.Find(told.CommandID); ok {
		told.Kind = cmd.Kind.String()
	}
	return told
}

func givingReason(m *agentMessage) string {
	if m.commandID == "" {
		return apigen.AgentTurnResultReasonStarting.String()
	}
	return apigen.AgentTurnResultReasonLineBusy.String()
}

// lookLocked looks for a typed message in the session file. A message whose harness is gone without
// having taken it is held again. It releases r.mu to read.
func (r *AgentRuntime) lookLocked(agent *runtimeAgent, m *agentMessage) {
	if m.state == apigen.AgentMessageStateTaken.String() || (m.typings == 0 && !m.left && m.handedAt.IsZero()) || m.giving {
		return
	}
	file, offset, text, since := m.file, m.offset, m.text, m.since
	now := r.sessionFileLocked(agent, m.commandID)
	read, typings := m.read, m.typings
	r.mu.Unlock()
	var lines []string
	seen := fmt.Sprint(file, transcript.Size(file), now, transcript.Size(now))
	if seen != read {
		lines = r.promptLines(file, offset)
		if !sameSessionFile(file, now) { // the session goes on in another file, such as after a /clear
			lines = append(lines, r.promptLines(now, 0)...)
		}
	}
	at, taken := transcript.TextTakenAt(lines, text, since)
	queued := transcript.TextQueued(lines, text)
	r.mu.Lock()

	if m.state == apigen.AgentMessageStateTaken.String() || m.giving || m.typings != typings || agent.message != m {
		return // a hook or another call was faster
	}
	if taken {
		if at.IsZero() {
			at = time.Now()
		}
		r.takenLocked(agent, m, at)
		agent.keepTaken(m, m.commandID, "")
		return
	}
	if seen != read {
		m.read, m.queued = seen, queued
	}
	if cmd := r.runningLocked(agent); cmd == nil || cmd.ID != m.commandID {
		m.state = apigen.AgentMessageStateHeld.String()
	}
}

// sameSessionFile reports whether a and b refer to the same underlying file (including through
// per-launch symlinks to a durable transcript path).
func sameSessionFile(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

// sessionFileLocked is where the session of commandID is recorded, "" when that is not known.
func (r *AgentRuntime) sessionFileLocked(agent *runtimeAgent, commandID string) string {
	if file := agent.hooksOf(commandID).file; file != "" {
		return file
	}
	if agent.harness == apigen.AgentTypeAgy {
		return codingagents.AgyTranscriptPath(r.claudeMount, agent.agentID, agent.sessionID)
	}
	file, _ := r.sessionFiles.MainFile(agent.directory, agent.sessionID)
	return file
}

// giveLocked notes that m now goes to commandID; "" is a harness about to start.
func (r *AgentRuntime) giveLocked(agent *runtimeAgent, m *agentMessage, commandID string) {
	if m.commandID != commandID || commandID == "" {
		m.typings = 0
	}
	m.commandID, m.left, m.gated, m.handedAt = commandID, false, false, time.Time{}
	m.since = time.Now().Truncate(time.Millisecond) // as exact as hooks and session files are
	m.file, m.read, m.queued = r.sessionFileLocked(agent, commandID), "", false
	m.offset = transcript.Size(m.file)
}

// givenLocked notes that commandID has m now.
func (r *AgentRuntime) givenLocked(agent *runtimeAgent, m *agentMessage, commandID string) {
	m.commandID = commandID
	if m.goal {
		agent.lastGoal = m.text
		agent.goalEnds, agent.goalCleared = goalEnd{}, goalEnd{} // it replaced the one before
	}
	if m.state == apigen.AgentMessageStateTaken.String() {
		return // a hook was faster
	}
	m.state, m.typedAt, m.entered = apigen.AgentMessageStateTyped.String(), time.Now(), time.Time{}
	m.typings++
	cmd, _ := r.store.Find(commandID)
	switch {
	case cmd.Kind == apigen.CommandKindChat:
		r.takenLocked(agent, m, m.typedAt)
	case !r.confirms(cmd):
		if !agent.unconfirmed {
			agent.unconfirmed = true
			r.logger.Info("nothing here tells what this harness takes; its typed messages count as taken",
				"agentId", agent.agentID, "commandId", commandID, "harness", cmd.AgentType)
		}
		r.takenLocked(agent, m, m.typedAt)
	}
}

func isClaude(cmd commands.Command) bool {
	return cmd.AgentType == "" || cmd.AgentType == apigen.AgentTypeClaude.String()
}

// confirms reports whether cmd's hooks, or its session file, tell which prompts it took.
func (r *AgentRuntime) confirms(cmd commands.Command) bool {
	if isClaude(cmd) && !isJavaBlank(r.claudeMount) {
		return true
	}
	var record struct {
		ActivityTracking bool `json:"activityTracking"`
	}
	_ = json.Unmarshal([]byte(cmd.AgentLaunchRecord), &record)
	return record.ActivityTracking
}

func (r *AgentRuntime) takenLocked(agent *runtimeAgent, m *agentMessage, at time.Time) {
	m.state, m.takenAt = apigen.AgentMessageStateTaken.String(), at
	if m.turn != nil {
		agent.person.held = slices.DeleteFunc(agent.person.held, func(t *heldTurn) bool { return t == m.turn })
	}
	agent.lastTaken, agent.lastTakenAt = m.id, at.UTC().Format(transcript.InstantLayout)
	if r.agents[agent.agentID] == agent {
		r.writeMetadata(agent)
	}
}

// personGoalLocked notes that the person set a goal, as the prompt hook tells it. No hook tells when a
// goal is met or cleared, so where no session file tells it either (personsGoalLocked) it holds until the
// harness ends: an ordinary message in place of a goal does no harm.
func (r *AgentRuntime) personGoalLocked(agent *runtimeAgent, commandID string, activity AgentActivity) {
	if e := V(activity.HookEvent); e != "UserPromptSubmit" && e != "PreInvocation" {
		return
	}
	prompt := strings.TrimSpace(activity.Prompt)
	if !strings.HasPrefix(prompt, goalCommand) && !strings.HasPrefix(prompt, goalSet) {
		return
	}
	m := agent.message
	if m != nil && m.goal && (m.giving || m.left || m.typings > 0) && transcript.ContainsText(prompt, m.text) {
		agent.lastGoal = m.text // its hook may be faster than the typing's end
	}
	if agent.lastGoal == "" || !transcript.ContainsText(prompt, agent.lastGoal) {
		agent.personGoal, agent.goalEnds = commandID, goalEnd{}
	}
}

// heardLocked looks whether a UserPromptSubmit (or Antigravity PreInvocation) is the agent's message.
func (r *AgentRuntime) heardLocked(agent *runtimeAgent, commandID string, activity AgentActivity) {
	m := agent.message
	hookEvent := V(activity.HookEvent)
	if m == nil || (hookEvent != "UserPromptSubmit" && hookEvent != "PreInvocation") || m.state == apigen.AgentMessageStateTaken.String() ||
		(m.typings == 0 && !m.giving && !m.left) || activity.At < m.since.UnixMilli() {
		return
	}
	if m.commandID != commandID && (m.commandID != "" || !m.giving) {
		return
	}
	// Antigravity's hook can come without the prompt, so there any one after the typing counts.
	entered := m.typings > 0 || m.giving
	if (entered && agent.harness == apigen.AgentTypeAgy && activity.Prompt == "") ||
		transcript.ContainsText(activity.Prompt, m.text) {
		r.takenLocked(agent, m, time.UnixMilli(activity.At))
		agent.keepTaken(m, commandID, activity.PromptID)
	}
}

// sayAgainLocked decides about a typed message that was not taken. It presses the lone Enter, or holds
// the message again and answers true: it has to be typed once more. It releases r.mu for the Enter.
func (r *AgentRuntime) sayAgainLocked(agent *runtimeAgent, m *agentMessage, commandID string) bool {
	idle := agent.hooksOf(commandID).idleSince
	if idle.IsZero() || m.queued {
		return false
	}
	quietSince := m.typedAt
	for _, t := range []time.Time{idle, m.entered, m.handedAt} {
		if t.After(quietSince) {
			quietSince = t
		}
	}
	quiet := time.Since(quietSince)
	if agent.adhoc {
		// The person's own keys may be in the line, so no lone Enter. The text is erased and typed anew.
		if quiet < 2*r.messagePatience {
			return false
		}
		cmd, _ := r.store.Find(commandID)
		if m.typings >= maxMessageTypings {
			if !isClaude(cmd) { // no answer to a hook can give it the text, and later ones must not wait for ever
				r.logger.Warn("a typed message was not taken; it counts as taken now", "reason", daemonlog.InputNotTaken,
					"agentId", agent.agentID, "commandId", commandID, "messageId", m.id, "typings", m.typings)
				r.leaveLocked(agent, m, cmd)
				r.takenLocked(agent, m, time.Now())
				return false
			}
			if time.Since(m.typedAt) < missRest {
				return false
			}
		}
		if agent.holdsMessages() || !m.goal && agent.person.missedLately(commandID) || !r.atPromptLocked(agent, commandID) {
			return false
		}
		if m.turn == nil { // it opened the session
			m.turn = heldTurnOf(m)
		}
		if m.typings > 0 { // not only handed over
			m.turn.typed, m.turn.typedIn = codingagents.TurnOneLine(m.turn.lineIn(cmd)), commandID
			m.turn.keys = r.registry.PersonKeys(commandID) - 1
		}
		agent.person.held = slices.Insert(agent.person.held, 0, m.turn)
		m.state = apigen.AgentMessageStateHeld.String()
		return true
	}
	if quiet < r.messagePatience || r.dialogLocked(agent, commandID) != "" {
		return false
	}
	if m.entered.IsZero() {
		if r.registry.HasDraft(commandID) {
			return false // the Enter would send the person's text
		}
		m.giving = true
		r.mu.Unlock()
		pressed := r.commands.SendKeystrokesUnlessDraft(commandID, "")
		r.mu.Lock()
		if m.giving = false; pressed == commands.GuardedInputWritten {
			m.entered = time.Now()
			r.logger.Warn("a typed message was not taken; pressed a lone Enter", "reason", daemonlog.InputNotTaken,
				"agentId", agent.agentID, "commandId", commandID, "messageId", m.id, "typings", m.typings)
		}
		return false
	}
	if m.typings >= maxMessageTypings {
		return false
	}
	r.logger.Warn("a typed message was not taken; typing it again", "reason", daemonlog.InputNotTaken,
		"agentId", agent.agentID, "commandId", commandID, "messageId", m.id, "typings", m.typings)
	m.state = apigen.AgentMessageStateHeld.String()
	return true
}

// obstacleLocked is why nothing may be typed into cmd now, or "".
func (r *AgentRuntime) obstacleLocked(agent *runtimeAgent, cmd commands.Command) string {
	dialog := r.dialogLocked(agent, cmd.ID)
	switch {
	case dialog != "":
		return dialog
	case r.registry.HasDraft(cmd.ID):
		return apigen.AgentTurnResultReasonDraft.String()
	}
	return ""
}

const (
	// goalCommand sets the text behind it as the goal of a Claude Code or Antigravity session (qits-5415).
	goalCommand = "/goal "
	// goalSet is how Claude Code reports a goal that is set in the middle of a turn.
	goalSet = "Goal set: "
)

// lineOf is what is typed of m into cmd. Everything else reads m.text: a harness reports a goal as
// "/goal <text>", in the middle of a turn as "Goal set: <text>", and its session file has the text
// between tags.
func lineOf(m *agentMessage, cmd commands.Command) string {
	if m.goal && (isClaude(cmd) || cmd.AgentType == apigen.AgentTypeAgy.String()) {
		return goalCommand + m.text
	}
	return m.text
}

// typeMessageLocked types m into a work agent's terminal, unless something is in the way. It releases
// r.mu while it types.
func (r *AgentRuntime) typeMessageLocked(agent *runtimeAgent, m *agentMessage, cmd commands.Command) (AgentTurnResult, error) {
	if reason := r.obstacleLocked(agent, cmd); reason != "" {
		return r.toldLocked(agent, m, reason), nil
	}
	r.giveLocked(agent, m, cmd.ID)
	m.giving = true
	line := lineOf(m, cmd)
	var reason string
	var typed commands.GuardedInput
	for deadline := time.Now().Add(messageLineWait); ; {
		r.mu.Unlock()
		// Held for a draft is also the answer while other text, such as a rename, has the line. A dialog
		// may be over already.
		typed = r.commands.SendKeystrokesUnlessDraft(cmd.ID, line)
		held := typed == commands.GuardedInputHeldForDraft || typed == commands.GuardedInputHeldForDialog
		if held {
			time.Sleep(messageLineRetry)
		}
		r.mu.Lock()
		if !held || m.state == apigen.AgentMessageStateTaken.String() { // or the person sent what was left
			break
		}
		if reason = r.obstacleLocked(agent, cmd); reason != "" {
			break
		}
		if r.runningLocked(agent) == nil || r.supersededLocked(agent, cmd.ID) {
			typed = commands.GuardedInputNotRunning
			break
		}
		if time.Now().After(deadline) {
			reason = apigen.AgentTurnResultReasonLineBusy.String()
			break
		}
	}
	m.giving = false
	if typed == commands.GuardedInputWritten || m.state == apigen.AgentMessageStateTaken.String() {
		r.givenLocked(agent, m, cmd.ID)
		return r.toldLocked(agent, m, ""), nil
	}
	if m.left = r.registry.Left(cmd.ID) == codingagents.TurnOneLine(line); m.left && m.goal {
		agent.lastGoal = m.text // the person can send it
	}
	if typed != commands.GuardedInputNotRunning {
		return r.toldLocked(agent, m, reason), nil
	}
	if r.supersededLocked(agent, cmd.ID) {
		return AgentTurnResult{}, newAgentWorktreeError(http.StatusServiceUnavailable,
			"The text was not typed: the agent's terminal was stopped meanwhile. Send it again.")
	}
	return r.openWithLocked(agent, m)
}

// openWithLocked starts the agent's harness again with m as its opening turn, or behind the turns that
// an ad-hoc agent's stopped harness left.
func (r *AgentRuntime) openWithLocked(agent *runtimeAgent, m *agentMessage) (AgentTurnResult, error) {
	p := &agent.person
	opening, first := m.text, m
	var left *heldTurn
	if len(p.held) > 0 {
		left = p.held[0]
		opening = left.text
		if left != m.turn {
			first = nil
		}
	}
	if _, err := r.launchLocked(context.Background(), agent, opening, first); err != nil {
		return AgentTurnResult{}, err
	}
	if left != nil {
		p.held = slices.DeleteFunc(p.held, func(t *heldTurn) bool { return t == left })
	}
	if first == nil {
		r.queueLocked(agent, m)
	}
	told := r.toldLocked(agent, m, apigen.AgentTurnResultReasonStarting.String())
	told.Restarted = true
	return told, nil
}

// queueLocked puts m behind the turns that wait for the person, unless it waits there already.
func (r *AgentRuntime) queueLocked(agent *runtimeAgent, m *agentMessage) {
	if m.turn == nil || !slices.Contains(agent.person.held, m.turn) {
		m.turn = heldTurnOf(m)
		agent.person.held = append(agent.person.held, m.turn)
	}
	r.retryHeldLocked(agent)
}

// sayToPersonLocked lets an ad-hoc agent's message wait with its other turns, and tries to type the
// oldest one now.
func (r *AgentRuntime) sayToPersonLocked(agent *runtimeAgent, m *agentMessage) AgentTurnResult {
	r.queueLocked(agent, m)
	r.mu.Unlock()
	r.typeHeld(agent)
	r.mu.Lock()
	reason := apigen.AgentTurnResultReasonStarting.String()
	if cmd := r.runningLocked(agent); cmd != nil {
		reason = r.personHoldsLocked(agent, cmd.ID)
	}
	return r.toldLocked(agent, m, reason)
}

// messageOfTurn is the agent's message that turn carries, or nil.
func (a *runtimeAgent) messageOfTurn(turn *heldTurn) *agentMessage {
	if a.message != nil && turn != nil && a.message.turn == turn {
		return a.message
	}
	return nil
}

// stateOrNone is m's state, or "" without a message.
func (m *agentMessage) stateOrNone() string {
	if m == nil {
		return ""
	}
	return m.state
}
