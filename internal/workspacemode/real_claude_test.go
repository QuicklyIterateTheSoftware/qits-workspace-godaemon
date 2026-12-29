//go:build realclaude

package workspacemode

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// The daemon's own code types into the real Claude Code, whose model is a stand-in here, and whose home is a
// new directory (qits-5741). The tests compare what the model was given: each message of the platform once.
// The release gate does not run them, as they need the program and take minutes. How to start them:
//
//	go test -tags realclaude -c -o /tmp/real.test ./internal/workspacemode
//	cd internal/workspacemode
//	/tmp/real.test -test.v -test.parallel 8 -test.run TestRealClaude/
//	/tmp/real.test -test.v -test.parallel 8 -test.run TestRealClaudeAtRandom -seed 100 -seeds 20
//
// One session takes about 300 MB of memory, and a random one a minute. -keep names a directory that keeps the
// session files, with a trace.log of the keys, hooks and requests.
var (
	realSeed  = flag.Int64("seed", 100, "the first seed of TestRealClaudeAtRandom")
	realSeeds = flag.Int64("seeds", 10, "how many seeds")
	realKeep  = flag.String("keep", "", "a directory for the sessions")
	realFile  = flag.String("claude", "/usr/local/bin/claude", "the program")
)

// modelRequest is what the model was given.
type modelRequest struct {
	text     string
	answered bool // the answer has begun
}

type realSession struct {
	*personSession
	dir string

	mu       sync.Mutex
	mode     string        // how the model answers, see serveModel
	hookTime time.Duration // how long the hook of a prompt takes
	requests []*modelRequest
	trace    strings.Builder

	prompts, messages int
	said              map[string]bool // the messages, and whether they were TAKEN
	putAway           map[string]bool // the model had it before a /clear or /compact
}

func newRealSession(t *testing.T) *realSession {
	s := &realSession{personSession: &personSession{t: t}, mode: "fast", said: map[string]bool{}, putAway: map[string]bool{}}
	p := s.personSession
	p.rt, p.fake, _ = adhocRuntime(t)
	p.rt.logger = slog.New(slog.NewTextHandler(&p.log, nil))
	p.hooks = NewHookWebhook(HookWebhookOptions{Send: func(m Message) { p.rt.Tag(m) }, OnHook: p.rt.ObserveHook})
	t.Cleanup(p.hooks.Close)
	t.Cleanup(p.rt.registry.TerminateAll)
	t.Cleanup(p.rt.Close)
	started, err := p.rt.Start(adhocStart("one"))
	if err != nil {
		t.Fatal(err)
	}
	p.id = started.CommandID
	if s.dir = t.TempDir(); *realKeep != "" {
		if s.dir, err = os.MkdirTemp(*realKeep, "session-"); err != nil {
			t.Fatal(err)
		}
	}
	hooks, model := httptest.NewServer(http.HandlerFunc(s.serveHook)), httptest.NewServer(http.HandlerFunc(s.serveModel))
	t.Cleanup(hooks.Close)
	t.Cleanup(func() { model.CloseClientConnections(); model.Close() })

	home, work := s.dir+"/home", s.dir+"/work"
	for _, dir := range []string{home + "/.claude", work} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put := func(path string, content any) {
		raw, _ := json.Marshal(content)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const key = "scratch-dummy-key-00"
	put(home+"/.claude.json", map[string]any{"hasCompletedOnboarding": true, "theme": "dark", "bypassPermissionsModeAccepted": true,
		"customApiKeyResponses": map[string]any{"approved": []string{key}},
		"projects":              map[string]any{work: map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}}})
	put(home+"/.claude/settings.json", map[string]any{"skipDangerousModePermissionPrompt": true})
	settings := map[string]any{}
	for _, event := range []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "Stop", "StopFailure", "Notification"} {
		settings[event] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command",
			"command": "curl -fsS -m 5 -X POST --data-binary @- " + hooks.URL}}}}
	}
	put(s.dir+"/settings.json", map[string]any{"hooks": settings})
	script := fmt.Sprintf("cd '%s' && stty rows 45 cols 140; exec env -i PATH='%s' HOME='%s' TERM=xterm-256color LANG=C.UTF-8 "+
		"ANTHROPIC_BASE_URL=%s ANTHROPIC_API_KEY=%s CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1 "+
		"'%s' --dangerously-skip-permissions --settings '%s/settings.json'", work, os.Getenv("PATH"), home, model.URL, key, *realFile, s.dir)
	if _, err := p.rt.registry.Start(commands.CommandSpec{ID: p.id, Script: script}); err != nil {
		t.Fatal(err)
	}
	p.rt.registry.Attach(p.id, p)
	t.Cleanup(func() {
		_ = os.WriteFile(s.dir+"/trace.log", []byte(s.traced()+"\n"+p.log.String()), 0o600)
	})
	if !s.until(30*time.Second, func() bool { return strings.Contains(s.traced(), "hook SessionStart") }) {
		t.Fatal("Claude Code did not start: ", s.screen())
	}
	pause(1500)
	return s
}

