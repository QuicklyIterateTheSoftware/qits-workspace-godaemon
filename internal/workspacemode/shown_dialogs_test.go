package workspacemode

import (
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// dialogFrames is a work agent and the frames that the host gets of it (qits-5596).
type dialogFrames struct {
	*told
	mu     sync.Mutex
	frames []AgentActivity
}

func newDialogFrames(t *testing.T, surface apigen.AgentSurface) *dialogFrames {
	t.Helper()
	s := &dialogFrames{told: &told{t: t}}
	s.rt, s.hooks, s.pty, s.id = workAgent(t, func(_ *AgentRuntime, a AgentActivity) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.frames = append(s.frames, a)
	})
	s.rt.mu.Lock()
	s.rt.agents["one"].surface = surface
	s.rt.onDialog = s.hooks.Report
	s.rt.mu.Unlock()
	s.prompt("other work")
	return s
}

func (s *dialogFrames) last() AgentActivity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frames[len(s.frames)-1]
}

func (s *dialogFrames) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// open waits for a frame with a dialog and gives its value, which has to stay.
func (s *dialogFrames) open() int64 {
	s.t.Helper()
	s.await("a frame with a dialog", func() bool { return s.last().DialogSince != nil })
	since := *s.last().DialogSince
	s.stays(since)
	return since
}

func (s *dialogFrames) stays(since int64) {
	s.t.Helper()
	time.Sleep(30 * time.Millisecond) // for a frame that is sent on its own
	if got := s.last().DialogSince; got == nil || *got != since {
		s.t.Fatalf("since %v, want %d", got, since)
	}
}

func (s *dialogFrames) none() {
	s.t.Helper()
	s.await("a frame without a dialog", func() bool { return s.last().DialogSince == nil })
	time.Sleep(30 * time.Millisecond)
	if got := s.last().DialogSince; got != nil {
		s.t.Fatalf("a dialog again, since %d", *got)
	}
}

const (
	asksDialog = `"notification_type":"permission_prompt"`
	subA, subB = `"agent_id":"a"`, `"agent_id":"b"`
)

var watched, unwatched = apigen.AgentSurfaceProjectWork, apigen.AgentSurfaceProjectAgent

// A subagent's dialog is on every frame, whatever the main conversation does, until it has ended.
func TestTheFramesSaySinceWhenADialogIsOpen(t *testing.T) {
	hook := func(event, body string) func(*dialogFrames) {
		return func(s *dialogFrames) { s.hook(event, body) }
	}
	keys := func(k string) func(*dialogFrames) { return func(s *dialogFrames) { s.types(k) } }
	for name, tc := range map[string]struct {
		surface apigen.AgentSurface
		asks    [2]string
		end     func(*dialogFrames)
	}{
		"PostToolBatch":            {watched, [2]string{"PermissionRequest", subA}, hook("PostToolBatch", subA)},
		"SubagentStop":             {watched, [2]string{"PermissionRequest", subA}, hook("SubagentStop", subA)},
		"no subagent left":         {watched, [2]string{"PermissionRequest", subA}, func(s *dialogFrames) { s.stop() }},
		"Esc":                      {watched, [2]string{"PermissionRequest", subA}, keys("\x1b")},
		"allowed, the call runs":   {watched, [2]string{"PermissionRequest", subA}, keys("\r")},
		"allowed by its digit":     {watched, [2]string{"PermissionRequest", subA}, keys("1")},
		"notified, PostToolBatch":  {unwatched, [2]string{"Notification", asksDialog}, hook("PostToolBatch", subA)},
		"notified, SubagentStop":   {unwatched, [2]string{"Notification", asksDialog}, hook("SubagentStop", subA)},
		"notified, none left":      {unwatched, [2]string{"Notification", asksDialog}, func(s *dialogFrames) { s.stop() }},
		"notified, Esc":            {unwatched, [2]string{"Notification", asksDialog}, keys("\x1b")},
		"notified, allowed":        {unwatched, [2]string{"Notification", asksDialog}, keys("\r")},
		"notified, a new session":  {unwatched, [2]string{"Notification", asksDialog}, hook("SessionStart", `"source":"clear"`)},
		"notified, an elicitation": {unwatched, [2]string{"Notification", `"notification_type":"elicitation_dialog"`}, hook("PostToolBatch", subA)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newDialogFrames(t, tc.surface)
			s.none()
			before := time.Now().UnixMilli()
			s.hook(tc.asks[0], tc.asks[1])
			since := s.open()
			if since < before || since > time.Now().UnixMilli() {
				t.Fatalf("since %d", since)
			}
			for _, turn := range [][2]string{{"Stop", beside}, {"UserPromptSubmit", `"prompt":"<task-notification>"`}, {"PostToolBatch", ``},
				{"Notification", asksDialog}, {"Notification", `"notification_type":"idle_prompt"`}, {"Stop", beside}} {
				s.hook(turn[0], turn[1])
				s.stays(since)
			}
			s.types("\x1b[B") // looks at the options
			s.stays(since)
			seen := s.count()
			tc.end(s)
			s.none()
			if s.count() == seen {
				t.Fatal("no frame said the end")
			}
		})
	}
}

