package workspacemode

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// told is a work agent in a real PTY that messages with an id are said to.
type told struct {
	t     *testing.T
	rt    *AgentRuntime
	hooks *HookWebhook
	pty   *ptyHarness
	id    string
}

func newTold(t *testing.T) *told {
	t.Helper()
	s := &told{t: t}
	s.rt, s.hooks, s.pty, s.id = workAgent(t, func(*AgentRuntime, AgentActivity) {})
	return s
}

func (s *told) hook(event, body string) {
	s.t.Helper()
	s.hooks.Handle(event, mustRawMap(s.t, "{"+body+"}"), s.id)
}

func (s *told) stop() { s.t.Helper(); s.hook("Stop", `"background_tasks":[],"session_crons":[]`) }

func (s *told) prompt(text string) {
	s.t.Helper()
	raw, _ := json.Marshal(text)
	s.hook("UserPromptSubmit", `"prompt":`+string(raw))
}

func (s *told) say(id, text, state, reason string) AgentTurnResult {
	s.t.Helper()
	res, err := s.rt.Say("one", id, text)
	if err != nil || res.State != state || res.Reason != reason || res.Delivered != (state != apigen.AgentMessageStateHeld.String()) || (res.TakenAt != "") != (state == apigen.AgentMessageStateTaken.String()) {
		s.t.Fatalf("say %s: %+v %v, want %s %s", id, res, err, state, reason)
	}
	return res
}

