package workspacemode

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// A harness that stopped at a usage limit of its provider waits for the reset (qits-5718). Every frame of it says so
// while it lasts (AgentActivity.UsageLimit), and nothing is typed into its terminal: Claude Code may show a menu there,
// one row of which spends credits.

const (
	windowFiveHour = "FIVE_HOUR"
	windowWeekly   = "WEEKLY"

	// quotaResumed is the Notification with which Claude Code goes on after a reset.
	quotaResumed = "quota_auto_resume_fired"

	// limitTail is how much of a session file's end is looked at for the limit.
	limitTail = 256 << 10
	// limitAge is how old the line of a limit may be when it is not known when the turn began.
	limitAge = 10 * time.Minute
	// maxErrorText cuts the text of a harness's error for the log.
	maxErrorText = 300
	// maxErrorTexts is how many different ones are logged.
	maxErrorTexts = 20
)

// errorRest is how long nothing is typed after a turn of Antigravity that ended with an error which may be a limit:
// as long as in qits-workspaces, which learns in that time whether it was one.
var errorRest = 90 * time.Second

// restBound is when the rest ends in any case, also while qits-workspaces is away. Until then a waiting name or message
// does no harm, and an hour is after how long qits-workspaces tries a limit with an unknown reset.
var restBound = time.Hour

// restLook is how often the rest looks at the connection.
const restLook = time.Second

// limitWait is how long StopFailure waits for the line that tells of its limit.
var limitWait = time.Second

// harnessLimits are the commands whose harness waits for a reset. HookWebhook.mu guards them.
type harnessLimits struct {
	waits map[string]UsageLimit
	// began is when the last turn of a command began.
	began map[string]time.Time
	// logged are the error texts that the log has.
	logged map[string]struct{}
}

func newHarnessLimits() harnessLimits {
	return harnessLimits{waits: make(map[string]UsageLimit), began: make(map[string]time.Time), logged: make(map[string]struct{})}
}

func (l *harnessLimits) forget(commandID string) {
	delete(l.waits, commandID)
	delete(l.began, commandID)
}

// of is what the command's frames say now, nil without a limit.
func (l *harnessLimits) of(commandID string) *UsageLimit {
	if limit, ok := l.waits[commandID]; ok {
		return &limit
	}
	return nil
}

// limitedNow reports whether the command's harness waits for a reset.
func (h *HookWebhook) limitedNow(commandID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.limits.of(commandID) != nil
}

// observeLimit takes in what a hook of the main conversation says of a usage limit. resumed: the harness goes on with
// its turn after the reset. failed: the turn ended with an error that names no quota.
func (h *HookWebhook) observeLimit(event string, body map[string]json.RawMessage, commandID string, claude bool) (resumed, failed bool) {
	now := h.now()
	h.mu.Lock()
	began := h.limits.began[commandID]
	h.mu.Unlock()
	var stopped *UsageLimit
	switch {
	case event == "StopFailure" && claude && rawJSONString(body, "error") == "rate_limit":
		stopped = awaitClaudeLimit(rawJSONString(body, "transcript_path"), began, now)
	case event == "Stop" && !claude && strings.EqualFold(rawJSONString(body, "terminationReason"), "ERROR"):
		text := errorText(body["error"])
		if namesQuota(text) {
			stopped = &UsageLimit{} // qits-workspaces knows the reset
		} else {
			failed = true
		}
		h.logHarnessError(commandID, text, !failed)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	limit, waits := h.limits.waits[commandID]
	switch {
	case stopped != nil:
		if stopped.Since = now.UnixMilli(); waits {
			stopped.Since = limit.Since // the same wait
			if stopped.ResetsAt == nil {
				stopped.ResetsAt, stopped.Window = limit.ResetsAt, limit.Window
			}
		}
		h.limits.waits[commandID] = *stopped
	case event == "UserPromptSubmit", event == "PreInvocation":
		h.limits.began[commandID] = now
		// Before the reset it is a notice of background work, and the harness stops at the limit again.
		if waits && limit.ResetsAt != nil && now.UnixMilli() >= *limit.ResetsAt {
			delete(h.limits.waits, commandID)
		}
	case event == "Stop" && !failed:
		delete(h.limits.waits, commandID)
	case event == "Notification" && rawJSONString(body, "notification_type") == quotaResumed:
		delete(h.limits.waits, commandID)
		resumed = waits
	case event == "SessionEnd":
		h.limits.forget(commandID)
	}
	return resumed, failed
}

// restLocked begins the rest after a turn that ended with an error, and ends it with the next turn. At its end what
// waits is typed: the held turns are tried again anyway, the launch service's name is not.
func (r *AgentRuntime) restLocked(agent *runtimeAgent, commandID string, hook HarnessHook, first bool) {
	p := &agent.person
	switch {
	case hook.Failed:
		p.rest = time.Now()
		r.awaitRestLocked(agent, commandID, p.rest)
	case first, hook.AgentID == "" && (hook.Event == "PreInvocation" || hook.Event == "UserPromptSubmit" || hook.Event == "Stop"):
		p.rest = time.Time{}
	}
}

// awaitRestLocked ends the rest that began at began. While the control socket is away nobody can say that the error was a
// limit, so the rest begins anew with the next connection, until restBound.
func (r *AgentRuntime) awaitRestLocked(agent *runtimeAgent, commandID string, began time.Time) {
	end, last := began.Add(errorRest), began.Add(restBound)
	if r.serviceLink != nil {
		if up, since := r.serviceLink(); !up {
			end = last
		} else if anew := since.Add(errorRest); anew.After(end) {
			end = anew
		}
	}
	if end.After(last) {
		end = last
	}
	if wait := time.Until(end); wait > 0 {
		time.AfterFunc(min(wait, restLook), func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if !r.closed && agent.person.rest.Equal(began) { // else another turn began
				r.awaitRestLocked(agent, commandID, began)
			}
		})
		return
	}
	agent.person.rest = time.Time{}
	r.dialogsEndedLocked(agent, commandID)
}

