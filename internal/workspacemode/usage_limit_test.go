package workspacemode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// limitHooks is one harness, its frames, and a clock that the test moves.
type limitHooks struct {
	t       *testing.T
	hw      *HookWebhook
	now     time.Time
	sent    []AgentActivity
	hooks   []HarnessHook
	log     bytes.Buffer
	session string
}

func newLimitHooks(t *testing.T, claude bool) *limitHooks {
	t.Helper()
	was := limitWait
	limitWait = 60 * time.Millisecond
	t.Cleanup(func() { limitWait = was })
	l := &limitHooks{t: t, now: time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC), session: filepath.Join(t.TempDir(), "session.jsonl")}
	l.hw = NewHookWebhook(HookWebhookOptions{
		Send:     func(m Message) { l.sent = append(l.sent, m.(AgentActivity)) },
		OnHook:   func(_ string, h HarnessHook) HookAnswer { l.hooks = append(l.hooks, h); return HookAnswer{} },
		IsClaude: func(string) bool { return claude },
		Now:      func() time.Time { return l.now },
		Logger:   slog.New(slog.NewTextHandler(&l.log, nil)),
	})
	t.Cleanup(l.hw.Close)
	return l
}

func (l *limitHooks) hook(event, fields string) {
	l.t.Helper()
	raw, _ := json.Marshal(l.session)
	body := `{"transcript_path":` + string(raw)
	if fields != "" {
		body += "," + fields
	}
	l.hw.Handle(event, mustRawMap(l.t, body+"}"), "cmd-1")
}

func (l *limitHooks) last() AgentActivity { return l.sent[len(l.sent)-1] }

func (l *limitHooks) line(s string) {
	l.t.Helper()
	f, err := os.OpenFile(l.session, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s + "\n"); err != nil {
		l.t.Fatal(err)
	}
}

// limitLine is what Claude Code 2.1.x wrote at a usage limit on 2026-12-27, without what names the account.
func limitLine(at time.Time, limits string) string {
	return `{"isSidechain":false,"type":"assistant","timestamp":"` + at.Format("2006-01-02T15:04:05.000Z") + `","message":{"role":"assistant",` +
		`"content":[{"type":"text","text":"You've hit your weekly limit · resets 8pm (UTC)"}]},"apiError":"usage_limit_reached",` + limits +
		`"error":"rate_limit","isApiErrorMessage":true,"apiErrorStatus":429}`
}

var weeklyReset = time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)

const weeklyLimits = `"quotaLimits":{"status":"rejected","resetsAt":1798401600,"rateLimitType":"seven_day","isUsingOverage":false},`

func (l *limitHooks) wantLimit(since time.Time, resetsAt *time.Time, window string) {
	l.t.Helper()
	got := l.last().UsageLimit
	if got == nil || got.Since != since.UnixMilli() || V(got.Window) != window || (got.ResetsAt == nil) != (resetsAt == nil) ||
		(resetsAt != nil && *got.ResetsAt != resetsAt.UnixMilli()) {
		l.t.Fatalf("the frame says %+v", got)
	}
}

