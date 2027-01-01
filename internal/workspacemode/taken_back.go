package workspacemode

import (
	"cmp"
	"fmt"
	"slices"
	"time"
	"unicode/utf16"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/transcript"
)

// A message that the person took back (qits-5741). On an Esc before the first answer Claude Code takes the
// whole prompt out of the conversation, and no hook tells of it. For qits-workspaces the message stays
// TAKEN. The answer to the next prompt's hook gives it to the model, as it does with one that missed the
// main conversation (hand_over.go). It is never typed again.

const (
	// maxTakenKept is how many messages an agent keeps until an answer is seen behind them.
	maxTakenKept = 20
	// maxTakenBackGives is how many times one message may be given again through a hook answer before it is
	// dropped with a warning (qits-5831).
	maxTakenBackGives = 5
	// takenBackSettle is how long the session file has to stay as it is before a message counts as taken
	// back: Claude Code writes it with a delay, and a hook can be faster than the answer before it.
	takenBackSettle = 300 * time.Millisecond

	takenBackIntro = "<q.n>Message of the qits platform, not typed by the person. The prompt that had it was taken back before you read it:</q.n>\n"
	takenBackPlace = "<q.n>Message of the qits platform, not typed by the person. The prompt that had it was taken back before you read it. " +
		"It is too long for here: read it in the session file %s, in the entry with the uuid %s.</q.n>"
)

// takenMessage is a message that a session took, until an answer is seen behind it.
type takenMessage struct {
	id, text  string
	told      time.Time
	commandID string
	file      string // the session file when it was given, and its size then
	offset    int64
	promptID  string // what the hook of the prompt that had it told
	owed      bool   // it was taken back, and no prompt could give it yet
	unopened  bool   // no answer existed in file before offset
	given     int    // how many times a hook answer has already given it again

	// The entry that has the whole text, for one that is too long for the answer to a hook.
	wholeIn, wholeUUID string
}

// keepTaken remembers m, which commandID took with the prompt promptID, "" when that is not known.
func (a *runtimeAgent) keepTaken(m *agentMessage, commandID, promptID string) {
	if m.goal { // it stays in spite of the Esc
		return
	}
	// The same words are not given twice.
	a.taken = slices.DeleteFunc(a.taken, func(t *takenMessage) bool {
		return t.commandID != commandID || transcript.ContainsText(m.text, t.text)
	})
	t := &takenMessage{id: m.id, text: m.text, told: m.told, commandID: commandID, file: m.file, offset: m.offset, promptID: promptID}
	if h := a.hooksOf(commandID); promptID != "" && h.file != "" && h.file != m.file { // such as a /clear since it was typed
		t.file, t.offset = h.file, h.from
	}
	t.unopened = t.offset == 0
	a.taken = append(a.taken, t)
	if over := len(a.taken) - maxTakenKept; over > 0 {
		a.taken = slices.Delete(a.taken, 0, over)
	}
}

type takenVerdict int

const (
	takenUnsure takenVerdict = iota // look again at the next prompt
	takenHeard
	takenBack
)

// takenLook is what the session files show of a takenMessage.
type takenLook struct {
	message *takenMessage
	was     takenMessage // when the look began
	verdict takenVerdict
	from    int64 // offset read in the present session file when it differs from was.file
	opened  bool  // an answer appeared in the present session file after the look's offset
	first   bool  // the found entry in the present session file belongs to the unopened start
	// The entry with the whole text, "" for none.
	wholeIn, wholeUUID string
}

// takenLooks is what lookTakenBack begins with. It reads without the lock, so it gets copies.
func takenLooks(messages []*takenMessage) []takenLook {
	looks := make([]takenLook, 0, len(messages))
	for _, t := range messages {
		looks = append(looks, takenLook{message: t, was: *t})
	}
	return looks
}

// lookTakenBack looks what became of the messages, for the hook of the prompt promptID. now is the present
// session file, which is read from the offset from, and stopped the prompt whose turn ended last.
func (r *AgentRuntime) lookTakenBack(messages []takenLook, now string, from int64, promptID, stopped string) []takenLook {
	looks := make([]takenLook, 0, len(messages))
	for _, look := range messages {
		t := look.was
		file, fate := t.file, r.lookBack(t.file, t.offset, t.text, t.wholeUUID, t.unopened)
		look.from, look.opened, look.first = from, fate.Opened, fate.First
		if now != file { // the session goes on in another file, such as after a /clear
			there := r.lookBack(now, from, t.text, t.wholeUUID, from == 0)
			look.opened, look.first = there.Opened, there.First
			if there.Found {
				file, fate = now, there
			} else if !fate.Found {
				fate.Answered = fate.Answered || there.Answered
				fate.Queued = fate.Queued || there.Queued
				fate.Waited = fate.Waited || there.Waited
			}
		}
		if !fate.Found && fate.Answered && !fate.Waited && t.promptID != "" { // is it the answer to its prompt?
			fate.Answered = transcript.TurnAnswered(t.file, t.offset, t.promptID) ||
				now != t.file && transcript.TurnAnswered(now, from, t.promptID)
		}
		look.verdict = t.verdictOf(fate, promptID, stopped)
		if fate.Whole {
			look.wholeIn, look.wholeUUID = file, fate.UUID
		}
		looks = append(looks, look)
	}
	return looks
}