func pause(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) }

func (s *realSession) until(limit time.Duration, done func() bool) bool {
	for began := time.Now(); !done(); pause(20) {
		if time.Since(began) > limit {
			s.notes("!! waited in vain")
			return false
		}
	}
	return true
}

func (s *realSession) notes(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(&s.trace, "%s %s\n", time.Now().Format("05.000"), fmt.Sprintf(format, args...))
}

func (s *realSession) traced() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trace.String()
}

func (s *realSession) answers(mode string) {
	s.notes("the model: %s", mode)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = mode
}

func (s *realSession) hooksTake(ms int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hookTime = time.Duration(ms) * time.Millisecond
}

func (s *realSession) serveHook(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)
	var hook struct {
		Event  string `json:"hook_event_name"`
		ID     string `json:"prompt_id"`
		Prompt string
	}
	_ = json.Unmarshal(raw, &hook)
	answer := s.hooks.HandleRaw(s.id, raw)
	s.notes("  hook %s %.8s %.60q gave %d bytes", hook.Event, hook.ID, hook.Prompt, len(answer))
	if hook.Event == "UserPromptSubmit" {
		s.mu.Lock()
		wait := s.hookTime
		s.mu.Unlock()
		time.Sleep(wait)
	}
	_, _ = w.Write(answer)
}

// texts is every string in a message's content.
func texts(content any) string {
	switch content := content.(type) {
	case string:
		return content + "\n"
	case []any:
		var all strings.Builder
		for _, one := range content {
			all.WriteString(texts(one))
		}
		return all.String()
	case map[string]any:
		var all strings.Builder
		for _, one := range content {
			all.WriteString(texts(one))
		}
		return all.String()
	}
	return ""
}

// ofCommand is what a command printed: /compact repeats the line that a hook showed to the person.
var ofCommand = regexp.MustCompile(`(?s)<local-command-stdout>.*?</local-command-stdout>`)

