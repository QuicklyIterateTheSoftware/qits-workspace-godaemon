package workspacemode

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// The daemon's own Esc (qits-5775). On an Esc before the first answer Claude Code puts the prompt back into the
// input line, and no hook tells of it. A text of the platform is erased before the next one is typed, and
// taken_back.go gives it to the model again. Anything else counts as a person's draft.

const (
	// escPause is how far two Escs are apart: a second one after half a second clears Claude Code's input line,
	// or opens its Rewind menu.
	escPause = 1500 * time.Millisecond
	// lateHook is how long after the Esc the hook of a prompt may come that was sent before it. Matches the
	// 5 s hook curl timeout; post-Esc person prompts are excluded by PersonKeys and post-Esc platform messages
	// by their since/typedAt timestamps.
	lateHook = 5 * time.Second

	compactCommand = "/compact"
)

// lastPrompt is what the main conversation got last.
type lastPrompt struct {
	commandID, text, promptID string
	at                        time.Time
	file                      string // the session file, and its size then
	offset                    int64
	compact                   bool // a /compact that the daemon typed; no hook has the text
	opening                   bool // the launch gave it, and nobody had pressed a key
	// queued: it may have waited behind a running turn. Then it can begin after that turn's Stop or Esc, without a hook.
	queued bool
	// stops and interrupts are the counts when this prompt arrived; done marks it confirmed stayed or stopped.
	stops      uint64
	interrupts uint64
	done       bool
	// with are the prompts that wait in the queue with it. Claude Code sends them as one, and puts them back so.
	with []*lastPrompt
}

// cameBack is a person's prompt that may be in the input line. The draft mark for it is the daemon's own.
type cameBack struct {
	prompt     *lastPrompt
	keys       uint64   // commands.PersonKeys then
	escaped    int64    // the size of the session file at the Esc
	late       bool     // the answer before the prompt may be written after that
	otherTurns []string // promptIDs of non-queued turns that began after this prompt
}

// lastEscape is the daemon's last Esc, with commands.PersonKeys then.
type lastEscape struct {
	at        time.Time
	commandID string
	keys      uint64
}

// Interrupt sends an Esc to a running terminal harness.
func (r *AgentRuntime) Interrupt(agentID string) (InterruptOutcome, error) {
	r.mu.Lock()
	agent, err := r.knownLocked(agentID)
	if err != nil {
		r.mu.Unlock()
		return InterruptOutcomeNoHarness, err
	}
	cmd := r.runningLocked(agent)
	r.mu.Unlock()
	if cmd == nil {
		return InterruptOutcomeNoHarness, nil
	}
	if cmd.Kind != apigen.CommandKindTerminal {
		return InterruptOutcomeNotTerminal, nil
	}
	if !r.terminalTurns.IsStarted(cmd.ID) {
		return InterruptOutcomeNotStarted, nil
	}
	if r.escape(agent, *cmd) {
		return InterruptOutcomeInterrupted, nil
	}
	return InterruptOutcomeNoHarness, nil
}

// escape sends the Esc alone: not into a text that is being typed, not soon after another one, and with nothing
// right behind it. The person's keys wait meanwhile.
func (r *AgentRuntime) escape(agent *runtimeAgent, cmd commands.Command) bool {
	agent.escaping.Lock()
	defer agent.escaping.Unlock()
	_, end, claimed := r.registry.HoldTyping(cmd.ID, messageLineWait)
	if claimed == commands.GuardedInputNotRunning {
		return false
	}
	alone := claimed == commands.GuardedInputWritten
	if alone {
		defer end()
	}
	for {
		wait := escPause - time.Since(r.registry.InterruptedAt(cmd.ID))
		if wait <= 0 {
			break
		}
		time.Sleep(wait)
	}
	if !alone || !isClaude(cmd) || agent.adhoc { // qits-workspaces interrupts no ad-hoc agent
		return r.writeEscape(agent, cmd.ID)
	}
	r.mu.Lock()
	prompt := r.mayComeBackLocked(agent, cmd.ID)
	agent.escaped = lastEscape{at: time.Now(), commandID: cmd.ID, keys: r.registry.PersonKeys(cmd.ID)}
	var size int64
	if prompt != nil {
		size = transcript.Size(prompt.file)
	}
	r.mu.Unlock()
	if !r.writeEscape(agent, cmd.ID) {
		return false
	}
	if prompt != nil {
		r.mu.Lock()
		r.cameBackLocked(agent, prompt, size)
		r.mu.Unlock()
	}
	time.Sleep(codingagents.SubmitPause)
	go func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lookCameBackLocked(agent, cmd.ID)
	}()
	return true
}

