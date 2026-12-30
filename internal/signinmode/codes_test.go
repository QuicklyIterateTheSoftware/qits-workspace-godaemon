package signinmode

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// wantFile waits until the fake CLI has left name.
func (tr *trial) wantFile(name string) {
	tr.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(tr.dir, name)); err == nil {
			return
		}
	}
	tr.t.Errorf("the CLI did not come to %s", name)
}

// asksAgain is a CLI that asks until it gets the code of the example, and leaves a file for each wrong one.
const asksAgain = asks + `n=0; while [ "$code" != "$(cat "$ctl/right")" ]; do
n=$((n+1)); echo "That is not the full code."; printf 'Paste code here if prompted > '; touch "$ctl/wrong$n"; read -r code; done; `

func newTrialThatAsksAgain(t *testing.T, harness, then string) *trial {
	tr := newTrial(t, harness, asksAgain+then)
	if err := os.WriteFile(filepath.Join(tr.dir, "right"), []byte(theCode(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestACLIThatAsksAgain(t *testing.T) {
	for _, harness := range bothHarnesses {
		t.Run(harness, func(t *testing.T) {
			tr := newTrialThatAsksAgain(t, harness, "login")
			wantCode(t, tr.serve(func(p peer) {
				p.awaited()
				for _, n := range []string{"1", "2"} {
					p.send(`{"type":"code","code":"wrong authorization-code ` + n + `"}`)
					tr.wantFile("wrong" + n)
				}
				p.sendCode()
				p.want(`"credential"`) // and no frame before it
				_ = p.conn.Close(websocket.StatusNormalClosure, "")
			}), 0)
		})
		t.Run(harness+" and repeats each", func(t *testing.T) {
			tr := newTrial(t, harness, asks+`read -r again; echo "neither $code nor $again"; exit 1`)
			wantCode(t, tr.serve(func(p peer) {
				p.awaited()
				p.sendCode()
				p.send(`{"type":"code","code":"other-code"}`)
				p.want("neither [removed] nor [removed]")
				p.rest()
			}), 1)
		})
		t.Run(harness+" has one deadline for all", func(t *testing.T) {
			tr := newTrialThatAsksAgain(t, harness, "login")
			tr.opts.deadline = 1500 * time.Millisecond
			wantCode(t, tr.serve(func(p peer) {
				p.awaited()
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					p.want("nobody finished the sign-in in time")
					p.rest()
				}()
				for end := time.After(10 * time.Second); ; {
					select {
					case <-ended:
						return
					case <-end:
						t.Error("a further code gives more time")
						return
					case <-time.After(200 * time.Millisecond):
						_ = p.conn.Write(tr.ctx, websocket.MessageText, []byte(`{"type":"code","code":"wrong"}`))
					}
				}
			}), 1)
		})
	}
}

// A person who sends the code twice does not lose the login that the first one brought.
func TestACodeThatTheCLIReadsNoMore(t *testing.T) {
	tr := newTrial(t, harnessClaude, asks+`exec 0<&-; touch "$ctl/deaf"; while [ ! -e "$ctl/go" ]; do sleep 0.02; done; login`)
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		p.sendCode()
		tr.wantFile("deaf")
		p.sendCode()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if strings.Contains(tr.log.String(), "takes no further code") {
				break
			}
		}
		if err := os.WriteFile(filepath.Join(tr.dir, "go"), nil, 0o600); err != nil {
			t.Error(err)
		}
		p.want(`"credential"`)
		_ = p.conn.Close(websocket.StatusNormalClosure, "")
	}), 0)
	tr.wantLog("takes no further code")
}

// Codes that nobody reads fill the pipe. That must not hold up the rest for good.
func TestACLIThatDoesNotRead(t *testing.T) {
	tr := newTrial(t, harnessClaude, `echo "visit: $address"`+stays)
	tr.opts.write = 300 * time.Millisecond
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		for range 30 { // the pipe takes 16
			_ = p.conn.Write(tr.ctx, websocket.MessageText, []byte(`{"type":"code","code":"`+strings.Repeat("a", codeMax)+`"}`))
			time.Sleep(5 * time.Millisecond)
		}
		p.want("could not hand the code to the claude sign-in")
		p.rest()
	}), 1)
}

// The daemon still waits to hand over a code when the cancel comes.
func TestACancelWhileTheInputOfTheCLIIsFull(t *testing.T) {
	tr := newTrial(t, harnessClaude, `echo "visit: $address"; login`+"\n"+stays)
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		for range 30 { // the pipe takes 16
			p.send(`{"type":"code","code":"` + strings.Repeat("a", codeMax) + `"}`)
			time.Sleep(5 * time.Millisecond)
		}
		if n := strings.Count(tr.log.String(), "the sign-in got its code"); n == 0 || n >= 30 {
			t.Errorf("the CLI took %d codes, so its input is not full", n)
		}
		p.send(example(t, "cancel.json"))
		_, data, err := p.conn.Read(tr.ctx)
		if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Errorf("a frame of %d bytes, or no goodbye: %v", len(data), err)
		}
	}), 0)
	tr.wantLog(`"result":"cancelled"`)
}