// serveModel is the Messages API. The modes: fast; slow<ms>, a pause before the answer; hold, no answer at
// all; start, only the headers; think and thinkdone, only a thought; part and partdone, a text that does not
// end; tool and bg, a call of Bash, in the background for the second.
func (s *realSession) serveModel(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/v1/messages") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body struct {
		Model    string
		Messages []struct{ Content any }
		Tools    []any
	}
	_ = json.Unmarshal(raw, &body)
	var all, last string
	for i, m := range body.Messages {
		text := texts(m.Content)
		if all += text; i >= len(body.Messages)-2 {
			last += text
		}
	}
	got := &modelRequest{text: ofCommand.ReplaceAllString(all, "")}
	s.mu.Lock()
	mode, n := s.mode, len(s.requests)
	if strings.Contains(last, "CRITICAL: Respond with TEXT ONLY") { // the summary of a /compact, which would tell of what it was given
		mode = "fast"
		for id := range s.said {
			s.putAway[id] = s.putAway[id] || strings.Contains(got.text, id)
		}
	} else if len(body.Tools) > 0 {
		s.requests = append(s.requests, got)
	} else {
		mode = "fast" // a title
	}
	s.mu.Unlock()
	if (mode == "bg" || mode == "tool") && strings.Contains(last, "toolu_") {
		mode = "fast"
	}
	s.notes("  request %d, answered %s, has %s", n, mode, regexp.MustCompile(`P(LATFORM|ERSON)-\d+\.`).FindAllString(got.text, -1))
	waits := func(d time.Duration) bool {
		select {
		case <-req.Context().Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	const long = 25 * time.Second
	var slow int
	if _, err := fmt.Sscanf(mode, "slow%d", &slow); mode == "hold" && !waits(long) || err == nil && !waits(time.Duration(slow)*time.Millisecond) {
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	send := func(event string, data map[string]any) {
		data["type"] = event
		raw, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
		w.(http.Flusher).Flush()
	}
	block := 0
	begins := func(content map[string]any) {
		send("content_block_start", map[string]any{"index": block, "content_block": content})
	}
	adds := func(delta map[string]any) {
		send("content_block_delta", map[string]any{"index": block, "delta": delta})
	}
	ends := func() { send("content_block_stop", map[string]any{"index": block}); block++ }
	unique := fmt.Sprintf("%d_%d", n, time.Now().UnixNano())
	send("message_start", map[string]any{"message": map[string]any{"id": "msg_" + unique, "type": "message", "role": "assistant",
		"model": body.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
	if mode == "start" && !waits(long) {
		return
	}
	if mode == "think" || mode == "thinkdone" {
		begins(map[string]any{"type": "thinking", "thinking": "", "signature": ""})
		adds(map[string]any{"type": "thinking_delta", "thinking": "I ponder"})
		if mode == "think" && !waits(long) {
			return
		}
		adds(map[string]any{"type": "signature_delta", "signature": "c2ln"})
		ends()
		if !waits(long) {
			return
		}
	}
	s.mu.Lock()
	got.answered = true
	s.mu.Unlock()
	stop := "end_turn"
	if mode == "bg" || mode == "tool" {
		stop = "tool_use"
		begins(map[string]any{"type": "tool_use", "id": "toolu_" + unique, "name": "Bash", "input": map[string]any{}})
		input := `{"command":"sleep 3; echo done","description":"x"}`
		if mode == "bg" {
			input = `{"command":"sleep 2; echo done","description":"x","run_in_background":true}`
		}
		adds(map[string]any{"type": "input_json_delta", "partial_json": input})
	} else {
		begins(map[string]any{"type": "text", "text": ""})
		adds(map[string]any{"type": "text_delta", "text": fmt.Sprintf("okay %d\n\nmore ", n)})
		if mode == "part" && !waits(long) {
			return
		}
	}
	ends()
	if mode == "partdone" && !waits(long) {
		return
	}
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 1}})
	send("message_stop", map[string]any{})
}

func (s *realSession) asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *realSession) presses(keys string) {
	s.notes("keys %q", keys)
	s.types(keys)
}

func (s *realSession) escapes() { s.presses("\x1b"); pause(1000) }
func (s *realSession) wipes()   { s.presses("\x15"); pause(300) }

// person sends a prompt.
func (s *realSession) person() {
	s.prompts++
	s.presses(fmt.Sprintf("say PERSON-%d.", s.prompts))
	pause(200)
	s.types("\r")
}

func (s *realSession) command(line string, ms int) {
	s.presses(line)
	pause(500)
	s.types("\r")
	pause(ms)
}

// shell is a "! ..." line.
func (s *realSession) shell() {
	s.presses("!")
	pause(300)
	s.command("echo hi", 2500)
}

func (s *realSession) says(id string, taken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.said[id] = taken
}

// platform tells the message until it is TAKEN, or for at most the time.
func (s *realSession) platform(id string, most time.Duration) bool {
	last := ""
	for began := time.Now(); time.Since(began) < most; pause(20) {
		told, err := s.rt.Say("one", id, "notice "+id+" of the platform")
		if err != nil {
			s.notes("%s: %v", id, err)
			return false
		}
		if now := told.State + " " + told.Reason; now != last {
			last = now
			s.notes("%s: %s", id, now)
		}
		if told.State == isTaken {
			s.says(id, true)
			return true
		}
	}
	return false
}

// takes gives the message to the model and waits until the model has it.
func (s *realSession) takes(id, mode string) {
	s.answers(mode)
	before := s.asked()
	s.platform(id, 5*time.Second)
	s.until(5*time.Second, func() bool { return s.asked() > before })
	pause(500)
}

// sees sends a prompt, and compares how often its request has each message.
func (s *realSession) sees(want map[string]int) {
	s.t.Helper()
	before := s.asked()
	s.person()
	s.until(8*time.Second, func() bool { return s.asked() > before })
	pause(700)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		s.t.Fatal("no request")
	}
	last := s.requests[len(s.requests)-1].text
	for id, times := range want {
		if got := strings.Count(last, id); got != times {
			s.t.Errorf("%s is %d times in request %d, want %d (%s)", id, got, len(s.requests)-1, times, s.dir)
		}
	}
}