// takeLimit takes in that qits-workspaces found the last stop of the command, an error, to be a usage limit. From then on
// it is as if the harness had named it. It reports false when a turn has begun since.
func (h *HookWebhook) takeLimit(commandID string, limit UsageLimit) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, known := h.lastByCommand[commandID]
	_, waits := h.limits.waits[commandID]
	if began := h.limits.began[commandID]; !known || waits || (!began.IsZero() && began.UnixMilli() > limit.Since) {
		return false
	}
	h.limits.waits[commandID] = limit
	return true
}

// LimitTold has nothing typed into the command while limited, which a hook may have ended meanwhile.
func (r *AgentRuntime) LimitTold(commandID string, limited func(commandID string) bool) {
	r.mu.Lock()
	agent := r.agents[r.commandAgents[commandID]]
	r.mu.Unlock()
	if agent == nil {
		return
	}
	agent.person.line.Lock() // no hook is taken in between
	defer agent.person.line.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if agent.person.hooked == commandID {
		agent.person.limited = limited(commandID)
	}
}

// quotaNotice reports whether a Notification is one of Claude Code's own wait for the reset. It is no dialog, and
// nobody has to answer it.
func quotaNotice(event string, body map[string]json.RawMessage) bool {
	return event == "Notification" && strings.HasPrefix(rawJSONString(body, "notification_type"), "quota_auto_resume_")
}

// awaitClaudeLimit is claudeLimit, which it asks again for a while: the line may be written after the hook.
func awaitClaudeLimit(path string, began, now time.Time) *UsageLimit {
	if path == "" {
		return nil
	}
	for end := time.Now().Add(limitWait); ; time.Sleep(50 * time.Millisecond) {
		limit, found := claudeLimit(path, began, now)
		if found || !time.Now().Before(end) {
			return limit
		}
	}
}

// claudeLimit is the usage limit that ended the turn which began then, as the session file's last error says. found:
// that turn has an error there, whatever it is. The text of the error names a time without a date: it is not read.
func claudeLimit(path string, began, now time.Time) (limit *UsageLimit, found bool) {
	tail, err := fileTail(path, limitTail)
	if err != nil {
		return nil, false
	}
	if began.IsZero() {
		began = now.Add(-limitAge)
	}
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"isApiErrorMessage"`)) {
			continue
		}
		var line struct {
			IsAPIErrorMessage bool      `json:"isApiErrorMessage"`
			IsSidechain       bool      `json:"isSidechain"`
			APIError          string    `json:"apiError"`
			Timestamp         time.Time `json:"timestamp"`
			QuotaLimits       struct {
				ResetsAt      int64  `json:"resetsAt"`
				RateLimitType string `json:"rateLimitType"`
			} `json:"quotaLimits"`
		}
		if json.Unmarshal(lines[i], &line) != nil || !line.IsAPIErrorMessage || line.IsSidechain {
			continue
		}
		if line.Timestamp.Before(began.Truncate(time.Millisecond)) {
			return nil, false
		}
		if line.APIError != "usage_limit_reached" {
			return nil, true
		}
		limit = &UsageLimit{}
		if at := line.QuotaLimits.ResetsAt; at > 0 {
			limit.ResetsAt = new(at * 1000)
		}
		switch line.QuotaLimits.RateLimitType {
		case "five_hour":
			limit.Window = S(windowFiveHour)
		case "seven_day":
			limit.Window = S(windowWeekly)
		}
		return limit, true
	}
	return nil, false
}

// fileTail is the last most bytes of a file.
func fileTail(path string, most int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	from := max(info.Size()-most, 0)
	return io.ReadAll(io.NewSectionReader(f, from, info.Size()-from))
}

// errorText is a harness's error, which may be a text or an object.
func errorText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

func namesQuota(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "quota") || strings.Contains(text, "resource_exhausted")
}

// private is what may name an account or be a secret: an address of any kind, a path, and a long word.
var private = regexp.MustCompile(`[^\s"'<>]*(@|://|/)[^\s"'<>]*|\d+(\.\d+){3}|[A-Za-z0-9+=_.\-]{24,}|[A-Za-z0-9+=_\-]*\d[A-Za-z0-9+=_\-]{11,}`)

func withoutPrivate(text string) string {
	text = private.ReplaceAllString(strings.Join(strings.Fields(text), " "), "…")
	if r := []rune(text); len(r) > maxErrorText {
		return string(r[:maxErrorText]) + "…"
	}
	return text
}

// logHarnessError logs the text of an error of Antigravity, each once. No real text of a quota is known yet.
func (h *HookWebhook) logHarnessError(commandID, text string, quota bool) {
	text = withoutPrivate(text)
	h.mu.Lock()
	_, known := h.limits.logged[text]
	if known = known || len(h.limits.logged) >= maxErrorTexts; !known {
		h.limits.logged[text] = struct{}{}
	}
	h.mu.Unlock()
	if known {
		return
	}
	kind := "OTHER"
	if quota {
		kind = "QUOTA"
	}
	h.logger.Warn("a turn of Antigravity ended with an error", "reason", daemonlog.HarnessError, "commandId", commandID,
		"kind", kind, "err", text) // err stays in the container's own log
}
