package workspacemode

import (
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// The end of the platform's own goal (qits-5771). Claude Code does not let an agent stop while its goal is unmet,
// so qits-workspaces has it cleared when what it names has to wait. That is typed as `/goal clear`, which starts no
// turn and which no hook tells of. For an ad-hoc agent it waits in typeHeld for an idle prompt, as a name does.
//
// A goal that the person set is never cleared. Whose it is, Claude Code's session file says, also after a relaunch,
// which restores the goal; Antigravity's does too.

// goalClearCommand ends the goal of a Claude Code session.
const goalClearCommand = goalCommand + "clear"

// formerGoalEnd is how each goal of the platform ended before qits-5771. One may still be active in a session.
const formerGoalEnd = "Or you gave it back, set a need, or said what it waits for."

// goalEnd is a goal of the platform that has to be cleared, or was, in the command in.
type goalEnd struct{ in, text string }

// ClearGoal ends the goal text of the agent's session, if that is the one it works on. The same call again tells
// what became of it, and types nothing twice.
func (r *AgentRuntime) ClearGoal(agentID, text string) (apigen.AgentGoalState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	agent, err := r.knownLocked(agentID)
	if err != nil {
		return apigen.AgentGoalState{}, err
	}
	cmd := r.runningLocked(agent)
	if cmd == nil {
		return apigen.AgentGoalStateWaiting, nil // its next launch restores the goal
	}
	if cmd.Kind != apigen.CommandKindTerminal || !isClaude(*cmd) {
		return apigen.AgentGoalStateUnsupported, nil
	}
	end := goalEnd{in: cmd.ID, text: text}
	if agent.goalCleared == end {
		return apigen.AgentGoalStateCleared, nil
	}
	if m := agent.message; m != nil && m.goal && m.state != apigen.AgentMessageStateTaken.String() {
		return apigen.AgentGoalStateWaiting, nil // which goal is the last one is not known yet
	}
	if agent.goalEnds != end {
		goal, active, known := r.lastGoalLocked(agent, cmd.ID)
		if now := r.runningLocked(agent); now == nil || now.ID != cmd.ID || r.agents[agentID] != agent {
			return apigen.AgentGoalStateWaiting, nil
		}
		if known && (!active || !transcript.SameText(goal, text)) || !known && agent.personGoal == cmd.ID {
			return apigen.AgentGoalStateNotActive, nil
		}
	}
	if agent.adhoc {
		agent.goalEnds = end
		r.mu.Unlock()
		r.typeHeld(agent)
		r.mu.Lock()
		r.retryHeldLocked(agent)
	} else if !agent.unheardLocked() && r.obstacleLocked(agent, *cmd) == "" {
		r.mu.Unlock()
		typed := r.commands.SendKeystrokesUnlessDraft(cmd.ID, goalClearCommand)
		r.mu.Lock()
		if typed == commands.GuardedInputWritten {
			agent.goalCleared = end
		}
	}
	if agent.goalCleared == end {
		return apigen.AgentGoalStateCleared, nil
	}
	return apigen.AgentGoalStateWaiting, nil
}

// goalEndsLocked reports whether the running session still has to get the `/goal clear`.
func (r *AgentRuntime) goalEndsLocked(agent *runtimeAgent) bool {
	if agent.goalEnds == (goalEnd{}) {
		return false
	}
	cmd := r.runningLocked(agent)
	return cmd != nil && cmd.ID == agent.goalEnds.in && cmd.Kind == apigen.CommandKindTerminal
}

// lastGoalLocked is transcript.LastGoal of the session of commandID. It releases r.mu to read.
func (r *AgentRuntime) lastGoalLocked(agent *runtimeAgent, commandID string) (text string, active, known bool) {
	file := r.sessionFileLocked(agent, commandID)
	if file == "" {
		return "", false, false
	}
	r.mu.Unlock()
	defer r.mu.Lock()
	return transcript.LastGoal(file)
}

// personsGoalLocked reports whether the agent's running harness works on a goal that the person set, which one of
// the platform's would replace. It may release r.mu.
func (r *AgentRuntime) personsGoalLocked(agent *runtimeAgent) bool {
	cmd := r.runningLocked(agent)
	if cmd == nil {
		return false
	}
	if goal, active, known := r.lastGoalLocked(agent, cmd.ID); known {
		return active && !strings.HasSuffix(goal, formerGoalEnd) &&
			(agent.lastGoal == "" || !transcript.SameStart(goal, agent.lastGoal))
	}
	return agent.personGoal == cmd.ID
}
