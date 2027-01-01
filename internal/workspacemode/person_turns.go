package workspacemode

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// DefaultHeldTurnRetry is how often a turn held for a person is tried again.
const DefaultHeldTurnRetry = 2 * time.Second

// personTurns are the platform's turns for a terminal that a person works in (qits-4756). Text typed
// into a half-written prompt would send both as one, and text typed into a dialog could answer it. So
// a turn waits until the hooks say that the harness is idle at its prompt and that no dialog is open.
// Background work does not hold it: Claude Code opens a subagent's dialog only after the hook that
// announces it was answered (qits-5172).
type personTurns struct {
	held          []*heldTurn
	rename        heldTurn // the /rename (or deferred /remote-control, or /goal clear) that is typed when no turn waits (session_name.go)
	left          heldTurn // what may be in the input line of a message that was given in another way: the next text erases it
	remoteControl string   // the command whose /remote-control still has to be typed once idle (qits-5678)
	retrying      bool

	// atPrompt is the command whose harness is idle at its prompt, or "": then away says why not. keys
	// is commands.OtherKeys at that time: such a key pressed since then may have opened a menu, which
	// no hook tells. Text that is typed and erased again changes nothing (qits-4979).
	atPrompt string
	away     string
	keys     uint64
	opening  bool   // the launch gave a first turn that has not begun
	hooked   string // the last command that sent a hook, or whose input line was seen (agy_prompt.go)
	warned   string // the last command that was warned about

	// When a hook handed over a message that missed the main conversation of the command missedIn
	// (hand_over.go).
	missed   time.Time
	missedIn string

	// asking has the conversations, by HarnessHook.AgentID, with a tool call that may open a dialog.
	// True: it did. A turn that starts or ends beside it says nothing about it.
	asking map[string]bool
	before inputLine // when the first of those dialogs opened
	dialog bool      // one that only a Notification told of, seconds after it opened; whose it is, is not known
	shown  shownDialogs
	// limited: the harness waits for the reset of a usage limit, and may show a menu of it (usage_limit.go). For
	// typing that is an open dialog.
	limited bool
	// rest is when a turn ended with an error that may be such a limit, while nothing is typed after it. A person is
	// not told of it: it is no dialog.
	rest time.Time

	idle       bool      // the turn of the main conversation has ended
	interrupts uint64    // commands.Interrupts, as far as it was looked at
	closed     time.Time // when an Esc closed a dialog
	hookSeq    uint64    // incremented on every observePersonLocked
	turnFile   string    // session file recorded when the main-conversation turn began
	turnOffset int64     // byte offset in turnFile when the main-conversation turn began

	// For YieldIdle: when idle was set, when the platform last wrote into the terminal, and whether
	// something may run in the background, as the last Stop told. That is not known during a turn.
	idleAt, wrote time.Time
	background    bool

	// line is held while a piece of text is written, and while a hook is taken in: no dialog opens in
	// between. It is taken before AgentRuntime.mu.
	line sync.Mutex
}

// inputLine is what the person did at the terminal so far: commands.PersonKeys, commands.OtherKeys,
// commands.LastKeys and whether text of theirs is unsent.
type inputLine struct {
	keys, other, text, closer uint64
	draft                     bool
}

type heldTurn struct {
	text  string
	goal  *agentMessage // set when it is typed as a goal
	since time.Time

	// What an attempt left in typedIn's input line without its Enter, and PersonKeys then.
	typed, typedIn string
	keys           uint64
}

func newHeldTurn(text string) *heldTurn { return &heldTurn{text: text, since: time.Now()} }

func heldTurnOf(m *agentMessage) *heldTurn {
	t := newHeldTurn(m.text)
	if m.goal {
		t.goal = m
	}
	return t
}

// lineIn is what is typed of the turn into cmd.
func (t *heldTurn) lineIn(cmd commands.Command) string {
	if t.goal != nil {
		return lineOf(t.goal, cmd)
	}
	return t.text
}