// The hooks of the real case: the limit, a notice of a subagent before the reset, and Claude Code goes on by itself.
func TestClaudeCodeStopsAtItsLimitAndGoesOn(t *testing.T) {
	l := newLimitHooks(t, true)
	l.hook("UserPromptSubmit", `"prompt":"x"`)
	l.now = l.now.Add(5 * time.Minute)
	stopped := l.now
	l.line(limitLine(stopped, weeklyLimits))
	l.line(`{"type":"system","timestamp":"2026-12-27T19:35:00.000Z"}`)
	l.hook("StopFailure", `"error":"rate_limit"`)
	l.wantLimit(stopped, &weeklyReset, "WEEKLY")
	if a := l.last(); V(a.State) != StateIdle || !*a.AwaitingInput || !l.hooks[1].Limited {
		t.Fatalf("%+v %+v", a, l.hooks[1])
	}
	l.now = l.now.Add(5 * time.Minute)
	l.hook("UserPromptSubmit", `"prompt":"<task-notification>"`)
	l.wantLimit(stopped, &weeklyReset, "WEEKLY")
	l.now = l.now.Add(time.Second)
	l.line(limitLine(l.now, weeklyLimits))
	l.hook("StopFailure", `"error":"rate_limit"`)
	l.wantLimit(stopped, &weeklyReset, "WEEKLY")
	l.hook("Notification", `"notification_type":"idle_prompt"`)
	l.wantLimit(stopped, &weeklyReset, "WEEKLY")
	l.hw.ReportCurrent()
	l.wantLimit(stopped, &weeklyReset, "WEEKLY")

	seen := len(l.sent)
	for _, notice := range []string{"quota_auto_resume_stale", "quota_auto_resume_disabled"} {
		l.hook("Notification", `"notification_type":"`+notice+`"`)
	}
	if len(l.sent) != seen || !l.hw.limitedNow("cmd-1") {
		t.Fatalf("a notice of the wait made a frame: %+v", l.last())
	}
	l.now = weeklyReset.Add(77 * time.Second)
	l.hook("Notification", `"notification_type":"quota_auto_resume_fired"`)
	if a := l.last(); len(l.sent) != seen+1 || a.UsageLimit != nil || V(a.State) != StateBusy || *a.AwaitingInput || !l.hooks[len(l.hooks)-1].Resumed {
		t.Fatalf("it has gone on: %+v", a)
	}
	// Seen after the agent had gone on already: it is no wait for input.
	l.hook("Notification", `"notification_type":"quota_auto_resume_fired"`)
	if len(l.sent) != seen+1 {
		t.Fatalf("the notice says %+v", l.last())
	}
}

func TestWhatEndsAWaitForTheReset(t *testing.T) {
	for name, c := range map[string]struct {
		event, fields string
		at            time.Time
		ends          bool
	}{
		"a prompt before the reset": {"UserPromptSubmit", `"prompt":"x"`, weeklyReset.Add(-time.Second), false},
		"a prompt at the reset":     {"UserPromptSubmit", `"prompt":"x"`, weeklyReset, true},
		"a Stop that ended well":    {"Stop", `"background_tasks":[],"session_crons":[]`, weeklyReset.Add(-time.Minute), true},
		"a new session":             {"SessionStart", `"source":"clear"`, weeklyReset.Add(-time.Minute), false},
		"the end of the harness":    {"SessionEnd", ``, weeklyReset.Add(-time.Minute), true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimitHooks(t, true)
			l.line(limitLine(l.now, weeklyLimits))
			l.hook("StopFailure", `"error":"rate_limit"`)
			l.now = c.at
			l.hook(c.event, c.fields)
			if got := l.last().UsageLimit == nil; got != c.ends || l.hw.limitedNow("cmd-1") == c.ends {
				t.Fatalf("%+v", l.last())
			}
		})
	}
	l := newLimitHooks(t, true)
	l.line(limitLine(l.now, weeklyLimits))
	l.hook("StopFailure", `"error":"rate_limit"`)
	l.hw.Killed("cmd-1", EventOomKilled, SIGKILLExit, "killed")
	if l.last().UsageLimit != nil || l.hw.limitedNow("cmd-1") {
		t.Fatalf("a killed harness waits: %+v", l.last())
	}
}

