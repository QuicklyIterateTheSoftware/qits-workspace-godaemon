package workspacemode

import (
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/termscreen"
)

// Antigravity sends its first hook with its first turn, so the first message to a terminal that was
// opened without one would wait for ever (qits-5269). Only there, the input line on the screen counts
// as the first hook does. codingagents.ReadAgyScreen has the rule; nothing of the screen is kept or logged.

// agyPrompt tells how long the input line has been there, untouched by the person.
type agyPrompt struct {
	since  time.Time // zero while it is not there
	keys   uint64    // commands.PersonKeys
	cursor bool      // it was seen since then; a drawn one may blink
}

// look takes in what the screen shows now, and what keys was before that.
func (p *agyPrompt) look(seen codingagents.AgyScreen, keys uint64, now time.Time) {
	switch {
	case seen != codingagents.AgyAtPrompt && seen != codingagents.AgyCursorNotThere:
		*p = agyPrompt{}
		return
	case p.since.IsZero() || p.keys != keys:
		*p = agyPrompt{since: now, keys: keys}
	}
	p.cursor = p.cursor || seen == codingagents.AgyAtPrompt
}

func (p *agyPrompt) steady(now time.Time, settle time.Duration) bool {
	return !p.since.IsZero() && p.cursor && now.Sub(p.since) >= settle
}

// watchAgyStart follows the start of an Antigravity terminal. shows: nothing was said to it at its
// launch, so it is shown as idle soon. resumed: the session was resumed with --conversation.
func (r *AgentRuntime) watchAgyStart(agent *runtimeAgent, commandID, sessionID, directory string, shows, resumed bool) {
	if r.registry == nil {
		return
	}
	end, drawn := r.registry.DrawScreen(commandID) // before a viewer gives the terminal another size
	if drawn {
		defer end()
	}
	if shows {
		r.watchAgyReady(agent, commandID, sessionID)
	}
	if drawn {
		r.awaitAgyPrompt(agent, commandID, directory, resumed)
	}
}

// awaitAgyPrompt lets held turns be typed once the input line has been on the screen for agyReadySettle.
// It ends without that at the first hook, or with the command.
func (r *AgentRuntime) awaitAgyPrompt(agent *runtimeAgent, commandID, directory string, resumed bool) {
	var prompt agyPrompt
	told, began := false, time.Now()
	for {
		mark := r.registry.OutputMark(commandID)
		keys := r.registry.PersonKeys(commandID) // counted before the terminal has them
		seen := r.agyScreen(commandID, directory, resumed)
		now := time.Now()
		prompt.look(seen, keys, now)
		if !r.agyStarting(agent, commandID) {
			return
		}
		if prompt.steady(now, r.agyReadySettle) && r.agyPromptSeen(agent, commandID, directory, resumed, prompt.keys) {
			return
		}
		if !told && now.Sub(began) > r.terminalTurns.timeout {
			told = true
			r.logger.Info("Antigravity's input line is not on its screen; its turns stay held until it is, or until its first hook",
				"agentId", agent.agentID, "commandId", commandID, "result", string(seen))
		}
		// Every output is looked at, and between two of them the person's keys and the time.
		r.registry.AwaitOutput(commandID, mark, max(time.Millisecond, r.agyReadySettle/4))
	}
}

func (r *AgentRuntime) agyScreen(commandID, directory string, resumed bool) codingagents.AgyScreen {
	seen := codingagents.AgyScreenUnsure
	r.registry.LookAtScreen(commandID, func(screen *termscreen.Screen) {
		if resumed {
			seen = codingagents.ReadAgyResumedScreen(screen, directory)
		} else {
			seen = codingagents.ReadAgyScreen(screen, directory)
		}
	})
	return seen
}

// agyStarting reports whether commandID runs and has sent no hook.
func (r *AgentRuntime) agyStarting(agent *runtimeAgent, commandID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.agyStartingLocked(agent, commandID) && r.registry.Session(commandID) != nil
}

func (r *AgentRuntime) agyStartingLocked(agent *runtimeAgent, commandID string) bool {
	cmd := r.runningLocked(agent)
	return !r.closed && r.agents[agent.agentID] == agent && cmd != nil && cmd.ID == commandID &&
		agent.person.hooked != commandID && !r.terminalTurns.IsStarted(commandID)
}

// agyPromptSeen takes the input line on the screen for the first hook. False when it is gone again, or
// when the person has pressed a key since keys was counted. Their next key waits meanwhile.
func (r *AgentRuntime) agyPromptSeen(agent *runtimeAgent, commandID, directory string, resumed bool, keys uint64) bool {
	end, ok := r.registry.HoldInputLine(commandID)
	if !ok {
		return false
	}
	seen := r.takeAgyPrompt(agent, commandID, directory, resumed, keys)
	end()
	if seen {
		r.logger.Info("Antigravity's input line is on its screen; held turns are typed now", "agentId", agent.agentID, "commandId", commandID)
		r.typeHeld(agent)
	}
	return seen
}

func (r *AgentRuntime) takeAgyPrompt(agent *runtimeAgent, commandID, directory string, resumed bool, keys uint64) bool {
	p := &agent.person
	p.line.Lock()
	defer p.line.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := r.agyScreen(commandID, directory, resumed)
	if (seen != codingagents.AgyAtPrompt && seen != codingagents.AgyCursorNotThere) ||
		r.registry.PersonKeys(commandID) != keys || !r.agyStartingLocked(agent, commandID) {
		return false
	}
	// The keys so far went into a dialog, or are erased: the line is empty.
	r.registry.MarkDraft(commandID, false)
	r.observePersonLocked(agent, commandID, HarnessHook{Event: "SessionStart", At: time.Now()}, false)
	r.terminalTurns.Started(commandID)
	r.dialogsEndedLocked(agent, commandID) // types a work agent's /rename
	return true
}