// writeEscape writes the Esc, and has the end of the turn watched (interrupt_idle.go).
func (r *AgentRuntime) writeEscape(agent *runtimeAgent, commandID string) bool {
	_, title := r.registry.TerminalTitle(commandID)
	if !r.registry.Interrupt(commandID) {
		return false
	}
	r.maybeWatchInterrupt(agent, commandID, title)
	return true
}

// notePromptLocked keeps the prompt of a UserPromptSubmit. opening: the launch gave a turn that had not begun.
// existingTurn: hook.PromptID already appears in the session file, proving this prompt was queued behind a running turn.
func (r *AgentRuntime) notePromptLocked(agent *runtimeAgent, commandID string, hook HarnessHook, opening, existingTurn bool) {
	last := agent.prompt
	if last != nil && last.commandID != commandID {
		last = nil
	}
	if last != nil && hook.PromptID == last.promptID && strings.HasPrefix(hook.Prompt, goalSet) {
		return // a goal that is set in the middle of a turn begins none
	}
	hooks := agent.hooksOf(commandID)
	interrupts := r.registry.Interrupts(commandID)
	p := &lastPrompt{commandID: commandID, text: hook.Prompt, promptID: hook.PromptID, at: time.Now(),
		file: r.sessionFileLocked(agent, commandID), opening: opening && r.registry.PersonKeys(commandID) == 0,
		stops: hooks.stops, interrupts: interrupts}
	p.offset = transcript.Size(p.file)
	if hook.PromptID != "" {
		same := last != nil && last.promptID == hook.PromptID
		p.queued = same ||
			(last != nil && last.queued && hooks.stopped == last.promptID && interrupts == last.interrupts) ||
			existingTurn
		if same && last.queued {
			p.with = append(slices.Clone(last.with), last)
		}
	}
	if !p.queued && p.promptID != "" {
		for _, b := range agent.cameBack {
			if b.prompt.commandID == commandID && !slices.Contains(b.otherTurns, p.promptID) {
				b.otherTurns = append(b.otherTurns, p.promptID)
			}
		}
	}
	agent.prompt = p
	// One that was sent just before the Esc: it was not known then.
	e := agent.escaped
	if e.commandID != commandID || e.keys != r.registry.PersonKeys(commandID) || p.at.Sub(e.at) > lateHook {
		return
	}
	if m := agent.message; m != nil && m.commandID == commandID && (m.typedAt.After(e.at) || m.since.After(e.at)) &&
		transcript.SameText(p.text, m.text) {
		return // a platform message started or typed after the Esc
	}
	if strings.HasPrefix(strings.TrimSpace(p.text), "<task-notification>") {
		return // Claude Code starts background-task notifications after the Esc; they never come back into the line
	}
	if r.mayComeBackLocked(agent, commandID) == p {
		r.cameBackLocked(agent, p, p.offset)
		time.AfterFunc(codingagents.SubmitPause, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if !r.closed {
				r.lookCameBackLocked(agent, commandID)
			}
		})
	}
}

