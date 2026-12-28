package workspacemode

import "slices"

// The person of an ad-hoc agent can hold every message of the platform (qits-5759). Unlike a draft or a
// menu, which are guessed from their keys, only their own word ends it.

// holdsMessages reports whether the person holds the platform's messages.
func (a *runtimeAgent) holdsMessages() bool { return a.adhoc && a.notificationsBlocked }

// NotificationsBlocked is commands.TerminalWatch's.
func (r *AgentRuntime) NotificationsBlocked(commandID string) (blocked, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent := r.agents[r.commandAgents[commandID]]
	if agent == nil || !agent.adhoc {
		return false, false
	}
	return agent.notificationsBlocked, true
}

// BlockNotifications is commands.TerminalWatch's.
func (r *AgentRuntime) BlockNotifications(commandID string, block bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent := r.agents[r.commandAgents[commandID]]
	if agent == nil || !agent.adhoc || agent.notificationsBlocked == block {
		return
	}
	agent.notificationsBlocked = block
	r.writeMetadata(agent)
	r.logger.Info("the person changed whether messages are held", "agentId", agent.agentID, "commandId", commandID, "blocked", block)
	go r.typeHeld(agent) // or erases what is left of one
}

// holdTurnLocked keeps a turn without an id. It starts no harness.
func (r *AgentRuntime) holdTurnLocked(agent *runtimeAgent, text string) AgentTurnResult {
	agent.person.held = append(agent.person.held, newHeldTurn(text))
	r.retryHeldLocked(agent)
	result := AgentTurnResult{Delivered: true, CommandID: agent.commandID, Held: true}
	if cmd, ok := r.store.Find(agent.commandID); ok {
		result.Kind = cmd.Kind.String()
	}
	return result
}

// eraseHeldLocked erases what an attempt left of the oldest held turn in the input line: the person's next
// Enter would send it. What they may have changed stays. It releases r.mu meanwhile.
func (r *AgentRuntime) eraseHeldLocked(agent *runtimeAgent, commandID string) {
	p := &agent.person
	turn := p.held[0]
	left := func(t *heldTurn) bool { return t.typedIn == commandID && t.typed != "" }
	if !left(turn) && !left(&p.rename) {
		return
	}
	r.mu.Unlock()
	defer r.mu.Lock()
	end, ok := r.registry.HoldInputLine(commandID)
	if !ok {
		return // tried again with the held turns
	}
	defer end()
	r.mu.Lock()
	if left(turn) && slices.Contains(p.held, turn) && turn.keys == r.registry.PersonKeys(commandID) {
		p.rename = heldTurn{typed: turn.typed, typedIn: turn.typedIn, keys: turn.keys}
		turn.typed, turn.typedIn = "", ""
	}
	r.mu.Unlock()
	r.BeforePersonInput(commandID)
}