// ObserveHook takes in a hook of an agent's harness. What it keeps of dialogs holds for every agent
// (qits-5186), the rest is read for an ad-hoc one only. It returns the answer to the hook.
func (r *AgentRuntime) ObserveHook(commandID string, hook HarnessHook) HookAnswer {
	r.mu.Lock()
	agent := r.agents[r.commandAgents[commandID]]
	var checkFile string
	var checkOffset int64
	if agent != nil && hook.Event == "UserPromptSubmit" && hook.AgentID == "" && hook.PromptID != "" {
		last := agent.prompt
		if last != nil && last.commandID != commandID {
			last = nil
		}
		if last == nil || last.promptID != hook.PromptID {
			checkFile = hook.TranscriptPath
			if !filepath.IsAbs(checkFile) || !strings.HasSuffix(checkFile, ".jsonl") {
				checkFile = r.sessionFileLocked(agent, commandID)
			}
			if last != nil && checkFile == last.file {
				checkOffset = last.offset
			} else if h := agent.hooksOf(commandID); h.file == checkFile {
				checkOffset = h.from
			}
		}
	}
	r.mu.Unlock()
	if agent == nil {
		return HookAnswer{}
	}
	existingTurn := checkFile != "" && transcript.HasPromptID(checkFile, checkOffset, hook.PromptID)
	answer := HookAnswer{Title: r.takeInHook(agent, commandID, hook, existingTurn)}
	answer.Context, answer.Notice = r.handOver(agent, commandID, hook)
	return answer
}

// takeInHook is ObserveHook without the messages. It returns the session's new title, "" for none.
func (r *AgentRuntime) takeInHook(agent *runtimeAgent, commandID string, hook HarnessHook, existingTurn bool) string {
	agent.person.line.Lock()
	defer agent.person.line.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	asked := agent.person.asks()
	r.observePersonLocked(agent, commandID, hook, existingTurn)
	r.dialogChangedLocked(agent, commandID)
	if asked && !agent.person.asks() {
		r.dialogsEndedLocked(agent, commandID)
	}
	return r.titleLocked(agent, commandID, hook)
}

// UnlessDialog is commands.TerminalWatch's: every text for a work agent is written through it. No hook
// is answered during the write.
func (r *AgentRuntime) UnlessDialog(commandID string, write func()) bool {
	r.mu.Lock()
	agent := r.agents[r.commandAgents[commandID]]
	r.mu.Unlock()
	if agent != nil {
		agent.person.line.Lock()
		defer agent.person.line.Unlock()
		r.mu.Lock()
		dialog := r.dialogLocked(agent, commandID)
		r.mu.Unlock() // a terminal that is not read blocks the write
		if dialog != "" {
			return false
		}
		defer func() {
			r.mu.Lock()
			agent.person.wrote = time.Now()
			r.mu.Unlock()
		}()
	}
	write()
	return true
}

// PromptBlock is commands.TerminalWatch's. A key whose effect is not known blocks too, although it may
// have changed nothing (qits-5324).
func (r *AgentRuntime) PromptBlock(commandID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent := r.agents[r.commandAgents[commandID]]
	if agent == nil {
		return ""
	}
	draft, menu := apigen.AgentTurnResultReasonDraft.String(), apigen.AgentTurnResultReasonMenu.String()
	if !agent.adhoc {
		if r.registry.HasDraft(commandID) {
			return draft
		}
		return ""
	}
	if reason := r.personHoldsLocked(agent, commandID); reason == draft || reason == menu {
		return reason
	}
	return ""
}

// DialogOpen is commands.TerminalWatch's. A call that may open a dialog unannounced does not count: the
// person may type while the harness works. Startup state before the first hook is reported separately by
// Starting (qits-6146).
func (r *AgentRuntime) DialogOpen(commandID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent := r.agents[r.commandAgents[commandID]]
	if agent == nil {
		return false
	}
	r.interruptedLocked(agent, commandID)
	p := &agent.person
	return p.hooked == commandID && (p.limited || p.dialogOpen())
}

// Starting is commands.TerminalWatch's. It reports whether the terminal's harness has not started yet
// (no hook or idle prompt seen), so startup dialogs may still be shown (qits-6146).
func (r *AgentRuntime) Starting(commandID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agents[r.commandAgents[commandID]] == nil {
		return false
	}
	return !r.terminalTurns.IsStarted(commandID)
}

// FreePrompt is commands.TerminalWatch's. It says nothing of an open dialog: that still holds a turn.
func (r *AgentRuntime) FreePrompt(commandID string) {
	r.mu.Lock()
	agent := r.agents[r.commandAgents[commandID]]
	r.mu.Unlock()
	if agent == nil {
		return
	}
	p := &agent.person
	p.line.Lock()
	defer p.line.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.limited || p.dialogOpen() { // the keys since it opened may be meant for it
		return
	}
	r.registry.MarkDraft(commandID, false)
	p.keys = r.registry.OtherKeys(commandID)
	p.missed = time.Time{}
}