// asWork makes it the session of a work agent, which gets messages while it works, too.
func (s *realSession) asWork() {
	s.rt.mu.Lock()
	defer s.rt.mu.Unlock()
	s.rt.agents["one"].adhoc = false
	s.rt.commands = typistFunc{s.rt.commands, func(id, text string) commands.GuardedInput {
		if s.rt.registry.HasDraft(id) {
			return commands.GuardedInputHeldForDraft
		}
		s.rt.registry.Input(id, []byte(text))
		pause(150)
		s.rt.registry.Input(id, []byte("\r"))
		return commands.GuardedInputWritten
	}}
}

func TestRealClaude(t *testing.T) {
	const m1, m2, m3 = "PLATFORM-1.", "PLATFORM-2.", "PLATFORM-3."
	once := map[string]int{m1: 1}
	// takenBack is an Esc before the first answer.
	takenBack := func(s *realSession) {
		s.takes(m1, "hold")
		s.escapes()
		s.wipes()
		s.answers("fast")
	}
	// inItsHook is an Esc while the message's own hook still runs, so that no session file has it.
	inItsHook := func(s *realSession) {
		s.hooksTake(1500)
		s.answers("hold")
		s.platform(m1, 5*time.Second)
		pause(300)
		s.escapes()
		pause(1500)
		s.hooksTake(0)
		s.wipes()
		s.answers("fast")
	}
	renamedAndBranched := func(s *realSession) {
		s.command("/rename foo", 1500)
		s.command("/branch", 3000)
	}
	for name, tc := range map[string]struct {
		first  bool // the message is the first prompt of the session
		course func(*realSession)
		want   map[string]int
	}{
		"taken back": {false, takenBack, once},
		"taken back twice": {false, func(s *realSession) {
			takenBack(s)
			s.answers("start")
			s.person()
			pause(900)
			s.escapes()
			s.wipes()
			s.answers("fast")
		}, once},
		"the first prompt":                       {true, takenBack, once},
		"answered":                               {false, func(s *realSession) { s.takes(m1, "fast") }, once},
		"the answer has begun":                   {false, func(s *realSession) { s.takes(m1, "part"); s.escapes(); s.wipes(); s.answers("fast") }, once},
		"/clear":                                 {false, func(s *realSession) { takenBack(s); s.command("/clear", 2500) }, once},
		"/compact":                               {false, func(s *realSession) { takenBack(s); s.command("/compact", 4000) }, once},
		"a shell line":                           {false, func(s *realSession) { takenBack(s); s.shell() }, once},
		"the first prompt, a shell line":         {true, func(s *realSession) { takenBack(s); s.shell() }, once},
		"the first prompt, taken back twice, a shell line": {true, func(s *realSession) {
			takenBack(s)
			s.answers("hold")
			before := s.asked()
			s.person()
			s.until(6*time.Second, func() bool { return s.asked() > before })
			pause(500)
			s.escapes()
			s.wipes()
			s.answers("fast")
			s.shell()
		}, once},
		"the first after a /clear, a shell line": {false, func(s *realSession) { s.command("/clear", 2500); takenBack(s); s.shell() }, once},
		"answered, a shell line":                 {true, func(s *realSession) { s.takes(m1, "fast"); s.shell() }, once},
		"/rename and /branch":                    {false, func(s *realSession) { takenBack(s); renamedAndBranched(s) }, once},
		"the first prompt, /rename and /branch":  {true, func(s *realSession) { takenBack(s); renamedAndBranched(s) }, once},
		"in its hook":                            {false, inItsHook, once},
		"in its hook, a shell line":              {false, func(s *realSession) { inItsHook(s); s.shell() }, once},
		"in its hook, /rename and /branch":       {false, func(s *realSession) { inItsHook(s); renamedAndBranched(s) }, once},
		"two that waited begin one turn":         {false, func(s *realSession) { waited(s, m1, m2); s.answers("fast"); pause(4000) }, map[string]int{m1: 1, m2: 1}},
		"two that waited, a third before the answer": {false, func(s *realSession) {
			waited(s, m1, m2)
			pause(2500)
			s.platform(m3, 3*time.Second)
			pause(3500)
			s.answers("fast")
			pause(2500)
		}, map[string]int{m1: 1, m2: 1, m3: 1}},
		"two that waited, taken back": {false, func(s *realSession) {
			waited(s, m1, m2)
			before := s.asked()
			s.answers("hold")
			s.until(6*time.Second, func() bool { return s.asked() > before })
			pause(700)
			s.escapes()
			s.wipes()
			s.answers("fast")
		}, map[string]int{m1: 1, m2: 1}},
		"waiting message, Ctrl-C right after Stop": {false, func(s *realSession) {
			s.asWork()
			s.answers("slow2500")
			s.person()
			pause(900)
			s.platform(m1, 2*time.Second)
			s.answers("hold")
			stops := strings.Count(s.traced(), "hook Stop")
			for began := time.Now(); time.Since(began) < 6*time.Second && strings.Count(s.traced(), "hook Stop") == stops; {
				pause(2)
			}
			pause(20)
			s.presses("\x03")
			pause(1200)
			for range 3 {
				s.wipes()
				s.presses("\x7f")
				pause(100)
			}
			s.answers("fast")
		}, once},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newRealSession(t)
			if !tc.first {
				s.sees(nil)
			}
			tc.course(s)
			s.sees(tc.want)
			s.sees(tc.want)
		})
	}
}

