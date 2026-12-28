package workspacemode

import (
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

const (
	defaultInterruptPollInterval = 150 * time.Millisecond
	defaultInterruptSettle       = 400 * time.Millisecond
	defaultInterruptWatchTimeout = 5 * time.Second
)

// interruptWatch tracks an active post-interrupt idle watch for one agent.
type interruptWatch struct {
	commandID      string
	busySeq        uint64
	titleSeqBefore uint64
	gen            uint64
	active         bool
}

// maybeWatchInterrupt starts (or preserves) a post-interrupt idle watch for a busy Claude Code
// terminal so that a turn aborted without a Stop hook returns to IDLE promptly (qits-5793).
func (r *AgentRuntime) maybeWatchInterrupt(agent *runtimeAgent, commandID string, titleSeqBefore uint64) {
	if agent == nil || commandID == "" || r.busySeq == nil || r.onInterruptIdle == nil || r.registry == nil {
		return
	}
	busySeq, busy := r.busySeq(commandID)
	if !busy {
		return
	}

	r.mu.Lock()
	if r.closed || r.agents[agent.agentID] != agent {
		r.mu.Unlock()
		return
	}
	// Process any newly arrived Esc/Ctrl-C on the main dialog before checking !p.asks().
	r.interruptedLocked(agent, commandID)

	cmd := r.runningLocked(agent)
	if cmd == nil || cmd.ID != commandID || cmd.Kind != apigen.CommandKindTerminal || !isClaude(*cmd) {
		r.mu.Unlock()
		return
	}
	p := &agent.person
	if p.hooked != commandID || p.asks() || p.limited {
		r.mu.Unlock()
		return
	}
	if agent.interruptWatch.active && agent.interruptWatch.commandID == commandID && agent.interruptWatch.busySeq == busySeq {
		// Keep the original titleSeqBefore across duplicate interrupts for the same busy turn.
		r.mu.Unlock()
		return
	}
	gen := agent.interruptWatch.gen + 1
	agent.interruptWatch = interruptWatch{
		commandID:      commandID,
		busySeq:        busySeq,
		titleSeqBefore: titleSeqBefore,
		gen:            gen,
		active:         true,
	}
	hookSeqBefore := p.hookSeq
	turnFile := p.turnFile
	turnOffset := p.turnOffset
	agentID := agent.agentID
	r.mu.Unlock()

	go r.watchInterruptIdle(agent, agentID, commandID, busySeq, hookSeqBefore, titleSeqBefore, turnFile, turnOffset, gen)
}

func (r *AgentRuntime) interruptWatchAlive(agent *runtimeAgent, commandID string, hookSeqBefore, gen uint64) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.agents[agent.agentID] != agent || agent.interruptWatch.gen != gen {
		return "", false
	}
	cmd := r.runningLocked(agent)
	if cmd == nil || cmd.ID != commandID {
		return "", false
	}
	p := &agent.person
	if p.hooked != commandID || p.hookSeq != hookSeqBefore || p.asks() || p.limited {
		return "", false
	}
	return r.sessionFileLocked(agent, commandID), true
}

func interruptTranscriptStatus(turnFile string, turnOffset int64, curFile string) transcript.InterruptState {
	status := transcript.InterruptNone
	if turnFile != "" {
		status = transcript.InterruptStatus(turnFile, turnOffset)
		if status == transcript.InterruptContinued {
			return transcript.InterruptContinued
		}
	}
	if curFile != "" && curFile != turnFile {
		other := transcript.InterruptStatus(curFile, 0)
		if other == transcript.InterruptContinued {
			return transcript.InterruptContinued
		}
		if other == transcript.InterruptEnded {
			status = transcript.InterruptEnded
		}
	}
	return status
}

func (r *AgentRuntime) watchInterruptIdle(
	agent *runtimeAgent,
	agentID, commandID string,
	busySeq, hookSeqBefore, titleSeqBefore uint64,
	turnFile string,
	turnOffset int64,
	gen uint64,
) {
	defer func() {
		r.mu.Lock()
		if agent.interruptWatch.gen == gen {
			agent.interruptWatch.active = false
		}
		r.mu.Unlock()
	}()

	pollInterval := r.interruptPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultInterruptPollInterval
	}
	settle := r.interruptSettle
	if settle < 0 {
		settle = defaultInterruptSettle
	}
	timeout := r.interruptWatchTimeout
	if timeout <= 0 {
		timeout = defaultInterruptWatchTimeout
	}

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var candidateSince time.Time
	for {
		curBusySeq, busy := r.busySeq(commandID)
		if !busy || curBusySeq != busySeq {
			return
		}
		curFile, ok := r.interruptWatchAlive(agent, commandID, hookSeqBefore, gen)
		if !ok {
			return
		}

		status := interruptTranscriptStatus(turnFile, turnOffset, curFile)
		if status == transcript.InterruptContinued {
			return
		}

		title, titleSeq := r.registry.TerminalTitle(commandID)
		titleIdle := titleSeq > titleSeqBefore && strings.HasPrefix(title, "✳ ")
		titleSpinning := titleSeq > titleSeqBefore && !strings.HasPrefix(title, "✳ ")

		candidate := (status == transcript.InterruptEnded || titleIdle) && !titleSpinning
		now := time.Now()
		if !candidate {
			candidateSince = time.Time{}
		} else {
			if candidateSince.IsZero() {
				candidateSince = now
			}
			if now.Sub(candidateSince) >= settle {
				// Re-verify before transitioning to IDLE.
				status = interruptTranscriptStatus(turnFile, turnOffset, curFile)
				if status == transcript.InterruptContinued {
					return
				}
				title, titleSeq = r.registry.TerminalTitle(commandID)
				titleIdle = titleSeq > titleSeqBefore && strings.HasPrefix(title, "✳ ")
				titleSpinning = titleSeq > titleSeqBefore && !strings.HasPrefix(title, "✳ ")
				if titleSpinning || (status != transcript.InterruptEnded && !titleIdle) {
					candidateSince = time.Time{}
				} else {
					if _, ok := r.interruptWatchAlive(agent, commandID, hookSeqBefore, gen); !ok {
						return
					}
					// Release r.mu and never hold p.line when calling onInterruptIdle (strict lock order).
					if !r.onInterruptIdle(commandID, busySeq) {
						return
					}
					var by string
					switch {
					case status == transcript.InterruptEnded && titleIdle:
						by = "both"
					case titleIdle:
						by = "title"
					default:
						by = "transcript"
					}
					r.logger.Info("claude terminal returned to idle after interrupt",
						"agentId", agentID, "commandId", commandID, "by", by)

					p := &agent.person
					p.line.Lock()
					r.mu.Lock()
					if !r.closed && r.agents[agentID] == agent && p.hooked == commandID &&
						p.hookSeq == hookSeqBefore && !p.asks() && !p.limited {
						p.idle = true
						p.idleAt = time.Now()
						p.background = true
						p.away = ""
						p.atPrompt = commandID
						p.keys = r.registry.OtherKeys(commandID)
						if agent.adhoc {
							r.retryHeldLocked(agent)
						}
					}
					r.mu.Unlock()
					p.line.Unlock()
					return
				}
			}
		}

		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-r.closedCh:
			return
		case <-ticker.C:
		}
	}
}