// The main conversation's own dialog; its turn cannot go on meanwhile.
func TestADialogOfTheMainConversationEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		asks, end [2]string
	}{
		"a question":          {[2]string{"PermissionRequest", `"tool_name":"AskUserQuestion"`}, [2]string{"PostToolBatch", ``}},
		"its turn ends":       {[2]string{"PermissionRequest", ``}, [2]string{"Stop", beside}},
		"notified, denied":    {[2]string{"Notification", asksDialog}, [2]string{"PostToolBatch", ``}},
		"notified in a call":  {[2]string{"PreToolUse", `"tool_name":"mcp__x__y"`}, [2]string{"PostToolBatch", ``}},
		"notified, turn ends": {[2]string{"Notification", asksDialog}, [2]string{"Stop", nothingLeft}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newDialogFrames(t, watched)
			s.hook(tc.asks[0], tc.asks[1])
			if tc.asks[0] == "PreToolUse" {
				s.none() // the call may open one, that is all
				s.hook("Notification", asksDialog)
			}
			s.open()
			s.hook(tc.end[0], tc.end[1])
			s.none()
		})
	}
}

// With several dialogs the oldest open one counts.
func TestDialogsOfSeveralSubagents(t *testing.T) {
	two := func(t *testing.T) (s *dialogFrames, a, b int64) {
		s = newDialogFrames(t, watched)
		s.hook("PermissionRequest", subA)
		a = s.open()
		s.hook("PermissionRequest", subB)
		b = time.Now().UnixMilli()
		s.hook("PermissionRequest", subA) // a second call of the same step
		s.stays(a)
		return s, a, b
	}
	younger := func(s *dialogFrames, a, b int64) {
		s.t.Helper()
		s.await("the younger one", func() bool { d := s.last().DialogSince; return d != nil && *d != a })
		if got := s.open(); got > b || got < b-20 {
			s.t.Fatalf("since %d, want about %d", got, b)
		}
	}
	t.Run("the oldest ends first", func(t *testing.T) {
		s, a, b := two(t)
		s.hook("PostToolBatch", subA)
		younger(s, a, b)
		s.hook("SubagentStop", subB)
		s.none()
	})
	t.Run("the oldest ends last", func(t *testing.T) {
		s, a, _ := two(t)
		s.hook("PostToolBatch", subB)
		s.stays(a)
		s.hook("PostToolBatch", subA)
		s.none()
	})
	t.Run("answered one by one", func(t *testing.T) {
		s, a, b := two(t)
		s.types("\r")
		younger(s, a, b)
		s.types("1")
		s.none()
		s.hook("Notification", asksDialog) // one more was in the line
		s.open()
		s.hook("PostToolBatch", subA)
		s.hook("PostToolBatch", subB)
		s.none()
	})
	t.Run("only notified", func(t *testing.T) {
		s := newDialogFrames(t, unwatched)
		s.hook("Stop", beside)
		s.hook("Notification", asksDialog)
		a := s.open()
		s.hook("Notification", asksDialog)
		s.stays(a)
		s.hook("PostToolBatch", subA)
		s.none()
		s.wantDialog() // whose it was is not known: no text yet
		s.hook("Notification", asksDialog)
		if b := s.open(); b == a {
			t.Fatal("the same dialog")
		}
		s.hook("PostToolBatch", subB)
		s.none()
	})
}