// entered waits for the lines, and then a while for one too many.
func (s *told) entered(lines ...string) {
	s.t.Helper()
	for range 300 {
		if slices.Equal(s.pty.lines(), lines) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := s.pty.lines(); !slices.Equal(got, lines) {
		s.t.Fatalf("entered %q, want %q", got, lines)
	}
}

// records appends an entry to the session file, now.
func (s *told) records(entry string, text string) {
	s.t.Helper()
	agent := s.rt.agents["one"]
	path, _ := s.rt.sessionFiles.MainFile(agent.directory, agent.sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		s.t.Fatal(err)
	}
	defer f.Close()
	raw, _ := json.Marshal(text)
	line := strings.NewReplacer("TEXT", string(raw), "NOW", time.Now().UTC().Format("2006-01-02T15:04:05.000Z")).Replace(entry)
	if _, err := f.WriteString(line + "\n"); err != nil {
		s.t.Fatal(err)
	}
}

const (
	userEntry     = `{"type":"user","timestamp":"NOW","message":{"content":TEXT}}`
	absorbedEntry = `{"type":"attachment","timestamp":"NOW","attachment":{"type":"queued_command","prompt":TEXT}}`
	enqueueEntry  = `{"type":"queue-operation","operation":"enqueue","timestamp":"NOW","content":TEXT}`
)

func TestTheSameMessageIsTypedOnce(t *testing.T) {
	s := newTold(t)
	message := "Run the guide.\n" + strings.Repeat("0123456789", 70) + " END"
	typed := codingagents.TurnOneLine(message)
	s.prompt("something else") // busy does not hold it
	if res := s.say("m1", message, apigen.AgentMessageStateTyped.String(), ""); res.CommandID != s.id || res.Kind != "TERMINAL" || res.Restarted || res.Held {
		t.Fatalf("%+v", res)
	}
	s.say("m1", message, apigen.AgentMessageStateTyped.String(), "")
	s.prompt(typed[512:]) // a cut text is not the message
	s.say("m1", message, apigen.AgentMessageStateTyped.String(), "")
	s.prompt("\n\n<pasted_content id=\"1415\">\n" + typed + "\n</pasted_content>")
	first := s.say("m1", message, apigen.AgentMessageStateTaken.String(), "")
	s.stop()
	if again := s.say("m1", message, apigen.AgentMessageStateTaken.String(), ""); again != first {
		t.Fatalf("%+v and then %+v", first, again)
	}
	s.entered(typed)

	// The next one is another message, and the same words said earlier are not it.
	s.say("m2", message, apigen.AgentMessageStateTyped.String(), "")
	s.say("m1", message, apigen.AgentMessageStateTaken.String(), "") // a late question changes nothing
	s.hooks.ReportCurrent()
	s.say("m2", message, apigen.AgentMessageStateTyped.String(), "")
	s.entered(typed, typed)
}

// A hook can come before the call that types has returned.
func TestAMessageTakenWhileItsCallStillRuns(t *testing.T) {
	s := newTold(t)
	inner := s.rt.commands
	s.rt.commands = typistFunc{inner, func(id, text string) commands.GuardedInput {
		s.prompt(text)
		if res, err := s.rt.Say("one", "m2", "other"); err != nil || res.State != apigen.AgentMessageStateHeld.String() || res.Reason != apigen.AgentTurnResultReasonLineBusy.String() {
			t.Errorf("another message meanwhile: %+v %v", res, err)
		}
		return commands.GuardedInputWritten
	}}
	s.say("m1", "message", apigen.AgentMessageStateTaken.String(), "")
}

type typistFunc struct {
	codingagents.AgentCommands
	typed func(id, text string) commands.GuardedInput
}

func (f typistFunc) SendKeystrokesUnlessDraft(id, text string) commands.GuardedInput {
	return f.typed(id, text)
}

func TestATakenMessageOutlivesTheDaemon(t *testing.T) {
	s := newTold(t)
	s.say("m1", "message", apigen.AgentMessageStateTyped.String(), "")
	s.prompt("message")
	taken := s.say("m1", "message", apigen.AgentMessageStateTaken.String(), "")

	// The daemon comes up again and knows only what is on disk.
	delete(s.rt.agents, "one")
	req := AgentStartRequest{AgentID: "one", WorkID: "qits-1", WrapperBranch: "ticket/qits-1", Mode: apigen.AgentLaunchModeInteractive,
		Surface: apigen.AgentSurfaceWorkspaceChat, Instruction: "message", InstructionID: "m1"}
	started, err := s.rt.Start(req)
	if err != nil || !started.Launched || started.InstructionState != apigen.AgentMessageStateTaken.String() {
		t.Fatalf("%+v %v", started, err)
	}
	if strings.Contains(s.pty.script, "'message'") {
		t.Fatalf("said twice: %s", s.pty.script)
	}
	if again := s.say("m1", "message", apigen.AgentMessageStateTaken.String(), ""); again.TakenAt != taken.TakenAt {
		t.Fatalf("%+v, was %+v", again, taken)
	}
	req.InstructionID, req.Instruction = "m2", "the next one"
	if again, err := s.rt.Start(req); err != nil || again.Launched || again.InstructionState != apigen.AgentMessageStateHeld.String() {
		t.Fatalf("a start of a running agent: %+v %v", again, err)
	}
}

func TestTheSessionFileShowsWhatNoHookTold(t *testing.T) {
	for name, entry := range map[string]string{"a prompt": userEntry, "taken in the middle of a turn": absorbedEntry} {
		t.Run(name, func(t *testing.T) {
			s := newTold(t)
			s.records(entry, "do\nit now") // the same words, before
			s.say("m1", "do\nit now", apigen.AgentMessageStateTyped.String(), "")
			s.records(entry, "it now")
			s.records(enqueueEntry, "do it now")
			s.say("m1", "do\nit now", apigen.AgentMessageStateTyped.String(), "")
			s.records(entry, `do\nit now`)
			s.say("m1", "do\nit now", apigen.AgentMessageStateTaken.String(), "")
			s.entered(`do\nit now`)
		})
	}
	t.Run("in another file", func(t *testing.T) {
		s := newTold(t)
		s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
		s.hook("SessionStart", `"source":"clear","session_id":"3f2504e0-4f89-11d3-9a0c-0305e82c3301"`)
		s.records(userEntry, "do it")
		s.say("m1", "do it", apigen.AgentMessageStateTaken.String(), "")
	})
}

func TestAMessageThatIsNotTakenIsSaidAgain(t *testing.T) {
	s := newTold(t)
	// Only what follows a rest may have waited long enough.
	rest := func() { time.Sleep(20 * time.Millisecond); s.rt.messagePatience = 10 * time.Millisecond }
	soon := func() { s.rt.messagePatience = time.Hour }
	s.prompt("other work")
	s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
	rest()
	s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
	s.entered("do it") // it works: the text waits in the harness

	s.records(enqueueEntry, "do it")
	s.stop()
	rest()
	s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
	s.entered("do it")
	s.records(`{"type":"queue-operation","operation":"popAll"}`, "")

	want := []string{"do it"}
	for typing := 1; ; typing++ {
		s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
		want = append(want, "") // the lone Enter
		s.entered(want...)
		soon()
		s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
		s.entered(want...)
		rest()
		s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
		if typing == maxMessageTypings {
			break
		}
		want = append(want, "do it")
		s.entered(want...)
		s.hook("Notification", `"notification_type":"idle_prompt"`) // still idle
		rest()
	}
	rest()
	s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
	s.entered(want...)
	s.prompt("do it")
	s.say("m1", "do it", apigen.AgentMessageStateTaken.String(), "")
}

func TestWhatHoldsAMessage(t *testing.T) {
	s := newTold(t)
	s.prompt("other work")
	s.hook("Notification", `"notification_type":"permission_prompt"`)
	s.say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDialog.String())
	s.hook("Notification", `"notification_type":"auth_success"`)
	s.say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDialog.String())
	s.stop()
	s.rt.registry.PersonInput(s.id, []byte("half"))
	s.say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDraft.String())
	s.rt.registry.PersonInput(s.id, []byte(" done\r"))

	end, ok := s.rt.registry.BeginTyping(s.id)
	if !ok {
		t.Fatal("the line is taken")
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		end()
	}()
	s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "") // waited for the line
	s.entered("half done", "do it")
	s.prompt("do it")

	if end, ok = s.rt.registry.BeginTyping(s.id); !ok {
		t.Fatal("the line is taken")
	}
	defer end()
	s.say("m2", "and that", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonLineBusy.String())
}