// BeforePersonInput is commands.TerminalWatch's. Any leftover /rename or dropped /goal in p.rename
// is erased before the person's first non-dialog keystroke reaches the terminal, so their text
// cannot join it (qits-5667).
func (r *AgentRuntime) BeforePersonInput(commandID string) {
	r.mu.Lock()
	agent := r.agents[r.commandAgents[commandID]]
	hasLeft := agent != nil && !r.closed && agent.person.rename.typed != "" && agent.person.rename.typedIn == commandID
	r.mu.Unlock()
	if !hasLeft {
		return
	}
	p := &agent.person
	for {
		p.line.Lock()
		r.mu.Lock()
		cmd := r.runningLocked(agent)
		if r.closed || r.agents[agent.agentID] != agent || cmd == nil || cmd.ID != commandID ||
			p.rename.typed == "" || p.rename.typedIn != commandID {
			r.mu.Unlock()
			p.line.Unlock()
			return
		}
		r.interruptedLocked(agent, commandID)
		if !r.terminalTurns.IsStarted(commandID) || p.asks() {
			r.mu.Unlock()
			p.line.Unlock()
			return
		}
		if wait := codingagents.SubmitPause - time.Since(p.closed); wait > 0 {
			r.mu.Unlock()
			p.line.Unlock()
			time.Sleep(wait)
			continue
		}
		untouched := p.rename.keys == r.registry.PersonKeys(commandID)
		if !untouched && r.registry.HasDraft(commandID) {
			r.mu.Unlock()
			p.line.Unlock()
			return
		}
		keys, rest := codingagents.EraseEnd(p.rename.typed)
		r.mu.Unlock() // a terminal that is not read blocks the write; p.line keeps hooks from opening a dialog meanwhile
		written := r.registry.Input(commandID, keys)
		r.mu.Lock()
		if !written {
			r.mu.Unlock()
			p.line.Unlock()
			return
		}
		p.rename.typed = rest
		p.wrote = time.Now()
		if p.rename.typed == "" {
			p.rename = heldTurn{}
			r.registry.MarkDraft(commandID, false)
			r.mu.Unlock()
			p.line.Unlock()
			return
		}
		r.mu.Unlock()
		p.line.Unlock()
		time.Sleep(codingagents.TerminalChunkPause)
	}
}

// Interrupted is commands.TerminalWatch's. The person's next key does not wait for it.
func (r *AgentRuntime) Interrupted(commandID string) {
	go func() {
		r.mu.Lock()
		agent := r.agents[r.commandAgents[commandID]]
		if agent != nil {
			r.interruptedLocked(agent, commandID)
		}
		r.mu.Unlock()
		if agent != nil {
			r.maybeWatchInterrupt(agent, commandID, r.registry.InterruptTitleSeq(commandID))
		}
	}()
}

// interruptedLocked looks for a new Esc or Ctrl-C. In Claude Code one closes the main conversation's
// dialog, or interrupts the call that may open one, and no hook follows. A subagent's dialog takes the
// key for itself, and its hooks tell.
func (r *AgentRuntime) interruptedLocked(agent *runtimeAgent, commandID string) {
	p := &agent.person
	count := r.registry.Interrupts(commandID)
	if p.hooked != commandID || count == p.interrupts {
		return
	}
	p.interrupts = count
	defer r.dialogChangedLocked(agent, commandID)
	for id, open := range p.asking {
		if open && id != "" {
			p.shown.answered(time.Now())
			return
		}
	}
	open, main := p.asking[""]
	if !main && !p.dialog {
		return
	}
	if main && !open && !p.dialog {
		text, closer := r.registry.LastKeys(commandID)
		renameOnly := p.rename.typed != "" && p.rename.typedIn == commandID && text <= p.rename.keys && closer == r.registry.PersonKeys(commandID)
		if (r.registry.OnlyInterrupted(commandID) || renameOnly) && !r.ownMarkLocked(agent, commandID) {
			r.registry.MarkDraft(commandID, false) // the Esc interrupted a call and left no text
		}
	}
	r.askedLocked(p, commandID, "")
	r.unnamedEndedLocked(p, commandID)
	p.idle, p.closed = true, time.Now()
	p.idleAt, p.background = p.closed, true // the turn ends without a Stop
	if !p.asks() {
		r.dialogsEndedLocked(agent, commandID)
	}
}