// A call was announced, and the Notification may be of it or, where nothing names a dialog, of another.
func TestWhoseANotifiedDialogMayBe(t *testing.T) {
	for _, tc := range []struct {
		surface apigen.AgentSurface
		ends    bool
	}{{watched, false}, {unwatched, true}} {
		s := newDialogFrames(t, tc.surface)
		s.hook("PreToolUse", `"agent_id":"a","tool_name":"mcp__x__y"`)
		s.hook("Notification", asksDialog)
		since := s.open()
		s.hook("PostToolBatch", subB)
		if !tc.ends {
			s.stays(since)
			s.hook("PostToolBatch", subA)
		}
		s.none()
	}
}

// Once the platform's text is no longer held, no frame tells of a dialog.
func TestADialogIsNotTakenForOpenLongerThanTheTextIsHeld(t *testing.T) {
	for surface, end := range map[apigen.AgentSurface]string{watched: beside, unwatched: nothingLeft} {
		s := newDialogFrames(t, surface)
		s.hook("PreToolUse", `"tool_name":"mcp__x__y"`)
		s.hook("Notification", asksDialog)
		s.open()
		s.hook("Stop", end)
		s.none()
		s.typed("m1")
	}
}

// A dialog is open, and a call of another conversation that was announced ends beside it (qits-5604). Where the
// harness denies its questions nothing says whose the dialog is, so the text is held until it has ended for certain.
func TestACallThatEndsBesideANotifiedDialog(t *testing.T) {
	const call = `"tool_name":"mcp__x__y"`
	calls := map[string]struct{ asks, event, body string }{
		"the main conversation's": {call, "PostToolBatch", ``},
		"its turn's end":          {call, "Stop", beside},
		"a subagent's":            {subB + "," + call, "PostToolBatch", subB},
		"a subagent's end":        {subB + "," + call, "SubagentStop", subB},
	}
	ends := map[string]func(*dialogFrames){
		"Stop":        func(s *dialogFrames) { s.stop() },
		"Esc":         func(s *dialogFrames) { s.types("\x1b") },
		"Interrupt":   func(s *dialogFrames) { s.rt.Interrupt("one") },
		"new session": func(s *dialogFrames) { s.hook("SessionStart", `"source":"clear"`) },
	}
	for name, tc := range calls {
		beside := func(t *testing.T, surface apigen.AgentSurface, adhoc bool) *dialogFrames {
			s := newDialogFrames(t, surface)
			s.rt.mu.Lock()
			s.rt.agents["one"].adhoc = adhoc
			s.rt.mu.Unlock()
			s.hook("PreToolUse", tc.asks)
			s.hook("Notification", asksDialog)
			s.wantDialog()
			s.hook(tc.event, tc.body)
			return s
		}
		for end, do := range ends {
			t.Run(name+", "+end, func(t *testing.T) {
				t.Parallel()
				s := beside(t, unwatched, false)
				s.wantDialog()
				do(s)
				s.typed("m1")
				s.entered("do it")
			})
		}
		t.Run(name+", desk", func(t *testing.T) {
			t.Parallel()
			beside(t, watched, false).typed("m1")
		})
		t.Run(name+", ad-hoc", func(t *testing.T) {
			t.Parallel()
			s := beside(t, unwatched, true)
			s.rt.mu.Lock()
			defer s.rt.mu.Unlock()
			if s.rt.agents["one"].person.asks() {
				t.Error("the dialog is still open")
			}
		})
	}
}

// What the person had typed before the dialog is still in the input line after an Enter and an Esc in it.
func TestADraftOutlivesANotifiedDialogBesideACall(t *testing.T) {
	s := newDialogFrames(t, unwatched)
	s.types("half")
	s.hook("PreToolUse", `"tool_name":"mcp__x__y"`)
	s.hook("Notification", asksDialog)
	s.types("\r")
	s.types("\x1b")
	s.await("the draft holds it", func() bool {
		res, _ := s.rt.Say("one", "m1", "do it")
		return res.Reason == apigen.AgentTurnResultReasonDraft.String()
	})
}

