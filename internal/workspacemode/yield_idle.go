package workspacemode

import (
	"net/http"
	"os"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// DefaultRestSettle is how long a harness has to be idle, and its terminal without a new text of the
// platform, before YieldIdle stops it. A queued prompt starts its turn right after a Stop, and the hook
// of a typed one comes a moment after its Enter.
const DefaultRestSettle = 3 * time.Second

// DefaultGoalStall is how long a session with an active unmet /goal may go without a hook or a transcript
// write before YieldIdle treats it as stalled and stops the harness.
const DefaultGoalStall = 5 * time.Minute

// YieldIdle is Yield for a harness that is at rest (qits-5513). waits is why the harness was not stopped,
// zero when it was, or when none runs. The input line is held from the check until the harness has ended.
func (r *AgentRuntime) YieldIdle(agentID, sessionID string) (yielded bool, waits apigen.AgentNotAtRestReason, err error) {
	r.mu.Lock()
	agent, unknown := r.knownLocked(agentID)
	if unknown != nil {
		r.mu.Unlock()
		return false, waits, r.requireExists(agentID) // not started, so nothing runs
	}
	if agent.launches > 0 {
		r.mu.Unlock()
		return false, apigen.AgentNotAtRestReasonStarting, nil
	}
	cmd := r.runningLocked(agent)
	if cmd == nil {
		r.mu.Unlock()
		return false, waits, nil
	}
	stopping, waits := r.stoppingLocked(cmd.ID), sessionWaits(agent, sessionID)
	file := r.sessionFileLocked(agent, cmd.ID)
	stops := agent.hooksOf(cmd.ID).stops
	checkGoal := cmd.Kind == apigen.CommandKindTerminal && (isClaude(*cmd) || cmd.AgentType == apigen.AgentTypeAgy.String())
	r.mu.Unlock()
	if stopping { // by another call, which this one waits for
		return true, apigen.AgentNotAtRestReason{}, r.endHarness(cmd.ID)
	}
	if !waits.IsZero() {
		return false, waits, nil
	}

	// Asked before the locks, as the hooks take them in the other order.
	busy := r.inFlight(cmd.ID)
	var goalActive bool
	var goalMod time.Time
	if checkGoal && stops > 0 && file != "" {
		_, goalActive, _ = transcript.LastGoal(file)
		if goalActive {
			if info, err := os.Stat(file); err == nil {
				goalMod = info.ModTime()
			}
		}
	}
	end, ok := r.registry.HoldInputLine(cmd.ID)
	if !ok {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.runningLocked(agent) == nil {
			return false, waits, nil
		}
		return false, apigen.AgentNotAtRestReasonLineBusy, nil
	}
	defer end()
	if waits = r.stopAtRest(agent, *cmd, sessionID, busy, goalActive, goalMod); !waits.IsZero() {
		return false, waits, nil
	}
	return true, waits, r.endHarness(cmd.ID)
}

// stopAtRest marks cmd as stopped by the daemon if its harness is at rest. From then on no text of the
// platform goes to it. The caller holds the input line.
func (r *AgentRuntime) stopAtRest(agent *runtimeAgent, cmd commands.Command, sessionID string, busy, goalActive bool, goalMod time.Time) apigen.AgentNotAtRestReason {
	agent.person.line.Lock() // no hook comes in between
	defer agent.person.line.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.supersededLocked(agent, cmd.ID) || agent.launches > 0 {
		return apigen.AgentNotAtRestReasonLineBusy
	}
	if waits := sessionWaits(agent, sessionID); !waits.IsZero() {
		return waits
	}
	if waits := r.restWaitsLocked(agent, cmd, goalActive, goalMod); !waits.IsZero() {
		return waits
	}
	if busy {
		return apigen.AgentNotAtRestReasonWorking
	}
	r.markStoppingLocked(cmd.ID, &KillWatchOwner{AgentID: agent.agentID, StoppedBy: "yield"})
	return apigen.AgentNotAtRestReason{}
}

// sessionWaits tells whether the agent runs another session than the asked one. Kimi and Antigravity
// have none until a hook names it.
func sessionWaits(agent *runtimeAgent, asked string) (waits apigen.AgentNotAtRestReason) {
	switch agent.sessionID {
	case "":
		return apigen.AgentNotAtRestReasonStarting
	case asked:
		return waits
	}
	return apigen.AgentNotAtRestReasonOtherSession
}

// restWaitsLocked is why cmd's harness is not at rest. What is not known counts as not at rest.
func (r *AgentRuntime) restWaitsLocked(agent *runtimeAgent, cmd commands.Command, goalActive bool, goalMod time.Time) (waits apigen.AgentNotAtRestReason) {
	dialog, p := r.dialogLocked(agent, cmd.ID), &agent.person
	settled := p.idleAt
	if p.wrote.After(settled) {
		settled = p.wrote
	}
	switch m := agent.message; {
	case dialog == apigen.AgentTurnResultReasonStarting.String(), p.hooked != cmd.ID:
		return apigen.AgentNotAtRestReasonStarting
	case dialog == apigen.AgentTurnResultReasonDialog.String():
		return apigen.AgentNotAtRestReasonDialog
	case !p.idle:
		return apigen.AgentNotAtRestReasonWorking
	case r.inputLineLocked(p, cmd.ID).draft:
		return apigen.AgentNotAtRestReasonDraft
	case p.background, len(p.asking) > 0:
		return apigen.AgentNotAtRestReasonBackgroundWork
	case p.atPrompt != cmd.ID:
		return apigen.AgentNotAtRestReasonWorking
	case p.keys != r.registry.OtherKeys(cmd.ID):
		// The person sent something whose hook has not come yet, or a menu may be open.
		return apigen.AgentNotAtRestReasonDialog
	case m != nil && m.giving:
		return apigen.AgentNotAtRestReasonLineBusy
	case m != nil && m.commandID == cmd.ID && m.state == apigen.AgentMessageStateTyped.String():
		return apigen.AgentNotAtRestReasonWorking // its turn has not begun
	case r.registry.ChatSentAt(cmd.ID).After(p.idleAt), time.Since(settled) < r.restSettle:
		return apigen.AgentNotAtRestReasonWorking
	case r.goalEndsLocked(agent):
		return apigen.AgentNotAtRestReasonWorking
	case goalActive && agent.hooksOf(cmd.ID).stops > 0:
		lastActivity := settled
		if goalMod.After(lastActivity) {
			lastActivity = goalMod
		}
		if time.Since(lastActivity) < r.goalStall {
			return apigen.AgentNotAtRestReasonWorking
		}
	}
	return waits
}

// endHarness stops commandID and waits for its end.
func (r *AgentRuntime) endHarness(commandID string) error {
	r.registry.Terminate(commandID)
	if cmd, ok := r.store.Find(commandID); ok && cmd.IsRunning() {
		return newAgentWorktreeError(http.StatusServiceUnavailable, "The agent's harness has not ended yet. Ask again.")
	}
	return nil
}

// stoppingLocked reports whether the daemon stops commandID, or has stopped it.
func (r *AgentRuntime) stoppingLocked(commandID string) bool {
	_, stopping := r.daemonStops[commandID]
	return stopping
}

// chatStoppingLocked refuses a turn for a chat that is being stopped: the text would be lost.
func (r *AgentRuntime) chatStoppingLocked(cmd *commands.Command) error {
	if cmd == nil || cmd.Kind != apigen.CommandKindChat || !r.stoppingLocked(cmd.ID) {
		return nil
	}
	return newAgentWorktreeError(http.StatusServiceUnavailable, "The agent's harness is being stopped. Send it again.")
}