// dialogsEndedLocked lets the launch service type a /rename that a dialog held. Between turns no other
// hook would do that.
func (r *AgentRuntime) dialogsEndedLocked(agent *runtimeAgent, commandID string) {
	time.AfterFunc(codingagents.SubmitPause, func() {
		r.mu.Lock()
		idle := !r.closed && agent.person.hooked == commandID && agent.person.idle
		launch := agent.launch
		r.mu.Unlock()
		if idle {
			launch.OnActivity(commandID, StateIdle)
		}
	})
}

// dialogLocked is why nothing may be typed into commandID, whoever's terminal it is: it has not started
// yet, so the harness may show a sign-in or trust dialog of its start, however long that takes
// (qits-5269); a dialog is open; or a call runs that may open one unannounced. "" when none of these.
func (r *AgentRuntime) dialogLocked(agent *runtimeAgent, commandID string) string {
	r.interruptedLocked(agent, commandID)
	p := &agent.person
	switch {
	case !r.terminalTurns.IsStarted(commandID):
		return apigen.AgentTurnResultReasonStarting.String()
	case p.hooked != commandID:
		return ""
	case p.mayShowLimit(), p.dialogOpen(), time.Since(p.closed) < codingagents.SubmitPause: // an ESC and a character at once are another key
		return apigen.AgentTurnResultReasonDialog.String()
	case len(p.asking) > 0:
		return apigen.AgentTurnResultReasonWorking.String()
	}
	return ""
}

// observePersonLocked learns from one hook whether the harness is idle at its prompt.
func (r *AgentRuntime) observePersonLocked(agent *runtimeAgent, commandID string, hook HarnessHook, existingTurn bool) {
	p := &agent.person
	p.hookSeq++
	first := p.hooked != commandID
	if first {
		p.hooked, p.asking, p.dialog, p.shown = commandID, nil, false, shownDialogs{}
		p.background = true
		p.idle, p.interrupts = false, r.registry.Interrupts(commandID)
		p.turnFile, p.turnOffset = "", 0
	}
	p.limited = hook.Limited
	r.restLocked(agent, commandID, hook, first)
	r.interruptedLocked(agent, commandID) // it came before this hook
	cmd, _ := r.store.Find(commandID)
	claude := isClaude(cmd)
	if !claude {
		// Another harness sends no hook that tells more of a dialog's end.
		switch hook.Event {
		case "UserPromptSubmit", "PreInvocation", "Stop", "StopFailure":
			r.unnamedEndedLocked(p, commandID)
		case "Notification":
			if hook.Notification == "idle_prompt" {
				r.unnamedEndedLocked(p, commandID)
			}
		}
	}
	away := apigen.AgentTurnResultReasonWorking.String()
	switch hook.Event {
	case "PreToolUse", "PermissionRequest":
		r.asksLocked(p, commandID, hook.AgentID, hook.Event == "PermissionRequest")
		if hook.Event == "PermissionRequest" {
			p.shown.named(hook.AgentID)
		}
		return
	case toolRuns:
		if p.goesOn(hook.AgentID) {
			r.recordTurnStartLocked(agent, commandID, hook)
		}
		return
	case "PostToolBatch", "SubagentStop":
		p.shown.toolsEnded(hook.AgentID)
		r.askedLocked(p, commandID, hook.AgentID)
		if hook.Event == "PostToolBatch" && claude && p.goesOn(hook.AgentID) {
			r.recordTurnStartLocked(agent, commandID, hook)
		}
		return
	case "Notification":
		if hook.Resumed { // its turn goes on, as after a UserPromptSubmit
			p.background, p.away, p.idle, p.atPrompt = true, away, false, ""
			r.recordTurnStartLocked(agent, commandID, hook)
			return
		}
		// It comes 6 s after a dialog opened, and does not say whose that is.
		if hook.Notification != "permission_prompt" && hook.Notification != "elicitation_dialog" {
			return
		}
		// No hook names the conversation of a dialog that a Notification tells of. An announced call is no
		// likelier to have it than any other, so its end says nothing (qits-5604).
		p.shown.notified()
		if !p.dialogOpen() {
			p.dialog, p.before = true, r.inputLineLocked(p, commandID)
		}
		return
	case "SessionStart":
		if agent.prompt != nil && agent.prompt.compact {
			agent.prompt = nil
		}
		if hook.Source == "compact" {
			return // also happens in the middle of a turn
		}
		r.askedLocked(p, commandID, "")
		r.unnamedEndedLocked(p, commandID)
		if first { // a new process; after a /clear its background work may go on
			p.background = false
		}
		if !p.opening {
			away = ""
		}
	case "UserPromptSubmit", "PreInvocation":
		if hook.Event == "UserPromptSubmit" && hook.AgentID == "" {
			r.notePromptLocked(agent, commandID, hook, p.opening, existingTurn)
		}
		p.opening, p.background = false, true
		p.shown.notMain = true
		r.recordTurnStartLocked(agent, commandID, hook)
		// The person pressed Enter on a turn that was left in the input line.
		if len(p.held) > 0 {
			turn := p.held[0]
			cmd, _ := r.store.Find(commandID)
			if line := codingagents.TurnOneLine(turn.lineIn(cmd)); turn.typedIn == commandID && turn.typed == line &&
				strings.Contains(hook.Prompt, codingagents.TurnOneLine(turn.text)) {
				p.held = p.held[1:]
				if m := agent.messageOfTurn(turn); m != nil {
					r.takenLocked(agent, m, hook.At)
					agent.keepTaken(m, commandID, hook.PromptID)
				}
			}
		}
	case "Stop", "StopFailure":
		p.background = hook.Background
		p.shown.notMain = true
		r.turnStoppedLocked(agent, commandID, hook.PromptID)
		r.askedLocked(p, commandID, "")
		if !hook.Subagents {
			for id := range p.asking { // a subagent that is stopped sends no hook
				r.askedLocked(p, commandID, id)
			}
			r.unnamedEndedLocked(p, commandID)
		}
		if away = ""; claude && hook.Unwatched {
			away = apigen.AgentTurnResultReasonBackgroundWork.String()
		}
	case "SessionEnd":
	default:
		return
	}
	if p.away, p.idle = away, away != apigen.AgentTurnResultReasonWorking.String(); p.idle {
		p.idleAt = time.Now()
	}
	if away == "" {
		p.atPrompt, p.keys = commandID, r.registry.OtherKeys(commandID)
	} else if p.atPrompt == commandID {
		p.atPrompt = ""
	}
}