func TestAMessageWaitsForTheHarnessToStart(t *testing.T) {
	s := newTold(t)
	s.rt.terminalTurns.timeout = time.Hour
	endCommand(t, s.rt.store, s.id)
	started, err := s.rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", WrapperBranch: "ticket/qits-1",
		Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.rt.registry.AwaitOutput(s.id, 0, 5*time.Second)
	s.say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonStarting.String())
	s.hook("SessionStart", `"source":"startup"`)
	s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
	s.entered("do it")

	// Without the hook it waits on, however long the start takes.
	s.rt.agents["one"].hooks = nil
	s.rt.terminalTurns.Forget(s.id)
	s.say("m2", "next", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonStarting.String())
	s.rt.terminalTurns.timeout = time.Nanosecond
	s.say("m2", "next", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonStarting.String())
	s.hook("SessionStart", `"source":"resume"`)
	s.say("m2", "next", apigen.AgentMessageStateTyped.String(), "")
}

func TestAMessageGoesToTheNextHarnessOnce(t *testing.T) {
	for name, hold := range map[string]bool{"held": true, "typed": false} {
		t.Run(name, func(t *testing.T) {
			s := newTold(t)
			if hold {
				s.hook("Notification", `"notification_type":"permission_prompt"`)
				s.say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDialog.String())
			} else {
				s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
			}
			if stopped, err := s.rt.Yield("one"); err != nil || !stopped {
				t.Fatalf("%v %v", stopped, err)
			}
			s.ended()
			res := s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
			if !res.Restarted || res.CommandID == s.id || s.pty.launches != 2 || strings.Count(s.pty.script, "do it") != 1 {
				t.Fatalf("%+v after %d launches: %s", res, s.pty.launches, s.pty.script)
			}
			s.id = res.CommandID
			s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
			s.prompt("An initial prompt.\n\ndo it")
			s.say("m1", "do it", apigen.AgentMessageStateTaken.String(), "")
			if s.pty.launches != 2 || strings.Count(strings.Join(s.pty.lines(), "|"), "do it") > 1 {
				t.Fatalf("%d launches, entered %q", s.pty.launches, s.pty.lines())
			}
		})
	}
	t.Run("taken before it ended", func(t *testing.T) {
		s := newTold(t)
		s.say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
		s.records(userEntry, "do it")
		s.rt.registry.Terminate(s.id)
		s.ended()
		if res := s.say("m1", "do it", apigen.AgentMessageStateTaken.String(), ""); res.Restarted || s.pty.launches != 1 {
			t.Fatalf("%+v after %d launches", res, s.pty.launches)
		}
	})
}