// waited lets two messages wait behind a turn of a work agent.
func waited(s *realSession, first, second string) {
	s.asWork()
	s.answers("slow2500")
	s.person()
	pause(700)
	s.platform(first, 2*time.Second)
	pause(300)
	s.platform(second, 2*time.Second)
}

// A person and the platform at random moments, the same for the same seed.
func TestRealClaudeAtRandom(t *testing.T) {
	modes := []string{"hold", "hold", "start", "think", "thinkdone", "part", "partdone", "fast", "fast", "slow300", "slow700", "bg", "tool"}
	for seed := *realSeed; seed < *realSeed+*realSeeds; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewSource(seed))
			s := newRealSession(t)
			s.person()
			pause(1200)
			pending := ""
			for range 14 {
				s.answers(modes[random.Intn(len(modes))])
				if random.Intn(3) > 0 {
					if pending == "" {
						s.messages++
						pending = fmt.Sprintf("PLATFORM-%d.", s.messages)
						s.says(pending, false)
					}
					if s.platform(pending, time.Duration(300+random.Intn(1500))*time.Millisecond) {
						pending = ""
					}
				} else {
					s.person()
				}
				if random.Intn(4) == 0 { // it waits, or comes right behind
					pause(random.Intn(300))
					s.person()
				}
				pause(random.Intn(1100))
				if random.Intn(5) > 0 {
					key := "\x1b"
					if random.Intn(4) == 0 {
						key = "\x03"
					}
					s.presses(key)
					pause(150 + random.Intn(700))
					switch what := random.Intn(10); {
					case what == 5, what == 6:
						s.presses("\r")
					case what == 7:
						s.presses(" and more\r")
					default:
						s.presses("\x15")
						pause(150)
					}
				}
				if what := random.Intn(14); what < 3 {
					s.answers("fast")
					pause(400)
					s.escapes()
					s.wipes()
					s.putsAway()
					s.command([]string{"/clear", "/compact", "/branch"}[what], 3500)
				}
			}
			s.finishes()
		})
	}
}

// putsAway: a message that was answered need not be in the conversation any more.
func (s *realSession) putsAway() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, one := range s.requests {
		for id := range s.said {
			s.putAway[id] = s.putAway[id] || one.answered && strings.Contains(one.text, id)
		}
	}
}

// finishes answers all that is left, and looks for messages that were lost or came twice.
func (s *realSession) finishes() {
	s.answers("fast")
	pause(300)
	s.escapes()
	s.wipes()
	for range 3 {
		s.sees(nil)
	}
	for id, taken := range s.said {
		if !taken {
			s.platform(id, 6*time.Second)
		}
	}
	pause(500)
	s.sees(nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.requests[len(s.requests)-1].text
	for id, taken := range s.said {
		for n, one := range s.requests {
			if times := strings.Count(one.text, id); times > 1 {
				// The person may have done it: Enter on the text that came back, after another turn had taken the message.
				s.t.Errorf("TWICE: %s is %d times in request %d (%s)", id, times, n, s.dir)
				break
			}
		}
		if taken && !s.putAway[id] && !strings.Contains(last, id) {
			s.t.Errorf("LOST: %s (%s)", id, s.dir)
		}
	}
}