// goesOn: a tool call of the conversation id. The main one works then, although no prompt said so: after a check of
// its goal that says "not yet", Claude Code goes on without a UserPromptSubmit (qits-5771). A call that an Esc
// interrupted says nothing.
func (p *personTurns) goesOn(id string) bool {
	if id == "" && p.idle && !p.idleAt.Equal(p.closed) {
		p.background, p.away, p.idle, p.atPrompt = true, apigen.AgentTurnResultReasonWorking.String(), false, ""
		return true
	}
	return false
}

func (r *AgentRuntime) recordTurnStartLocked(agent *runtimeAgent, commandID string, hook HarnessHook) {
	file := hook.TranscriptPath
	if !filepath.IsAbs(file) || !strings.HasSuffix(file, ".jsonl") {
		file = r.sessionFileLocked(agent, commandID)
	}
	agent.person.turnFile = file
	agent.person.turnOffset = transcript.Size(file)
}

// asksLocked notes that the conversation id may open a dialog, or that it does.
func (r *AgentRuntime) asksLocked(p *personTurns, commandID, id string, opens bool) {
	if opens && !p.dialogOpen() {
		p.before = r.inputLineLocked(p, commandID)
	}
	if p.asking == nil {
		p.asking = make(map[string]bool)
	}
	p.asking[id] = p.asking[id] || opens
}

// askedLocked notes that the conversation id has no dialog any more.
func (r *AgentRuntime) askedLocked(p *personTurns, commandID, id string) {
	opened := p.asking[id]
	delete(p.asking, id)
	delete(p.shown.opened, id)
	if opened && !p.dialogOpen() {
		r.lineAfterLocked(p, commandID, true)
	}
}

// unnamedEndedLocked ends the dialog that only a Notification told of.
func (r *AgentRuntime) unnamedEndedLocked(p *personTurns, commandID string) {
	if !p.dialog {
		return
	}
	p.shown.notice = time.Time{}
	if p.dialog = false; !p.dialogOpen() {
		r.lineAfterLocked(p, commandID, false)
	}
}