// mayComeBackLocked is the prompt that an Esc now may put back into the input line, or nil.
func (r *AgentRuntime) mayComeBackLocked(agent *runtimeAgent, commandID string) *lastPrompt {
	person := &agent.person
	if _, main := person.asking[""]; person.hooked == commandID && (main || person.dialogOpen()) {
		return nil
	}
	if r.registry.HasDraft(commandID) && !r.ownMarkLocked(agent, commandID) {
		return nil
	}
	hooks, p := agent.hooksOf(commandID), agent.prompt
	if p != nil && p.commandID != commandID {
		p = nil
	}
	idle := hooks.idleSince
	if person.hooked == commandID && person.idle && person.closed.After(idle) {
		idle = person.closed // an Esc ended the turn in one of its calls
	}
	// A queued prompt may run without a hook of its own, until its own turn stops or is confirmed answered.
	runs := p != nil && !p.done && (idle.IsZero() || idle.Before(p.at) || p.compact ||
		p.queued && !(hooks.stops > p.stops && hooks.stopped != "" && hooks.stopped != p.promptID))
	if m := agent.message; m != nil && m.state == apigen.AgentMessageStateTyped.String() && m.commandID == commandID && m.typings > 0 && !m.goal &&
		(p == nil || m.typedAt.After(p.at)) && (idle.IsZero() || m.typedAt.After(idle) || person.opening) && (!runs || agent.isPlatforms(p)) {
		// No hook has told of it yet. Behind a person's prompt it is left out: it may have missed the main
		// conversation, and then the person's text comes back.
		sent := &lastPrompt{commandID: commandID, text: m.text, at: m.typedAt}
		if runs {
			sent.with = append(slices.Clone(p.with), p)
		}
		return sent
	}
	if !runs || strings.HasPrefix(strings.TrimSpace(p.text), goalCommand) { // a goal stays
		return nil
	}
	return p
}

// isPlatforms reports whether all of p is the platform's. A text that a person added a word to is theirs.
func (a *runtimeAgent) isPlatforms(p *lastPrompt) bool {
	for _, one := range append(slices.Clone(p.with), p) {
		m := a.message
		if !one.compact && !one.opening &&
			!(m != nil && m.commandID == one.commandID && (m.typings > 0 || m.giving) && transcript.SameText(one.text, m.text)) &&
			!slices.ContainsFunc(a.taken, func(t *takenMessage) bool {
				return t.commandID == one.commandID && transcript.SameText(one.text, t.text)
			}) {
			return false
		}
	}
	return true
}

// cameBackLocked notes that p may be in the input line now. escaped was the size of its session file at the Esc.
func (r *AgentRuntime) cameBackLocked(agent *runtimeAgent, p *lastPrompt, escaped int64) {
	if !agent.isPlatforms(p) {
		if !r.ownMarkLocked(agent, p.commandID) {
			agent.cameBack = nil
		}
		agent.cameBack = append(withoutPrompt(agent.cameBack, p), &cameBack{prompt: p, keys: r.registry.PersonKeys(p.commandID),
			escaped: escaped, late: agent.escaped.at.Sub(p.at) < takenBackSettle})
		r.registry.MarkDraft(p.commandID, true)
		r.logger.Info("an interrupted prompt may be in the input line again; it counts as the person's draft",
			"agentId", agent.agentID, "commandId", p.commandID)
		return
	}
	if r.ownMarkLocked(agent, p.commandID) {
		return // the person's text is in the line
	}
	if p.opening {
		r.oweOpeningLocked(agent, p)
	}
	line := ""
	for _, one := range append(slices.Clone(p.with), p) {
		line += codingagents.TurnOneLine(one.text) + "  " // a "/compact" comes back with a space behind it
	}
	// Backspace does nothing in an empty line, so too much of it does no harm. Too little does.
	if utf8.RuneCountInString(line) > utf8.RuneCountInString(r.registry.Left(p.commandID)) {
		r.registry.SetLeft(p.commandID, line)
	}
	r.logger.Info("an interrupted text of the platform may be in the input line again; the next text erases it",
		"agentId", agent.agentID, "commandId", p.commandID)
}

// oweOpeningLocked keeps the whole opening prompt as what may have to be given again: it can have more than the
// message that it was started with.
func (r *AgentRuntime) oweOpeningLocked(agent *runtimeAgent, p *lastPrompt) {
	for i, t := range agent.taken {
		if t.commandID == p.commandID && transcript.ContainsText(p.text, t.text) {
			whole := *t // a look into the session files may read the old one without the lock
			whole.text = p.text
			agent.taken = slices.Clone(agent.taken)
			agent.taken[i] = &whole
			return
		}
	}
	if m := agent.message; m != nil && m.commandID == p.commandID && transcript.ContainsText(p.text, m.text) {
		return // its own hook is still on the way
	}
	agent.taken = append(agent.taken, &takenMessage{text: p.text, told: p.at, commandID: p.commandID,
		file: p.file, offset: p.offset, promptID: p.promptID, unopened: p.offset == 0})
}