// An announced call without a dialog holds as WORKING, never as DIALOG, and frees the line when it ends (qits-5627).
func TestAnAnnouncedCallWithoutADialogDoesNotCountAsADialog(t *testing.T) {
	const call = `"tool_name":"mcp__x__y"`
	surfaces := []apigen.AgentSurface{
		apigen.AgentSurfaceTicketDispatch,
		apigen.AgentSurfaceProjectAgent,
		apigen.AgentSurfaceEpicChat,
		apigen.AgentSurfaceProjectWork,
		apigen.AgentSurfaceProjectUiBuilder,
	}
	calls := map[string]struct{ asks, end string }{
		"main":     {call, ``},
		"subagent": {subB + "," + call, subB},
	}
	for _, surface := range surfaces {
		for who, tc := range calls {
			t.Run(surface.String()+", "+who, func(t *testing.T) {
				t.Parallel()
				s := newDialogFrames(t, surface)
				s.hook("PreToolUse", tc.asks)
				s.held("m1", apigen.AgentTurnResultReasonWorking.String())
				s.none()
				s.hook("Notification", `"notification_type":"idle_prompt"`)
				s.held("m1", apigen.AgentTurnResultReasonWorking.String())
				s.none()
				s.hook("PostToolBatch", tc.end)
				s.typed("m1")
				s.entered("do it")
			})
		}
	}
}

// Pressing Esc while an announced call still runs ends a notified dialog on a denying surface (qits-5627).
func TestEscWhileAnAnnouncedCallRunsEndsTheNotifiedDialog(t *testing.T) {
	const call = `"tool_name":"mcp__x__y"`
	for name, tc := range map[string]struct {
		asks, end string
	}{
		"main":     {call, ``},
		"subagent": {subB + "," + call, subB},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newDialogFrames(t, unwatched)
			s.hook("PreToolUse", tc.asks)
			s.hook("Notification", asksDialog)
			s.open()
			s.wantDialog()
			s.types("\x1b")
			s.none()
			if tc.end != "" {
				s.await("the hold drops to WORKING", func() bool {
					res, err := s.rt.Say("one", "m1", "do it")
					if err != nil {
						t.Fatal(err)
					}
					return res.State == apigen.AgentMessageStateHeld.String() && res.Reason == apigen.AgentTurnResultReasonWorking.String()
				})
				s.hook("PostToolBatch", tc.end)
			}
			s.typed("m1")
			s.entered("do it")
		})
	}
}

// Every denying surface holds across overlapping announced calls for both dialog notification kinds, and clears on Stop (qits-5627).
func TestDenyingSurfacesHoldAcrossOverlappingCallsAndClearAfterStop(t *testing.T) {
	const call = `"tool_name":"mcp__x__y"`
	surfaces := []apigen.AgentSurface{
		apigen.AgentSurfaceTicketDispatch,
		apigen.AgentSurfaceProjectAgent,
		apigen.AgentSurfaceEpicChat,
	}
	notifications := []string{"permission_prompt", "elicitation_dialog"}
	for _, surface := range surfaces {
		for _, kind := range notifications {
			t.Run(surface.String()+", "+kind, func(t *testing.T) {
				t.Parallel()
				s := newDialogFrames(t, surface)
				s.hook("PreToolUse", call)
				s.hook("PreToolUse", subB+","+call)
				s.hook("Notification", `"notification_type":"`+kind+`"`)
				s.open()
				s.wantDialog()
				s.hook("PostToolBatch", ``)
				s.wantDialog()
				s.hook("SubagentStop", subB)
				s.wantDialog()
				s.hook("Stop", beside)
				s.wantDialog()
				s.stop()
				s.none()
				s.typed("m1")
				s.entered("do it")

				s.prompt("do it")
				s.hook("PreToolUse", call)
				s.held("m2", apigen.AgentTurnResultReasonWorking.String())
				s.none()
				s.hook("PostToolBatch", ``)
				s.typed("m2")
				s.entered("do it", "do it")
			})
		}
	}
}