func (s *told) ended() {
	s.t.Helper()
	for range 500 {
		if cmd, _ := s.rt.store.Find(s.id); !cmd.IsRunning() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatal("the harness still runs")
}

func TestAnInstructionIsAMessage(t *testing.T) {
	fx := covARSetupRepo(t)
	fake := &covARFakeAgentCommands{}
	rt, store, _, _ := covARNewHarness(t, fx, fake)
	fake.store = store
	req := AgentStartRequest{AgentID: "one", WorkID: "qits-1", WrapperBranch: "ticket/qits-1", Mode: apigen.AgentLaunchModeInteractive,
		Instruction: "do it", InstructionID: "m1"}
	fake.launchErr = errors.New("no")
	if _, err := rt.Start(req); err == nil {
		t.Fatal("no error")
	}
	fake.launchErr = nil
	started, err := rt.Start(req)
	if err != nil || started.InstructionState != apigen.AgentMessageStateTyped.String() || !strings.Contains(fake.lastScript, "do it") {
		t.Fatalf("%+v %v", started, err)
	}
	hooks := NewHookWebhook(HookWebhookOptions{Send: func(m Message) { rt.Tag(m) }})
	t.Cleanup(hooks.Close)
	hooks.Handle("UserPromptSubmit", mustRawMap(t, `{"prompt":"first\n\ndo it"}`), started.CommandID)
	if again, err := rt.Start(req); err != nil || again.Launched || again.InstructionState != apigen.AgentMessageStateTaken.String() {
		t.Fatalf("%+v %v", again, err)
	}
	endCommand(t, store, started.CommandID)
	if again, err := rt.Start(req); err != nil || !again.Launched || again.InstructionState != apigen.AgentMessageStateTaken.String() || strings.Contains(fake.lastScript, "do it") {
		t.Fatalf("%+v %v %s", again, err, fake.lastScript)
	}

	// A chat has it once it is written. A terminal without activity hooks tells nothing.
	chat := AgentStartRequest{AgentID: "two", WorkID: "qits-2", WrapperBranch: "ticket/qits-2", Instruction: "do it", InstructionID: "m2"}
	if started, err := rt.Start(chat); err != nil || started.InstructionState != apigen.AgentMessageStateTaken.String() {
		t.Fatalf("%+v %v", started, err)
	}
	silent := chat
	silent.AgentID, silent.Mode, silent.Harness, silent.WrapperBranch = "three", apigen.AgentLaunchModeInteractive, apigen.AgentTypeAgy, "ticket/qits-3"
	silent.AgyTermsAccepted = true
	if started, err := rt.Start(silent); err != nil || started.InstructionState != apigen.AgentMessageStateTaken.String() {
		t.Fatalf("%+v %v", started, err)
	}
}

func TestAnAdhocAgentsMessage(t *testing.T) {
	s := newPersonSession(t)
	say := func(id, text, state, reason string) AgentTurnResult {
		t.Helper()
		res, err := s.rt.Say("one", id, text)
		if err != nil || res.State != state || res.Reason != reason || res.Held != (state == apigen.AgentMessageStateHeld.String()) {
			t.Fatalf("%s: %+v %v, want %s %s", id, res, err, state, reason)
		}
		return res
	}
	say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonStarting.String())
	say("m1", "do it", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonStarting.String())
	s.starts()
	s.submitted("do it")
	say("m1", "do it", apigen.AgentMessageStateTyped.String(), "")
	s.hook("UserPromptSubmit", `"prompt":"do it"`)
	say("m1", "do it", apigen.AgentMessageStateTaken.String(), "")

	say("m2", "and that", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonWorking.String())
	s.asks()
	say("m2", "and that", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDialog.String())
	s.works()
	s.types("half")
	s.idles()
	say("m2", "and that", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonDraft.String())
	s.types(" done\r")
	s.works()
	s.idles()
	s.submitted("do it", "half done", "and that")
	say("m2", "and that", apigen.AgentMessageStateTyped.String(), "")

	// Not taken, and idle for long: typed again, without a lone Enter in the person's terminal.
	s.rt.messagePatience = 100 * time.Millisecond
	s.idles()
	time.Sleep(250 * time.Millisecond)
	say("m2", "and that", apigen.AgentMessageStateTyped.String(), "")
	s.submitted("do it", "half done", "and that", "and that")

	// It goes to the next session, once.
	s.idles()
	s.types("/model\r") // the prompt is not known to be free
	say("m3", "at last", apigen.AgentMessageStateHeld.String(), apigen.AgentTurnResultReasonMenu.String())
	endCommand(t, s.rt.store, s.id)
	s.rt.registry.Terminate(s.id)
	time.Sleep(50 * time.Millisecond)
	res := say("m3", "at last", apigen.AgentMessageStateTyped.String(), "")
	if !res.Restarted || s.queue() != 0 || !strings.Contains(s.fake.lastScript, "'at last'") {
		t.Fatalf("%+v, %d held: %s", res, s.queue(), s.fake.lastScript)
	}
}