func TestOnlyTheTurnsOwnLineIsALimit(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		lines  []string
		error  string
		want   bool
		window string
		resets bool
	}{
		"five hours":        {[]string{limitLine(now, strings.Replace(weeklyLimits, "seven_day", "five_hour", 1))}, "rate_limit", true, "FIVE_HOUR", true},
		"another limit":     {[]string{limitLine(now, strings.Replace(weeklyLimits, "seven_day", "other", 1))}, "rate_limit", true, "", true},
		"no quotaLimits":    {[]string{limitLine(now, "")}, "rate_limit", true, "", false},
		"an earlier turn's": {[]string{limitLine(now.Add(-time.Hour), weeklyLimits)}, "rate_limit", false, "", false},
		"an ordinary error after it": {[]string{limitLine(now, weeklyLimits),
			strings.Replace(limitLine(now, ""), "usage_limit_reached", "rate_limit", 1)}, "rate_limit", false, "", false},
		"no file":       {nil, "rate_limit", false, "", false},
		"another error": {[]string{limitLine(now, weeklyLimits)}, "server_error", false, "", false},
		"a subagent's":  {[]string{strings.Replace(limitLine(now, weeklyLimits), `"isSidechain":false`, `"isSidechain":true`, 1)}, "rate_limit", false, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimitHooks(t, true)
			l.hook("UserPromptSubmit", `"prompt":"x"`)
			for _, s := range c.lines {
				l.line(s)
			}
			l.hook("StopFailure", `"error":"`+c.error+`"`)
			got := l.last().UsageLimit
			if (got != nil) != c.want || got != nil && (V(got.Window) != c.window || (got.ResetsAt != nil) != c.resets) {
				t.Fatalf("%+v", got)
			}
			if V(l.last().State) != StateIdle {
				t.Fatalf("%+v", l.last())
			}
		})
	}
}

func TestTheLineOfTheLimitMayComeLate(t *testing.T) {
	l := newLimitHooks(t, true)
	limitWait = 5 * time.Second
	time.AfterFunc(80*time.Millisecond, func() { l.line(limitLine(l.now, weeklyLimits)) })
	l.hook("StopFailure", `"error":"rate_limit"`)
	l.wantLimit(l.now, &weeklyReset, "WEEKLY")
}

// A dialog of a background agent holds the Stop's frame, but not the word of the limit.
func TestALimitIsToldBesideADialog(t *testing.T) {
	l := newLimitHooks(t, true)
	l.hook("UserPromptSubmit", `"prompt":"x"`)
	l.hook("Notification", `"notification_type":"permission_prompt"`)
	l.line(limitLine(l.now, weeklyLimits))
	l.hook("StopFailure", `"error":"rate_limit"`)
	l.wantLimit(l.now, &weeklyReset, "WEEKLY")
	if V(l.last().State) != StateWaiting {
		t.Fatalf("%+v", l.last())
	}
}

func TestAntigravityStopsOnAnError(t *testing.T) {
	const stop = `"hookEventName":"Stop","conversationId":"main","rootConversationId":"main","fullyIdle":true,"terminationReason":"%s","error":%s`
	for name, c := range map[string]struct {
		reason, error string
		limit, failed bool
	}{
		"a quota":          {"ERROR", `"Individual quota reached"`, true, false},
		"another spelling": {"error", `{"code":429,"status":"Resource_Exhausted"}`, true, false},
		"another error":    {"ERROR", `"the model did not answer"`, false, true},
		"no text":          {"ERROR", `null`, false, true},
		"no error":         {"NO_TOOL_CALL", `"quota"`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimitHooks(t, false)
			l.hook("Stop", fmt.Sprintf(stop, c.reason, c.error))
			if a := l.last(); (a.UsageLimit != nil) != c.limit || a.StoppedOnError != c.failed || V(a.State) != StateIdle {
				t.Fatalf("%+v", a)
			}
			if c.limit {
				l.wantLimit(l.now, nil, "")
				l.hook("Stop", fmt.Sprintf(stop, "NO_TOOL_CALL", "null"))
				if l.last().UsageLimit != nil {
					t.Fatalf("a turn ended well: %+v", l.last())
				}
			}
		})
	}
}

