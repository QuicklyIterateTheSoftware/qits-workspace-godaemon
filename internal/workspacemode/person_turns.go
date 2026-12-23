package workspacemode

import (
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// DefaultHeldTurnRetry is how often a turn held for a person is tried again.
const DefaultHeldTurnRetry = 2 * time.Second

// personTurns are the platform's turns for a terminal that a person works in (qits-4756). Text typed
// into a half-written prompt would send both as one, and text typed into a dialog could answer it. A
// working harness can open a dialog at any moment, so a turn waits until the hooks say that the
// harness is idle at its prompt.
type personTurns struct {
	held     []*heldTurn
	retrying bool

	// atPrompt is the command whose harness is idle at its prompt, or "": it works, asks, or is not
	// known. keys is commands.OtherKeys at that time: such a key pressed since then may have opened
	// a menu, which no hook tells. Text that is typed and erased again changes nothing (qits-4979).
	atPrompt string
	keys     uint64
	opening  bool   // the launch gave a first turn that has not begun
	lastSeq  uint64 // of the last hook, to skip replayed ones
	hooked   string // the last command that sent a hook
	warned   string // the last command that was warned about
}

type heldTurn struct {
	text  string
	since time.Time

	// What an attempt left in typedIn's input line without its Enter, and PersonKeys then.
	typed, typedIn string
	keys           uint64
}

func newHeldTurn(text string) *heldTurn { return &heldTurn{text: text, since: time.Now()} }

// observePersonLocked learns from one hook whether the harness is idle at its prompt.
func (r *AgentRuntime) observePersonLocked(agent *runtimeAgent, commandID string, activity AgentActivity) {
	p := &agent.person
	if activity.Seq != 0 {
		if activity.Seq <= p.lastSeq {
			return // the control socket is back and replays
		}
		p.lastSeq = activity.Seq
	}
	p.hooked = commandID
	idle := false
	switch V(activity.HookEvent) {
	case "SessionStart":
		if V(activity.Source) == "compact" {
			return // also happens in the middle of a turn
		}
		idle = !p.opening
	case "UserPromptSubmit":
		p.opening = false
		// The person pressed Enter on a turn that was left in the input line.
		if len(p.held) > 0 {
			turn := p.held[0]
			if line := codingagents.TurnOneLine(turn.text); turn.typedIn == commandID && turn.typed == line && strings.Contains(activity.Prompt, line) {
				p.held = p.held[1:]
				if m := agent.messageOfTurn(turn); m != nil {
					r.takenLocked(agent, m, time.UnixMilli(activity.At))
				}
			}
		}
	case "Stop":
		// Background work can open a dialog, or start the next turn, by itself. The hook must say that
		// there is none: a list that is missing or unreadable leaves AwaitingInput nil.
		idle = activity.AwaitingInput != nil && *activity.AwaitingInput &&
			(activity.BackgroundWork == nil || !*activity.BackgroundWork)
	case "Notification":
		if activity.AwaitingInput == nil {
			return // says nothing about the prompt, such as idle_prompt
		}
	}
	if idle {
		p.atPrompt, p.keys = commandID, r.registry.OtherKeys(commandID)
	} else if p.atPrompt == commandID {
		p.atPrompt = ""
	}
}

func (r *AgentRuntime) atPromptLocked(agent *runtimeAgent, commandID string) bool {
	cmd := r.runningLocked(agent)
	return !r.closed && r.agents[agent.agentID] == agent && cmd != nil && cmd.ID == commandID &&
		agent.person.atPrompt == commandID && agent.person.keys == r.registry.OtherKeys(commandID)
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
		Kind:      string(cmd.Kind),
		Held:      slices.Contains(agent.person.held, turn),
	}
}

// typeHeld types the oldest held turn if the harness is idle at its prompt. It types one only: that
// turn sets the harness to work.
func (r *AgentRuntime) typeHeld(agent *runtimeAgent) {
	p := &agent.person
	r.mu.Lock()
	defer r.mu.Unlock()
	cmd := r.runningLocked(agent)
	if r.closed || cmd == nil || len(p.held) == 0 {
		return
	}
	if cmd.Kind == commands.CommandKindChat { // the agent's next session was started as a chat
		for len(p.held) > 0 && r.registry.ChatSend(cmd.ID, p.held[0].text) {
			m := agent.messageOfTurn(p.held[0])
			p.held = p.held[1:]
			if m != nil {
				r.givenLocked(agent, m, cmd.ID)
			}
		}
		return
	}
	if !r.atPromptLocked(agent, cmd.ID) {
		if p.hooked != cmd.ID && p.warned != cmd.ID && time.Since(p.held[0].since) > r.terminalTurns.timeout {
			p.warned = cmd.ID
			r.logger.Warn("no hook from the harness yet; its turns stay held until one tells that it is idle",
				"agentId", agent.agentID, "commandId", cmd.ID, "held", len(p.held), "timeout", r.terminalTurns.timeout)
		}
		return
	}

	// The input line is claimed without r.mu: a keystroke in progress may have to end first.
	r.mu.Unlock()
	end, ok := r.registry.HoldInputLine(cmd.ID)
	r.mu.Lock()
	if !ok {
		return
	}
	defer end()
	if len(p.held) == 0 {
		return
	}
	turn := p.held[0]
	ready := func() bool {
		return r.atPromptLocked(agent, cmd.ID) && len(p.held) > 0 && p.held[0] == turn
	}
	if turn.typedIn != cmd.ID {
		turn.typed = ""
	}
	attempt := codingagents.PersonTurn{
		Text:      turn.text,
		Typed:     turn.typed,
		Untouched: turn.keys == r.registry.PersonKeys(cmd.ID),
		Idle: func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return ready()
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
			p.atPrompt = "" // until a hook says otherwise
			p.held = p.held[1:]
			if m != nil {
				r.givenLocked(agent, m, cmd.ID)
			}
			return true
		},
	}
	r.mu.Unlock()
	typed, sure, submitted := codingagents.TypePersonTurn(r.registry, cmd.ID, attempt)
	r.mu.Lock()
	if !submitted {
		turn.typed, turn.typedIn = typed, cmd.ID
		if sure { // else the person's change stays known, and their text is never sent for them
			turn.keys = r.registry.PersonKeys(cmd.ID)
		}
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
		r.typeHeld(agent)
		r.mu.Lock()
		defer r.mu.Unlock()
		agent.person.retrying = false
		if !r.closed && r.agents[agent.agentID] == agent && r.runningLocked(agent) != nil {
			r.retryHeldLocked(agent)
		}
	})
}