// lineAfterLocked puts the draft right after the last dialog has closed. The person's keys went into the
// dialog, but the count of them took an Enter there for one that sent the text at the prompt, and an
// arrow for one that recalled an older prompt. prompt: this comes right when the dialog has closed.
func (r *AgentRuntime) lineAfterLocked(p *personTurns, commandID string, prompt bool) {
	switch now := r.inputLineLocked(p, commandID); {
	case now.keys == p.before.keys:
	case prompt && now.keys == p.before.keys+1: // the answer
		if p.keys == p.before.other {
			p.keys = now.other
		}
		r.registry.MarkDraft(commandID, p.before.draft)
	case p.before.draft: // the others may have been pressed at the prompt again
		if prompt {
			r.registry.MarkDraft(commandID, true)
		}
	case now.text <= p.before.keys && (now.closer == now.keys || now.closer <= p.before.keys):
		// No text, which Claude Code would take over to the prompt, and no key behind the one that closed
		// the dialog.
		r.registry.MarkDraft(commandID, false)
	}
}

// asks reports whether a dialog is open or may open unannounced.
func (p *personTurns) asks() bool { return p.dialog || len(p.asking) > 0 }

// mayShowLimit: the harness shows the menu of a usage limit, or may do so.
func (p *personTurns) mayShowLimit() bool { return p.limited || !p.rest.IsZero() }

func (p *personTurns) dialogOpen() bool {
	for _, open := range p.asking {
		if open {
			return true
		}
	}
	return p.dialog
}

func (r *AgentRuntime) inputLineLocked(p *personTurns, commandID string) inputLine {
	line := inputLine{keys: r.registry.PersonKeys(commandID), other: r.registry.OtherKeys(commandID), draft: r.registry.HasDraft(commandID)}
	line.text, line.closer = r.registry.LastKeys(commandID)
	left := &p.left
	if p.rename.typedIn == commandID && p.rename.typed != "" {
		left = &p.rename
	}
	if len(p.held) > 0 && p.held[0].typedIn == commandID && p.held[0].typed != "" {
		left = p.held[0]
	}
	if left.typed != "" && left.typedIn == commandID && left.keys == line.keys {
		line.draft = false // it is what an attempt left
	}
	return line
}

func (r *AgentRuntime) atPromptLocked(agent *runtimeAgent, commandID string) bool {
	cmd, p := r.runningLocked(agent), &agent.person
	return !r.closed && r.agents[agent.agentID] == agent && cmd != nil && cmd.ID == commandID &&
		p.atPrompt == commandID && p.keys == r.registry.OtherKeys(commandID) && !p.asks() && !p.mayShowLimit()
}

// personHoldsLocked is why a turn is not typed into the running commandID.
func (r *AgentRuntime) personHoldsLocked(agent *runtimeAgent, commandID string) string {
	p := &agent.person
	switch {
	case p.hooked != commandID:
		return apigen.AgentTurnResultReasonStarting.String()
	case p.mayShowLimit(), p.dialogOpen():
		return apigen.AgentTurnResultReasonDialog.String()
	case r.inputLineLocked(p, commandID).draft:
		return apigen.AgentTurnResultReasonDraft.String()
	case p.atPrompt != commandID:
		return cmp.Or(p.away, apigen.AgentTurnResultReasonStarting.String())
	case len(p.asking) > 0:
		return apigen.AgentTurnResultReasonBackgroundWork.String()
	case p.keys != r.registry.OtherKeys(commandID), p.missHolds(commandID):
		return apigen.AgentTurnResultReasonMenu.String()
	}
	return apigen.AgentTurnResultReasonLineBusy.String()
}

// personTurn types text into the person's terminal, now or once the harness is idle. The caller
// holds r.mu; it is released while typing.
func (r *AgentRuntime) personTurn(agent *runtimeAgent, cmd *commands.Command, text string) AgentTurnResult {
	turn := newHeldTurn(text)
	agent.person.held = append(agent.person.held, turn)
	r.mu.Unlock()
	r.typeHeld(agent)
	r.mu.Lock()
	r.retryHeldLocked(agent)
	return AgentTurnResult{
		Delivered: true,
		CommandID: cmd.ID,
		Kind:      cmd.Kind.String(),
		Held:      slices.Contains(agent.person.held, turn),
	}
}

// remoteControlWaitsLocked reports whether a fresh interactive Antigravity launch still has to type
// /remote-control once idle (qits-5678).
func (r *AgentRuntime) remoteControlWaitsLocked(agent *runtimeAgent) bool {
	if agent.person.remoteControl == "" {
		return false
	}
	cmd := r.runningLocked(agent)
	return cmd != nil && cmd.ID == agent.person.remoteControl && cmd.Kind == apigen.CommandKindTerminal
}