// ownMarkLocked reports whether the draft mark is the daemon's own, and no key was pressed since.
func (r *AgentRuntime) ownMarkLocked(agent *runtimeAgent, commandID string) bool {
	return len(agent.cameBack) > 0 && agent.cameBack[0].prompt.commandID == commandID &&
		agent.cameBack[0].keys == r.registry.PersonKeys(commandID) && r.registry.HasDraft(commandID)
}

// withoutPrompt is a new list.
func withoutPrompt(list []*cameBack, p *lastPrompt) []*cameBack {
	return slices.DeleteFunc(slices.Clone(list), func(b *cameBack) bool { return b.prompt == p })
}

// stayedLocked: p is not in the input line. The mark goes with the last such prompt.
func (r *AgentRuntime) stayedLocked(agent *runtimeAgent, p *lastPrompt) {
	if len(agent.cameBack) == 0 {
		return
	}
	keys := agent.cameBack[0].keys
	if agent.cameBack = withoutPrompt(agent.cameBack, p); len(agent.cameBack) == 0 {
		r.registry.ClearDraft(p.commandID, keys)
	}
}

// lookCameBackLocked takes the daemon's own draft mark away when the session file shows that the prompts stayed in the
// conversation. It releases r.mu to read.
func (r *AgentRuntime) lookCameBackLocked(agent *runtimeAgent, commandID string) {
	if !r.ownMarkLocked(agent, commandID) {
		return
	}
	for _, b := range agent.cameBack {
		p := b.prompt
		file, offset, text, escaped, late := p.file, p.offset, p.text, b.escaped, b.late
		r.mu.Unlock()
		fate := r.lookBack(file, offset, text, "", false)
		stayed := fate.Found && fate.Answered
		if !fate.Found && !fate.Queued && !late { // the file has a command of the person in other words
			stayed = r.lookBack(file, escaped, text, "", false).Answered
		}
		r.mu.Lock()
		// Behind a later prompt it can be that one's answer.
		var own bool
		if p.queued {
			own = fate.Found && fate.PromptID != "" && !slices.Contains(b.otherTurns, fate.PromptID)
		} else {
			own = fate.Found && p.promptID != "" && fate.PromptID == p.promptID
		}
		if stayed && (own || agent.prompt == p) && slices.Contains(agent.cameBack, b) {
			p.done = true
			r.stayedLocked(agent, p)
		}
	}
}

// turnStoppedLocked: the main conversation's turn promptID ended by itself.
func (r *AgentRuntime) turnStoppedLocked(agent *runtimeAgent, commandID, promptID string) {
	for _, b := range agent.cameBack {
		if p := b.prompt; p.commandID == commandID && promptID != "" && promptID == p.promptID && !p.queued {
			p.done = true
			r.stayedLocked(agent, p)
		}
	}
	if !r.ownMarkLocked(agent, commandID) {
		return
	}
	go func() {
		r.mu.Lock()
		if !r.closed {
			r.lookCameBackLocked(agent, commandID)
		}
		still := !r.closed && r.ownMarkLocked(agent, commandID)
		r.mu.Unlock()
		if !still {
			return
		}
		time.Sleep(takenBackSettle)
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.closed {
			r.lookCameBackLocked(agent, commandID)
		}
	}()
}

// typesCompactLocked notes text if it is a /compact that goes to a work agent's Claude Code. undo is for one that
// was not typed.
func (r *AgentRuntime) typesCompactLocked(agent *runtimeAgent, cmd commands.Command, text string) (undo func()) {
	if !isClaude(cmd) || strings.TrimSpace(text) != compactCommand {
		return func() {}
	}
	before, p := agent.prompt, &lastPrompt{commandID: cmd.ID, text: text, at: time.Now(), compact: true}
	agent.prompt = p
	return func() {
		if agent.prompt == p {
			agent.prompt = before
		}
	}
}