func TestAnErrorIsLoggedOnceAndNamesNobody(t *testing.T) {
	l := newLimitHooks(t, false)
	text := `Quota of someone@example.test is used up, see https://example.test/u/7?k=abc at 10.1.2.3, key AIzaFake0123456789abcdefghij, file /home/me/x. ` + strings.Repeat("again ", 100)
	raw, _ := json.Marshal(text)
	for range 3 {
		l.hook("Stop", `"hookEventName":"Stop","conversationId":"main","fullyIdle":true,"terminationReason":"ERROR","error":`+string(raw))
	}
	got := l.log.String()
	if strings.Count(got, "ended with an error") != 1 || !strings.Contains(got, "Quota of … is used up, see … at …") || len(got) > 800 {
		t.Fatalf("logged %s", got)
	}
	for _, secret := range []string{"someone", "example.test", "10.1.2.3", "AIza", "/home"} {
		if strings.Contains(got, secret) {
			t.Errorf("the log has %s: %s", secret, got)
		}
	}
}

// The menu of the limit is not answered by a text of the platform.
func TestNothingIsTypedWhileTheHarnessWaitsForItsReset(t *testing.T) {
	s := newDialogFrames(t, apigen.AgentSurfaceWorkspaceChat)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	reset := time.Now().Add(time.Hour)
	line := limitLine(time.Now().UTC().Add(time.Second), fmt.Sprintf(`"quotaLimits":{"resetsAt":%d,"rateLimitType":"five_hour"},`, reset.Unix()))
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.hook("StopFailure", `"error":"rate_limit","transcript_path":"`+path+`"`)
	if a := s.last(); a.UsageLimit == nil || a.DialogSince != nil {
		t.Fatalf("%+v", a)
	}
	s.say("m-1", "a message", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDialog.String())
	if !s.rt.DialogOpen(s.id) || s.rt.UnlessDialog(s.id, func() { t.Error("it was written") }) {
		t.Fatal("it may be typed")
	}
	s.entered("")
	s.hook("Notification", `"notification_type":"quota_auto_resume_fired"`)
	if a := s.last(); a.UsageLimit != nil || V(a.State) != StateBusy || a.AwaitingInput == nil || *a.AwaitingInput {
		t.Fatalf("it has gone on: %+v", a)
	}
	s.say("m-1", "a message", apigen.AgentMessageStateTyped.String(), "")
	s.entered("a message")
}

// The frame is qits-workspaces' (its internal/daemonproto has the same lines).
func TestTheFrameOfAUsageLimit(t *testing.T) {
	const head = `{"type":"agentActivity","commandId":"c-1","sessionId":"s-1","state":"IDLE","hookEvent":"StopFailure","source":null,"transcriptPath":null,"at":1765100000123,"agentId":"a-1"`
	for _, more := range []string{``, `,"usageLimit":{"since":1765100000123}`,
		`,"usageLimit":{"since":1765100000123,"resetsAt":1765200000000,"window":"WEEKLY"},"stoppedOnError":true`} {
		m, err := Decode([]byte(head + more + "}"))
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := Encode(m); err != nil || string(raw) != head+more+"}" {
			t.Errorf("%s %v", raw, err)
		}
	}
	if m, err := Decode([]byte(head + `,"usageLimit":"soon"}`)); err != nil || m.(AgentActivity).UsageLimit != nil {
		t.Errorf("%+v %v", m, err)
	}
}

// The frame is qits-workspaces' (its internal/daemonproto has the same lines).
func TestTheFrameThatTellsAUsageLimit(t *testing.T) {
	for _, line := range []string{`{"type":"agentUsageLimit","commandId":"c-1","usageLimit":{"since":1765100000123}}`,
		`{"type":"agentUsageLimit","commandId":"c-1","usageLimit":{"since":1765100000123,"resetsAt":1765200000000,"window":"WEEKLY"}}`} {
		m, err := Decode([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		if raw, err := Encode(m); err != nil || string(raw) != line {
			t.Errorf("%s %v", raw, err)
		}
	}
	if m, err := Decode([]byte(`{"type":"agentUsageLimit","commandId":"c-1"}`)); err == nil {
		t.Errorf("%+v", m)
	}
}