// The CLI has ended, with a login or without, and what the service sent meanwhile has arrived: codes, and a cancel behind
// them.
func TestACancelBehindCodesWinsOverTheLogin(t *testing.T) {
	for name, c := range map[string]struct{ codes, exit int }{
		"one code": {1, 0}, "more than can wait": {codesWaiting + 5, 0}, "a CLI that failed": {1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			tr := newTrial(t, harnessClaude, "")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				p := peer{tr, conn}
				for range c.codes {
					p.sendCode()
				}
				p.send(example(t, "cancel.json"))
				p.rest()
			}))
			defer server.Close()

			cfg := Config{harness: harnessClaude, address: "ws" + strings.TrimPrefix(server.URL, "http"), token: testToken}
			s := &signIn{cfg: cfg, opts: tr.opts, logger: daemonlog.New(&tr.log, nil)}
			var err error
			if s.socket, err = connect(tr.ctx, cfg, tr.opts, s.logger); err != nil {
				t.Fatal(err)
			}
			if s.home, err = newHome(tr.opts.root); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.home, ".claude/.credentials.json"), []byte(tr.left("login")), 0o600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-s.socket.cancelled:
			case <-time.After(5 * time.Second):
				t.Error("the cancel is not seen behind the codes")
			}
			result, code := s.ended(tr.ctx, c.exit)
			s.socket.close(tr.opts)
			server.Close() // waits for the service, so its frames can be read
			if result != "cancelled" || code != 0 || len(tr.frames) != 0 {
				t.Errorf("%s with exit code %d, and %d frames were sent", result, code, len(tr.frames))
			}
			tr.wantNothingLeft()
		})
	}
}

// Both are there when the daemon looks, so it has to choose; hence more than one round.
func TestACancelBeforeTheConnectionEndsCounts(t *testing.T) {
	for range 12 {
		tr := newTrial(t, harnessClaude, stays)
		wantCode(t, tr.serve(func(p peer) {
			p.send(example(t, "cancel.json"))
			_ = p.conn.CloseNow()
		}), 0)
	}
	for range 20 {
		tr := newTrial(t, harnessClaude, stays)
		wantCode(t, tr.serve(func(p peer) {
			p.send(example(t, "cancel.json"))
			_ = p.conn.Close(websocket.StatusNormalClosure, "")
		}), 0)
	}
}

// A cancel that arrives while the CLI is being ended still wins over the failure that started the stop.
func TestACancelWhileTheCLIIsEndingCounts(t *testing.T) {
	tr := newTrial(t, harnessClaude, stays)
	cancelSent := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		p := peer{tr, conn}
		<-cancelSent
		p.send(example(t, "cancel.json"))
		p.rest()
	}))
	defer server.Close()

	cfg := Config{harness: harnessClaude, address: "ws" + strings.TrimPrefix(server.URL, "http"), token: testToken}
	s := &signIn{cfg: cfg, opts: tr.opts, logger: daemonlog.New(&tr.log, nil), url: make(chan string, 1)}
	var err error
	if s.socket, err = connect(tr.ctx, cfg, tr.opts, s.logger); err != nil {
		t.Fatal(err)
	}
	if s.home, err = newHome(tr.opts.root); err != nil {
		t.Fatal(err)
	}
	if s.cli, err = start(commandOf(s.cfg.harness, s.home, os.Getenv), s.read); err != nil {
		t.Fatal(err)
	}
	tr.wantFile("busy")

	// Hold kill lock so s.fail pauses inside s.clear() while ending the CLI.
	s.cli.kill.Lock()
	done := make(chan struct{})
	var result string
	var code int
	go func() {
		defer close(done)
		result, code = s.fail("nobody finished the sign-in in time")
	}()
	close(cancelSent)
	select {
	case <-s.socket.cancelled:
	case <-time.After(5 * time.Second):
		s.cli.kill.Unlock()
		t.Fatal("cancel was not received")
	}
	s.cli.kill.Unlock()
	<-done
	s.socket.close(tr.opts)
	server.Close()

	if result != "cancelled" || code != 0 || len(tr.frames) != 0 {
		t.Errorf("%s with exit code %d, and %d frames were sent", result, code, len(tr.frames))
	}
	tr.wantNothingLeft()
}

// What the service has to know, and what only the code decides.
func TestTheContractSaysIt(t *testing.T) {
	content, err := os.ReadFile("../../docs/sign-in-socket.md")
	if err != nil {
		t.Fatal(err)
	}
	contract := strings.Join(strings.Fields(string(content)), " ")

	root := t.TempDir()
	home, err := newHome(root)
	if err != nil {
		t.Fatal(err)
	}
	pattern := "qits-sign-in-*"
	if ok, _ := filepath.Match(pattern, filepath.Base(home)); !ok {
		t.Errorf("the home is %s", home)
	}
	for _, want := range []string{
		"at most " + strconv.Itoa(codeMax) + " bytes",
		"A further `code`** is taken for as long as the CLI runs",
		"After a SIGKILL",
		"`" + filepath.Join(defaults.root, pattern) + "` stays",
		"with the login if the CLI had written it",
		"the service always removes the container",
	} {
		if !strings.Contains(contract, want) {
			t.Errorf("the contract does not say %q", want)
		}
	}
}
