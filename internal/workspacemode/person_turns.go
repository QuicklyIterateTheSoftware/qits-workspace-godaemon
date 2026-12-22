package workspacemode

import (
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// DefaultHeldTurnRetry is how often a turn held for a person is tried again.
const DefaultHeldTurnRetry = 2 * time.Second

// personTurns are the platform's turns for a terminal that a person types in (qits-4756). A turn
// typed into a half-written prompt would send both as one, and one typed into an open dialog could
// answer it, so each waits until the input line is free.
type personTurns struct {
	held       []string
	dialogOpen bool
	launchedAt time.Time
	retrying   bool
}

// personTurnLocked types text into the person's terminal, now or as soon as its input line is free.
func (r *AgentRuntime) personTurnLocked(agent *runtimeAgent, cmd *commands.Command, text string) AgentTurnResult {
	agent.person.held = append(agent.person.held, text)
	r.typeHeldLocked(agent, cmd)
	r.retryHeldLocked(agent)
	return AgentTurnResult{
		Delivered: true,
		CommandID: cmd.ID,
		Kind:      string(cmd.Kind),
		Held:      len(agent.person.held) > 0,
	}
}

// typeHeldLocked types the held turns in order, up to the first that has to wait.
func (r *AgentRuntime) typeHeldLocked(agent *runtimeAgent, cmd *commands.Command) {
	p := &agent.person
	if cmd.Kind == commands.CommandKindChat { // the agent's next session was started as a chat
		for len(p.held) > 0 && r.registry.ChatSend(cmd.ID, p.held[0]) {
			p.held = p.held[1:]
		}
		return
	}
	started := r.terminalTurns.IsStarted(cmd.ID) || time.Since(p.launchedAt) > r.terminalTurns.timeout
	for started && !p.dialogOpen && len(p.held) > 0 {
		if r.commands.SendKeystrokesUnlessDraft(cmd.ID, p.held[0]) != commands.GuardedInputWritten {
			return
		}
		p.held = p.held[1:]
	}
}

// retryHeldLocked tries the held turns again until none is left or the harness has stopped. Turns
// left by a stopped harness go to the next one.
func (r *AgentRuntime) retryHeldLocked(agent *runtimeAgent) {
	if agent.person.retrying || len(agent.person.held) == 0 {
		return
	}
	agent.person.retrying = true
	time.AfterFunc(r.heldTurnRetry, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		agent.person.retrying = false
		if r.closed || r.agents[agent.agentID] != agent {
			return
		}
		if cmd := r.runningLocked(agent); cmd != nil {
			r.typeHeldLocked(agent, cmd)
			r.retryHeldLocked(agent)
		}
	})
}