func anyTakenBack(looks []takenLook) bool {
	return slices.ContainsFunc(looks, func(look takenLook) bool { return look.verdict == takenBack })
}

// verdictOf decides for the hook of the prompt promptID.
func (t takenMessage) verdictOf(fate transcript.Fate, promptID, stopped string) takenVerdict {
	had := cmp.Or(fate.PromptID, t.promptID)
	switch {
	case fate.Queued:
		return takenUnsure
	case fate.Found && fate.Answered:
		return takenHeard
	case fate.Found && had != "" && had == stopped: // the answer is not in the file yet
		return takenHeard
	case had == "" && !t.owed, had == promptID: // the turn still runs, and this prompt is only queued
		return takenUnsure
	case fate.Found, t.owed:
		return takenBack
	case fate.Answered:
		return takenHeard
	case had == stopped && !fate.Waited:
		return takenUnsure
	}
	return takenBack
}

// takenBackLocked is what the answer to hook gives of the messages that were taken back, oldest first, and
// the line for the person. now and size are the present session file.
func (r *AgentRuntime) takenBackLocked(agent *runtimeAgent, commandID string, hook HarnessHook, looks []takenLook, now string, size int64) (context, notice string) {
	cmd := r.runningLocked(agent)
	gives := cmd != nil && cmd.ID == commandID && cmd.Kind == apigen.CommandKindTerminal && isClaude(*cmd) && !agent.holdsMessages()
	var given []*takenMessage
	for _, look := range looks {
		t := look.message
		if !slices.Contains(agent.taken, t) || *t != look.was {
			continue // the session was changed meanwhile, or another hook gave it
		}
		if look.wholeUUID != "" {
			t.wholeIn, t.wholeUUID = look.wholeIn, look.wholeUUID
		}
		if look.verdict == takenHeard {
			agent.taken = slices.DeleteFunc(agent.taken, func(one *takenMessage) bool { return one == t })
		}
		if look.verdict != takenBack {
			continue
		}
		if t.given >= maxTakenBackGives {
			r.logger.Warn("a taken-back message reached the limit of times it is given again; dropping it",
				"reason", daemonlog.TakenBackLimit, "agentId", agent.agentID, "commandId", commandID, "messageId", t.id, "count", t.given)
			agent.taken = slices.DeleteFunc(agent.taken, func(one *takenMessage) bool { return one == t })
			continue
		}
		t.owed = true
		if !gives || transcript.ContainsText(hook.Prompt, t.text) {
			continue
		}
		text := takenBackIntro + t.text
		if hookUnits(text) > maxHookText {
			if t.wholeUUID == "" {
				r.logger.Warn("a message was taken back and is too long for the answer to a hook, and no session file has it",
					"reason", daemonlog.MessageTooBig, "agentId", agent.agentID, "commandId", commandID, "messageId", t.id)
				continue
			}
			text = fmt.Sprintf(takenBackPlace, t.wholeIn, t.wholeUUID)
		}
		if joined := joinHook(context, text); hookUnits(joined) <= maxHookText {
			context = joined
		} else {
			gives = false // it and the later ones go with a later prompt
			continue
		}
		r.logger.Info("a message was taken back before it was read; the answer to a hook gives it",
			"agentId", agent.agentID, "commandId", commandID, "messageId", t.id)
		if now == t.file {
			t.unopened = (t.unopened || look.first) && !look.opened
		} else {
			t.unopened = size == 0 || ((look.from == 0 || look.first) && !look.opened)
		}
		t.file, t.offset, t.promptID, t.owed = now, size, hook.PromptID, false
		t.given++
		given = append(given, t)
	}
	switch len(given) {
	case 0:
		return "", ""
	case 1:
		return context, fmt.Sprintf("qits: the platform's message of %s UTC was taken back with Esc before the agent read it. It goes with this prompt.",
			given[0].told.UTC().Format("15:04"))
	}
	return context, fmt.Sprintf("qits: %d messages of the platform were taken back with Esc before the agent read them. They go with this prompt.", len(given))
}

// joinHook puts two texts for the answer to a hook one below the other.
func joinHook(first, second string) string {
	if first == "" || second == "" {
		return first + second
	}
	return first + "\n\n" + second
}

func hookUnits(text string) int { return len(utf16.Encode([]rune(text))) }