// A dialog that has ended is not told to a new connection by its own Notification.
func TestAnEndedDialogIsNotReplayed(t *testing.T) {
	s := newDialogFrames(t, watched)
	awaits := func(want bool) {
		t.Helper()
		seen := s.count()
		s.hooks.ReportCurrent()
		got := s.last()
		if s.count() == seen || V(got.HookEvent) != "Notification" || (got.AwaitingInput != nil && *got.AwaitingInput) != want || (got.DialogSince != nil) != want {
			t.Fatalf("%s awaits %v, since %v", V(got.HookEvent), got.AwaitingInput, got.DialogSince)
		}
	}
	s.hook("PermissionRequest", subA)
	s.hook("Notification", asksDialog)
	s.open()
	awaits(true)
	s.hook("PostToolBatch", subA)
	s.none()
	awaits(false)
}

// The harness ends with its dialog open: nothing is left of it for the next one.
func TestADialogGoesWithItsHarness(t *testing.T) {
	s := newDialogFrames(t, watched)
	s.hook("PermissionRequest", subA)
	s.open()
	s.hooks.Killed(s.id, EventKilled, 137, "killed")
	s.none()
	if V(s.last().State) != StateEnded {
		t.Fatalf("%+v", s.last())
	}
	seen := s.count()
	s.hook("PostToolBatch", subA)
	time.Sleep(30 * time.Millisecond)
	if s.count() != seen {
		t.Error("a frame of a harness that is gone")
	}
}

// Hooks come side by side, and the last frame has to be the truth.
func TestNoOldFrameComesAfterTheEndOfADialog(t *testing.T) {
	s := newDialogFrames(t, watched)
	for range 200 {
		var all sync.WaitGroup
		s.hook("PermissionRequest", subA)
		for _, h := range [][2]string{{"PostToolBatch", subA}, {"Notification", `"notification_type":"idle_prompt"`}, {"UserPromptSubmit", `"prompt":"x"`}} {
			all.Go(func() { s.hooks.Handle(h[0], mustRawMap(t, "{"+h[1]+"}"), s.id) })
		}
		all.Wait()
		s.await("the end", func() bool { return s.last().DialogSince == nil })
	}
	s.none()
}

// A frame that is still being sent is not overtaken by a newer one.
func TestFramesAreSentInTheirOrder(t *testing.T) {
	first, goOn := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var sent []string
	h := NewHookWebhook(HookWebhookOptions{Send: func(m Message) {
		state := V(m.(AgentActivity).State)
		if state == StateBusy {
			close(first)
			<-goOn
		}
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, state)
	}})
	t.Cleanup(h.Close)
	var all sync.WaitGroup
	all.Go(func() { h.Handle("UserPromptSubmit", nil, "c") })
	<-first
	all.Go(func() { h.Handle("Stop", mustRawMap(t, "{"+nothingLeft+"}"), "c") })
	time.Sleep(30 * time.Millisecond) // the Stop would be sent by now
	close(goOn)
	all.Wait()
	if got := strings.Join(sent, " "); got != "BUSY IDLE" {
		t.Errorf("sent %s", got)
	}
}

func TestTheFrameSaysSinceWhenLast(t *testing.T) {
	since, work := int64(1765100000456), true
	frame := AgentActivity{CommandID: S("c-1"), State: S(StateBusy), At: 1, BackgroundWork: &work}
	for want, d := range map[string]*int64{`"backgroundWork":true}`: nil, `"backgroundWork":true,"dialogSince":1765100000456}`: &since} {
		frame.DialogSince = d
		raw, err := Encode(frame)
		if err != nil || !strings.HasSuffix(string(raw), want) {
			t.Errorf("%s %v", raw, err)
		}
		back, err := Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := back.(AgentActivity).DialogSince; (got == nil) != (d == nil) || got != nil && *got != *d {
			t.Errorf("read %v", got)
		}
	}
}