// typeHeld types the oldest held turn if the harness is idle at its prompt, or without one a
// deferred /remote-control, a /goal clear and the session's new name. It types one turn only: a turn sets
// the harness to work; the commands leave it idle, so the next one runs right after.
func (r *AgentRuntime) typeHeld(agent *runtimeAgent) {
	for r.typeHeldOnce(agent) {
	}
}

func (r *AgentRuntime) typeHeldOnce(agent *runtimeAgent) bool {
	p := &agent.person
	r.mu.Lock()
	defer r.mu.Unlock()
	cmd := r.runningLocked(agent)
	if r.closed || cmd == nil || (len(p.held) == 0 && !r.commandWaitsLocked(agent)) {
		return false
	}
	if len(p.held) > 0 && agent.holdsMessages() {
		r.eraseHeldLocked(agent, cmd.ID)
		return false
	}
	if cmd.Kind == apigen.CommandKindChat { // the agent's next session was started as a chat
		if r.stoppingLocked(cmd.ID) {
			return false
		}
		for len(p.held) > 0 && r.registry.ChatSend(cmd.ID, p.held[0].text) {
			m := agent.messageOfTurn(p.held[0])
			p.held = p.held[1:]
			if m != nil {
				r.givenLocked(agent, m, cmd.ID)
			}
		}
		return false
	}
	if !r.atPromptLocked(agent, cmd.ID) {
		if len(p.held) > 0 && p.hooked != cmd.ID && p.warned != cmd.ID && time.Since(p.held[0].since) > r.terminalTurns.timeout {
			p.warned = cmd.ID
			r.logger.Warn("no hook from the harness yet; its turns stay held until one tells that it is idle", "reason", daemonlog.Timeout,
				"agentId", agent.agentID, "commandId", cmd.ID, "held", len(p.held), "timeout", r.terminalTurns.timeout)
		}
		return false
	}
	if p.missHolds(cmd.ID) {
		return false
	}

	// The input line is claimed without r.mu: a keystroke in progress may have to end first.
	r.mu.Unlock()
	end, ok := r.registry.HoldInputLine(cmd.ID)
	r.mu.Lock()
	if !ok {
		return false
	}
	defer end()
	remoteControl := len(p.held) == 0 && r.remoteControlWaitsLocked(agent)
	clears := len(p.held) == 0 && !remoteControl && r.goalEndsLocked(agent)
	renames := len(p.held) == 0 && !remoteControl && !clears
	command := remoteControl || clears || renames
	if command && agent.unheardLocked() {
		return false
	}
	if renames && !r.renameWaitsLocked(agent) {
		return false
	}
	turn := &p.rename
	name, ends := agent.sessionName, agent.goalEnds
	var oldRename heldTurn
	if remoteControl {
		turn.text = codingagents.RemoteControlCommand
	} else if clears {
		turn.text = goalClearCommand
	} else if renames {
		turn.text = codingagents.RenameCommand + name
	} else {
		turn = p.held[0]
		if turn.typedIn != cmd.ID && p.rename.typedIn == cmd.ID {
			// What is left of a rename is in the input line, and this turn takes its place.
			oldRename = p.rename
			turn.typed, turn.typedIn, turn.keys = p.rename.typed, cmd.ID, p.rename.keys
		}
		p.rename = heldTurn{}
	}
	left := p.left
	if left.typedIn == cmd.ID && (turn.typedIn != cmd.ID || turn.typed == "") {
		turn.typed, turn.typedIn, turn.keys = left.typed, cmd.ID, left.keys
	}
	p.left = heldTurn{}
	ready := func() bool {
		if !r.atPromptLocked(agent, cmd.ID) {
			return false
		}
		if remoteControl {
			return len(p.held) == 0 && p.remoteControl == cmd.ID && r.runningLocked(agent) != nil
		}
		if clears {
			return len(p.held) == 0 && agent.goalEnds == ends && r.goalEndsLocked(agent)
		}
		if renames {
			return len(p.held) == 0 && agent.sessionName == name && r.runningLocked(agent) != nil
		}
		return len(p.held) > 0 && p.held[0] == turn && !agent.holdsMessages()
	}
	if turn.typedIn != cmd.ID {
		turn.typed = ""
	}
	attempt := codingagents.PersonTurn{
		Text:      turn.lineIn(*cmd),
		Typed:     turn.typed,
		Untouched: turn.keys == r.registry.PersonKeys(cmd.ID),
		IfIdle: func(write func() bool) bool {
			p.line.Lock()
			defer p.line.Unlock()
			r.mu.Lock()
			idle := ready()
			r.mu.Unlock() // a terminal that is not read blocks the write
			return idle && write()
		},
		Submit: func(enter func() bool) bool {
			r.mu.Lock() // no hook may come between the check and the Enter
			defer r.mu.Unlock()
			if !ready() {
				return false
			}
			m := agent.messageOfTurn(turn)
			if m != nil {
				r.giveLocked(agent, m, cmd.ID)
			}
			if !enter() {
				return false
			}
			if remoteControl { // no hook tells of /remote-control: the harness stays idle at its prompt
				p.rename = heldTurn{}
				p.remoteControl = ""
				return true
			}
			if clears { // nor of a /goal clear
				p.rename = heldTurn{}
				agent.goalEnds, agent.goalCleared = goalEnd{}, ends
				return true
			}
			if renames { // no hook tells of a /rename: the harness stays idle at its prompt
				p.rename = heldTurn{}
				agent.carriedName, agent.given.typed = name, true
				r.writeMetadata(agent)
				return true
			}
			p.atPrompt, p.away = "", apigen.AgentTurnResultReasonWorking.String() // until a hook says otherwise
			p.held = p.held[1:]
			if m != nil {
				r.givenLocked(agent, m, cmd.ID)
			}
			return true
		},
	}
	attempt.UnlessDialog = func(write func() bool) bool {
		p.line.Lock()
		defer p.line.Unlock()
		r.mu.Lock()
		running := r.runningLocked(agent)
		ok := (command || turn.goal != nil || agent.holdsMessages()) &&
			!r.closed && r.agents[agent.agentID] == agent && running != nil && running.ID == cmd.ID &&
			r.dialogLocked(agent, cmd.ID) == ""
		r.mu.Unlock() // a terminal that is not read blocks the write
		return ok && write()
	}
	r.mu.Unlock()
	typed, sure, submitted := codingagents.TypePersonTurn(r.registry, cmd.ID, attempt)
	if command && submitted {
		time.Sleep(codingagents.SubmitPause) // the harness takes the command before the next text comes
	}
	r.mu.Lock()
	if !submitted {
		if typed == "" {
			turn.typed, turn.typedIn = "", ""
		} else if !command && oldRename.typed != "" && typed == oldRename.typed {
			p.rename = oldRename
			if sure {
				p.rename.keys = r.registry.PersonKeys(cmd.ID)
			}
			turn.typed, turn.typedIn = "", ""
		} else {
			turn.typed, turn.typedIn = typed, cmd.ID
			if sure { // else the person's change stays known, and their text is never sent for them
				turn.keys = r.registry.PersonKeys(cmd.ID)
			}
		}
		if command && typed != "" && left.typedIn == cmd.ID && strings.HasPrefix(left.typed, typed) {
			// Nothing of the name is typed yet. It may come with a hook first, and no /rename is typed only to
			// erase what is left.
			p.left, p.rename = heldTurn{typed: typed, typedIn: cmd.ID, keys: turn.keys}, heldTurn{}
		}
		return false
	}
	return (remoteControl || clears) && !r.closed && (len(p.held) > 0 || r.commandWaitsLocked(agent))
}

// commandWaitsLocked reports whether a command of the platform waits for the prompt.
func (r *AgentRuntime) commandWaitsLocked(agent *runtimeAgent) bool {
	return r.renameWaitsLocked(agent) || r.remoteControlWaitsLocked(agent) || r.goalEndsLocked(agent)
}

// retryHeldLocked tries the held turns, a waiting command and the session's new name again
// until none is left or the harness has stopped. Turns left by a stopped harness go to the next one.
func (r *AgentRuntime) retryHeldLocked(agent *runtimeAgent) {
	if agent.person.retrying || (len(agent.person.held) == 0 && !r.commandWaitsLocked(agent)) {
		return
	}
	agent.person.retrying = true
	time.AfterFunc(r.heldTurnRetry, func() {
		r.typeHeld(agent)
		r.mu.Lock()
		defer r.mu.Unlock()
		agent.person.retrying = false
		if !r.closed && r.agents[agent.agentID] == agent && r.runningLocked(agent) != nil {
			r.retryHeldLocked(agent)
		}
	})
}