// A hook tells that a waiting message, which now opens the session, was taken before its launch returns.
func TestAWaitingMessageOpensTheNextSession(t *testing.T) {
	s := newPersonSession(t)
	if res, err := s.rt.Say("one", "m1", "first"); err != nil || res.State != apigen.AgentMessageStateHeld.String() {
		t.Fatalf("%+v %v", res, err)
	}
	endCommand(t, s.rt.store, s.id)
	s.rt.registry.Terminate(s.id)
	time.Sleep(50 * time.Millisecond)
	s.fake.onLaunch = func(cmd commands.Command) {
		s.rt.Tag(AgentActivity{CommandID: S(cmd.ID), HookEvent: S("UserPromptSubmit"), State: S(StateBusy), Prompt: "first", At: time.Now().UnixMilli()})
	}
	if said, err := s.rt.Turn("one", "second"); err != nil || !said.Restarted || !said.Held || s.queue() != 1 {
		t.Fatalf("%+v %v, %d held", said, err, s.queue())
	}
	if res, err := s.rt.Say("one", "m1", "first"); err != nil || res.State != apigen.AgentMessageStateTaken.String() || s.queue() != 1 {
		t.Fatalf("%+v %v, %d held", res, err, s.queue())
	}
}

// The person presses Enter on the message that a dialog left in the input line.
func TestThePersonSendsAnAdhocAgentsMessage(t *testing.T) {
	s := newPersonSession(t)
	s.starts()
	go s.rt.Say("one", "m1", "notice")
	s.shows("notice")
	s.asks()
	s.submitted()
	s.types("!\r")
	s.hook("UserPromptSubmit", `"prompt":"notice!"`)
	if res, err := s.rt.Say("one", "m1", "notice"); err != nil || res.State != apigen.AgentMessageStateTaken.String() || s.queue() != 0 {
		t.Fatalf("%+v %v, %d held", res, err, s.queue())
	}
}

func TestTheTurnAnswers(t *testing.T) {
	s := newTold(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(s.rt.worktrees, nil)
	api.WireAgents(s.rt, nil, nil, nil, nil, nil, "", nil)
	post := func(path, body string, status int, want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-worktrees"+path, strings.NewReader(body)))
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != status || (want != "" && got != want) {
			t.Fatalf("%s: %d %s, want %s", body, rec.Code, got, want)
		}
	}
	plain := `{"delivered":true,"restarted":false,"commandId":"` + s.id + `","kind":"TERMINAL"}`
	post("/one/turn", `{"text":"a"}`, 200, plain)
	post("/one/turn", `{"text":"b","messageId":null}`, 200, plain)
	post("/one/turn", `{"text":"c","messageId":"m1"}`, 200, strings.TrimSuffix(plain, "}")+`,"state":"TYPED"}`)
	at := time.Now().UnixMilli()
	s.rt.Tag(AgentActivity{CommandID: S(s.id), HookEvent: S("UserPromptSubmit"), State: S(StateBusy), Prompt: "c", At: at})
	post("/one/turn", `{"text":"c","messageId":"m1"}`, 200, strings.TrimSuffix(plain, "}")+`,"state":"TAKEN","takenAt":"`+
		time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000Z")+`"}`)
	s.hook("Notification", `"notification_type":"permission_prompt"`)
	post("/one/turn", `{"text":"d","messageId":"m2"}`, 200, `{"delivered":false,"restarted":false,"commandId":"`+s.id+`","kind":"TERMINAL","state":"HELD","reason":"DIALOG"}`)
	post("/one/turn", `{"text":"d","messageId":7}`, 400, "")
	post("/other/turn", `{"text":"d","messageId":"m2"}`, 404, "")
	s.entered("a", "b", "c")

	session := s.rt.agents["one"].sessionID
	start := `{"agentId":"one","workId":"qits-1","wrapperBranch":"ticket/qits-1","instruction":"c"`
	running := `{"agentId":"one","path":"` + s.rt.agents["one"].directory + `","commandId":"` + s.id + `","launched":false,"resumed":false,"sessionId":"` + session + `"`
	post("", start+`}`, 200, running+`}`)
	post("", start+`,"instructionId":"m1"}`, 200, running+`,"instructionState":"TAKEN"}`)
	post("", start+`,"instructionId":[]}`, 400, "")
}
