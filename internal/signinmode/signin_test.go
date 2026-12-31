package signinmode

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

var bothHarnesses = []string{harnessClaude, harnessAgy}

func TestASignInIsHandedOver(t *testing.T) {
	for _, harness := range bothHarnesses {
		t.Run(harness, func(t *testing.T) {
			tr := newTrial(t, harness, asks+`printf %s "$code" > "$ctl/code"; login; echo "$(cat "$file")"`)
			t.Setenv("QITS_TOKEN", "marker-of-another-token")
			t.Setenv("HTTPS_PROXY", "http://user:marker-of-a-password@127.0.0.1:1")
			t.Setenv("CLAUDE_CONFIG_DIR", "/claude-home/.claude")
			code := tr.serve(func(p peer) {
				starting := p.want("STARTING")
				if harness == harnessClaude {
					wantExample(t, "progress-starting.json", starting)
				}
				wantExample(t, "progress-awaiting-code.json", p.next())
				p.sendCode()
				wantExample(t, "credential-"+harness+".json", p.next())
				if tr.left("home") == "" {
					t.Error("the CLI did not run")
				}
				tr.wantNothingLeft() // before the login is taken
				_ = p.conn.Close(websocket.StatusNormalClosure, "")
			})
			wantCode(t, code, 0)
			tr.wantLog(`"result":"login taken"`)
			if got := tr.left("code"); got != theCode(t) {
				t.Errorf("the CLI got another code, of %d bytes", len(got))
			}
			if tr.token != "Bearer "+testToken {
				t.Error("the service got another token")
			}

			home := tr.left("home")
			if filepath.Dir(home) != tr.opts.root {
				t.Errorf("the home is %q", home)
			}
			if got := tr.left("modes"); got != "700\n700\n700\n" {
				t.Errorf("the modes are %q", got)
			}
			want := home + "\nauth\nlogin\n"
			if harness == harnessAgy {
				want = home + "\n--no-server\n--output-format\ntext\n-p\nReply with OK\n"
			}
			if got := tr.left("args"); got != want {
				t.Errorf("started as %q", got)
			}
			known := []string{"HOME", "TMPDIR", "PATH", "LANG", "LC_ALL", "TZ", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS",
				"PWD", "SHLVL", "_", "OLDPWD"} // the last ones are bash's
			if harness == harnessClaude {
				known = append(known, "CLAUDE_CONFIG_DIR", "DISABLE_AUTOUPDATER", "CLAUDE_CODE_FULL_SIGN_IN_LINK")
			} else {
				known = append(known, "AGY_CLI_DISABLE_AUTO_UPDATE", "SHELL")
			}
			own := []string{"CLAUDE_CONFIG_DIR=" + home + "/.claude", "CLAUDE_CODE_FULL_SIGN_IN_LINK=1"}
			if harness == harnessAgy {
				own = []string{"AGY_CLI_DISABLE_AUTO_UPDATE=true"}
			}
			vars := "\x00" + tr.left("variables")
			for _, wantVar := range own {
				if !strings.Contains(vars, "\x00"+wantVar+"\x00") {
					t.Errorf("the CLI does not see %s", wantVar)
				}
			}
			for entry := range strings.SplitSeq(strings.Trim(tr.left("variables"), "\x00"), "\x00") {
				name, value, _ := strings.Cut(entry, "=")
				if !slices.Contains(known, name) || strings.Contains(value, "marker-") || strings.Contains(value, "/claude-home") {
					t.Errorf("the CLI sees %s", name)
				}
			}
		})
	}
}

// Claude auth login receives CLAUDE_CODE_FULL_SIGN_IN_LINK=1, gets user:voice added to its relayed authorize URL,
// and scrubs both original and augmented URLs on failure.
func TestClaudeSignInAugmentsVoiceScopeAndScrubsBothURLs(t *testing.T) {
	const (
		rawURL = "https://claude.com/cai/oauth/authorize?code=true&client_id=example-client-id&response_type=code" +
			"&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback" +
			"&scope=org%3Acreate_api_key+user%3Aprofile+user%3Ainference" +
			"&code_challenge=example-code-challenge&code_challenge_method=S256&state=example-sign-in-state"
		wantURL = "https://claude.com/cai/oauth/authorize?code=true&client_id=example-client-id&response_type=code" +
			"&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback" +
			"&scope=org%3Acreate_api_key+user%3Aprofile+user%3Ainference+user%3Avoice" +
			"&code_challenge=example-code-challenge&code_challenge_method=S256&state=example-sign-in-state"
	)

	t.Run("relays augmented URL and sets full-link env", func(t *testing.T) {
		tr := newTrial(t, harnessClaude, asks+`login`)
		if err := os.WriteFile(filepath.Join(tr.dir, "address"), []byte(rawURL), 0o600); err != nil {
			t.Fatal(err)
		}
		var relayed string
		wantCode(t, tr.serve(func(p peer) {
			p.want("STARTING")
			relayed, _ = parsed(t, p.want("AWAITING_CODE"))["url"].(string)
			p.sendCode()
			p.want(`"credential"`)
			_ = p.conn.Close(websocket.StatusNormalClosure, "")
		}), 0)
		if relayed != wantURL {
			t.Errorf("relayed %q\nwant    %q", relayed, wantURL)
		}
		if !strings.Contains("\x00"+tr.left("variables"), "\x00CLAUDE_CODE_FULL_SIGN_IN_LINK=1\x00") {
			t.Error("CLAUDE_CODE_FULL_SIGN_IN_LINK=1 was not set")
		}
	})

	t.Run("does not duplicate user:voice if CLI already included it", func(t *testing.T) {
		tr := newTrial(t, harnessClaude, asks+`login`)
		if err := os.WriteFile(filepath.Join(tr.dir, "address"), []byte(wantURL), 0o600); err != nil {
			t.Fatal(err)
		}
		var relayed string
		wantCode(t, tr.serve(func(p peer) {
			p.want("STARTING")
			relayed, _ = parsed(t, p.want("AWAITING_CODE"))["url"].(string)
			p.sendCode()
			p.want(`"credential"`)
			_ = p.conn.Close(websocket.StatusNormalClosure, "")
		}), 0)
		if relayed != wantURL {
			t.Errorf("relayed %q\nwant    %q", relayed, wantURL)
		}
	})

	for name, c := range map[string]struct{ does, want string }{
		"nothing after visit": {`exit 7`, "the claude sign-in failed without a word"},
		"original URL":        {`echo "visit $address again"; exit 1`, "visit [removed] again"},
		"augmented URL":       {`echo "visit ` + wantURL + ` again"; exit 1`, "visit [removed] again"},
		"challenge":           {`c=${address#*code_challenge=}; echo "proof ${c%%&*} is old"; exit 1`, "proof [removed] is old"},
	} {
		t.Run("failure scrubs "+name, func(t *testing.T) {
			tr := newTrial(t, harnessClaude, asks+c.does)
			if err := os.WriteFile(filepath.Join(tr.dir, "address"), []byte(rawURL), 0o600); err != nil {
				t.Fatal(err)
			}
			wantCode(t, tr.serve(func(p peer) {
				p.awaited()
				p.sendCode()
				if got := parsed(t, p.want("failed"))["detail"]; got != c.want {
					t.Errorf("failed with %q, want %q", got, c.want)
				}
				p.rest()
			}), 1)
		})
	}
}

// The last words of a CLI that repeats all that it knows.
func TestAFailureSaysWhyWithoutASecret(t *testing.T) {
	const talks = `; [ -f "$file" ] && access=$(sed 's/.*cces[^"]*":"\([^"]*\)".*/\1/' "$file"); `
	for _, harness := range bothHarnesses {
		for name, c := range map[string]struct{ does, want string }{
			"its own words":        {`echo "Login failed: Request failed with status code 400"; exit 1`, "Login failed: Request failed with status code 400"},
			"the code":             {`echo "invalid code $code given"; exit 1`, "invalid code [removed] given"},
			"a part of the code":   {`echo "invalid code ${code%%#*} given"; exit 1`, "invalid code [removed] given"},
			"a shortened code":     {`echo "bad ${code:0:14}... given"; exit 1`, "bad [removed]... given"},
			"the address":          {`echo "visit $address again"; exit 1`, "visit [removed] again"},
			"the state":            {`echo "state ${code##*#} is old"; exit 1`, "state [removed] is old"},
			"the challenge":        {`c=${address#*code_challenge=}; echo "proof ${c%%&*} is old"; exit 1`, "proof [removed] is old"},
			"a part of the token":  {`echo "Bearer ` + testToken[:18] + ` refused"; exit 1`, "Bearer [removed] refused"},
			"the login":            {`login` + talks + `echo "token $access refused"; exit 1`, "token [removed] refused"},
			"a login on two lines": {`login` + talks + `printf 'token\n%s\n%s refused\n' "${access:0:13}" "${access:13}"; exit 1`, "[removed] refused"},
			"an unknown token":     {`echo "token sk-ant-oat01-AbCdEfGhIjKlMn refused"; exit 1`, "token [removed] refused"},
			"nothing else":         {`echo "$code"; exit 1`, "the " + harness + " sign-in failed without a word"},
			"nothing":              {`exit 7`, "the " + harness + " sign-in failed without a word"},
			"the socket's token":   {`echo "Bearer ` + testToken + ` refused"; exit 1`, "Bearer [removed] refused"},
		} {
			t.Run(harness+" "+name, func(t *testing.T) {
				tr := newTrial(t, harness, asks+c.does)
				code := tr.serve(func(p peer) {
					p.awaited()
					p.sendCode()
					if got := parsed(t, p.want("failed")); got["detail"] != c.want || len(got) != 2 {
						t.Errorf("failed with %q, not %q", got["detail"], c.want)
					}
					if name == "its own words" {
						wantExample(t, "failed.json", tr.frames[2])
					}
					p.rest()
				})
				wantCode(t, code, 1)
			})
		}
	}
}

func TestOnlyARealLoginIsSent(t *testing.T) {
	for _, harness := range bothHarnesses {
		for name, c := range map[string]struct{ does, want string }{
			"none":            {``, "missing"},
			"not JSON":        {`echo "claude-access agy-access {" > "$ctl/other"; login "$ctl/other"`, "unreadable"},
			"no login":        {`echo '{"claudeAiOauth":{"accessToken":" "},"token":{"access_token":"claude-access"}}' > "$ctl/other"; login "$ctl/other"`, "empty"},
			"a placeholder":   {`sed 's/example-[a-z]*-refresh-token/qits-egress-placeholder/' "$ctl/login" > "$ctl/other"; login "$ctl/other"`, "placeholder"},
			"a link":          {`login; mv "$file" "$ctl/moved"; ln -s "$ctl/moved" "$file"`, "unreadable"},
			"a pipe":          {`login; mv "$file" "$ctl/moved"; mkfifo "$file"`, "unreadable"},
			"too big":         {`login; head -c 2000000 /dev/zero | tr '\0' ' ' >> "$file"`, "unreadable"},
			"another failure": {`login; exit 3`, ""},
		} {
			t.Run(harness+" "+name, func(t *testing.T) {
				tr := newTrial(t, harness, asks+c.does)
				code := tr.serve(func(p peer) {
					p.awaited()
					p.sendCode()
					detail, _ := parsed(t, p.want(`"failed"`))["detail"].(string)
					if c.want != "" && detail != "the "+harness+" sign-in left no login ("+c.want+")" {
						t.Errorf("failed with %q", detail)
					}
					p.rest()
				})
				wantCode(t, code, 1)
			})
		}
	}
}

// waits is a CLI that does not end by itself, with children that hide: in a session of their own, without a parent, and deaf
// to all signals but one. It also leaves a directory that cannot be emptied.
const waits = `mkdir -p "$HOME/x/y"; echo a > "$HOME/x/y/z"; chmod 500 "$HOME/x/y" "$HOME/x"
for i in 1 2 3; do (trap '' HUP TERM INT; setsid bash -c 'trap "" HUP TERM INT; while :; do sleep 0.05; done' & ) & done
trap '' HUP TERM INT
`

const stays = `
touch "$ctl/busy"; while :; do sleep 0.05; done`

func (tr *trial) wantBusy() {
	tr.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(tr.dir, "busy")); err == nil && len(processesOf(tr.opts.root)) >= 4 {
			return
		}
	}
	tr.t.Error("the CLI is not at work")
}

// Whatever ends a sign-in, and whenever: serve looks for what is left.
func TestNothingIsLeft(t *testing.T) {
	ends := map[string]struct {
		how    func(*trial, peer)
		change func(*trial)
		code   int
		detail string
		result string
	}{
		"cancel": {how: func(_ *trial, p peer) {
			p.send(example(t, "cancel.json"))
			if _, _, err := p.conn.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				t.Errorf("the daemon did not say goodbye")
			}
		}, code: 0, result: "cancelled"},
		"lost": {how: func(_ *trial, p peer) { _ = p.conn.CloseNow() }, code: 1, result: "connection lost"},
		"closed early": {how: func(_ *trial, p peer) { _ = p.conn.Close(websocket.StatusNormalClosure, theCode(t)) }, code: 1,
			result: "connection lost"},
		"timeout": {how: func(*trial, peer) {}, change: func(tr *trial) { tr.opts.deadline = 1500 * time.Millisecond }, code: 1,
			detail: "nobody finished the sign-in in time", result: "failed"},
		"stopped": {how: func(tr *trial, _ peer) { tr.stop() }, code: 1,
			detail: "the daemon was stopped before the sign-in ended", result: "failed"},
	}
	for _, harness := range bothHarnesses {
		for end, e := range ends {
			for when, scenario := range map[string]string{
				"before the address": waits + stays,
				"before the code":    waits + `echo "visit: $address"` + stays,
				"after the code":     waits + asks + `login; echo "$code $(cat "$file")"` + stays,
			} {
				t.Run(harness+" "+end+" "+when, func(t *testing.T) {
					tr := newTrial(t, harness, scenario)
					if e.change != nil {
						e.change(tr)
					}
					code := tr.serve(func(p peer) {
						p.want("STARTING")
						if when != "before the address" {
							p.want("AWAITING_CODE")
						}
						if when == "after the code" {
							p.sendCode()
						}
						tr.wantBusy()
						e.how(tr, p)
						if e.detail == "" {
							return
						}
						// tr.ctx may be over, so the frame is read without it
						if _, data, err := p.conn.Read(t.Context()); err != nil || parsed(t, string(data))["detail"] != e.detail {
							t.Errorf("no %q but %s (%v)", e.detail, data, err)
						}
						_, _, _ = p.conn.Read(t.Context())
					})
					wantCode(t, code, e.code)
					tr.wantLog(`"result":"` + e.result + `"`)
				})
			}
		}
	}
}

// What the image's hook left running is not the CLI's.
func TestAProcessFromBeforeStays(t *testing.T) {
	other := exec.Command("bash", "-c", "while :; do sleep 0.05; done")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-other.Process.Pid, syscall.SIGKILL)
		_ = other.Wait()
	}()
	tr := newTrial(t, harnessClaude, asks+"exit 1")
	tr.serve(func(p peer) {
		p.awaited()
		p.sendCode()
		p.rest()
	})
	if p := processes()[other.Process.Pid]; p.parent != os.Getpid() || p.dead {
		t.Error("it was killed")
	}
}

func TestACLIThatDoesNotStart(t *testing.T) {
	tr := newTrial(t, harnessClaude, "")
	t.Setenv("PATH", t.TempDir())
	wantCode(t, tr.serve(func(p peer) {
		p.want("STARTING")
		p.want("could not start the claude sign-in")
		p.rest()
	}), 1)

}

func TestAHomeThatCannotBeMade(t *testing.T) {
	tr := newTrial(t, harnessClaude, "")
	if err := os.Remove(tr.opts.root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Mkdir(tr.opts.root, 0o755) }()
	wantCode(t, tr.serve(func(p peer) {
		p.want("STARTING")
		p.want("could not make a home for the claude sign-in")
		_ = os.Mkdir(tr.opts.root, 0o755) // for the look at what is left
		p.rest()
	}), 1)
}

// short gives up soon.
func short(opts options) options {
	opts.connect = 200 * time.Millisecond
	return opts
}

// The service alone says whether the login is taken.
func TestTheCloseAfterTheLogin(t *testing.T) {
	for name, c := range map[string]struct {
		how    func(*trial, peer)
		code   int
		result string
	}{
		"taken":   {func(_ *trial, p peer) { _ = p.conn.Close(websocket.StatusNormalClosure, "") }, 0, "login taken"},
		"refused": {func(_ *trial, p peer) { _ = p.conn.Close(websocket.StatusInternalError, "claude-access") }, 1, "login not taken"},
		"lost":    {func(_ *trial, p peer) { _ = p.conn.CloseNow() }, 1, "login not taken"},
		"silent":  {func(_ *trial, p peer) { p.rest() }, 1, "no answer to the login"},
		"cancel is too late": {func(_ *trial, p peer) {
			p.send(example(t, "cancel.json"))
			_ = p.conn.Close(websocket.StatusNormalClosure, "")
		}, 0, "login taken"},
		"stopped": {func(tr *trial, p peer) { tr.stop(); _, _, _ = p.conn.Read(t.Context()) }, 1, "stopped before the login was taken"},
	} {
		t.Run(name, func(t *testing.T) {
			tr := newTrial(t, harnessClaude, asks+"login")
			tr.opts.taken = time.Second
			wantCode(t, tr.serve(func(p peer) {
				p.awaited()
				p.sendCode()
				p.want(`"credential"`)
				c.how(tr, p)
			}), c.code)
			tr.wantLog(`"result":"` + c.result + `"`)
		})
	}
}

// Frames that are none of the contract are ignored, and what they hold is not logged.
func TestFramesThatAreIgnored(t *testing.T) {
	tr := newTrial(t, harnessClaude, `sleep 0.3; `+asks+`printf %s "$code" > "$ctl/code"; login`)
	wantCode(t, tr.serve(func(p peer) {
		p.want("STARTING")
		p.sendCode() // nobody awaits it yet
		p.want("AWAITING_CODE")
		for _, text := range []string{
			`{"type":"hello","code":"authorization-code"}`, `{"code":"authorization-code"}`, `authorization-code`, `["authorization-code"]`,
			`{"type":7,"code":"authorization-code"}`, `null`, ``,
			`{"type":"code"}`, `{"type":"code","code":null}`, `{"type":"code","code":["authorization-code"]}`, `{"type":"code","code":" "}`,
			`{"type":"code","code":"authorization-code\nauthorization-code"}`, `{"type":"code","code":"authorization-code\u0003"}`,
			`{"type":"code","code":"` + strings.Repeat("a", codeMax+1) + `"}`,
			`{"type":"code","code":"` + strings.Repeat("ä", codeMax/2+1) + `"}`, // the limit is in bytes
			`{"type":"` + strings.Repeat("x", maxFrame-len(`{"type":""}`)) + `"}`,
		} {
			p.send(text)
		}
		if err := p.conn.Write(tr.ctx, websocket.MessageBinary, []byte(example(t, "cancel.json"))); err != nil {
			t.Error(err)
		}
		p.sendCode()
		p.want(`"credential"`)
		_ = p.conn.Close(websocket.StatusNormalClosure, "")
	}), 0)
	if got := tr.left("code"); got != theCode(t) {
		t.Errorf("the CLI got another code, of %d bytes", len(got))
	}
	if n := strings.Count(tr.log.String(), "a code was not taken"); n != 9 {
		t.Errorf("%d codes were not taken\n%s", n, tr.log.String())
	}
}

// The longest code of the contract reaches the CLI whole, also through the terminal that agy reads from.
func TestALongCodeIsTaken(t *testing.T) {
	long := strings.Repeat("a", codeMax-1) + "z"
	for _, harness := range bothHarnesses {
		t.Run(harness, func(t *testing.T) {
			tr := newTrial(t, harness, asks+`printf %s "$code" > "$ctl/code"; login`)
			wantCode(t, tr.serve(func(p peer) {
				p.awaited()
				p.send(`{"type":"code","code":" ` + long + `\n"}`)
				p.want(`"credential"`)
				_ = p.conn.Close(websocket.StatusNormalClosure, "")
			}), 0)
			if got := tr.left("code"); got != long {
				t.Errorf("the CLI got another code, of %d bytes", len(got))
			}
		})
	}
}

func TestAFrameThatIsTooBigEndsTheSignIn(t *testing.T) {
	tr := newTrial(t, harnessClaude, asks)
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		p.send(`{"type":"` + strings.Repeat("x", maxFrame-len(`{"type":""}`)+1) + `"}`)
		p.rest()
	}), 1)
	tr.wantLog("connection lost")
}

func TestALoginThatIsTooBigIsNotSent(t *testing.T) {
	tr := newTrial(t, harnessClaude, asks+`printf '{"claudeAiOauth":{"accessToken":"claude-access%070000d"}}' 7 > "$ctl/other"; login "$ctl/other"`)
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		p.sendCode()
		p.want("could not send the login")
		p.rest()
	}), 1)
}

// A connection that is dead without a word is noticed, and one where all is well lasts.
func TestThePing(t *testing.T) {
	tr := newTrial(t, harnessClaude, asks)
	tr.opts.ping, tr.opts.write = 50*time.Millisecond, 200*time.Millisecond
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		for end := time.Now().Add(10 * time.Second); len(processesOf(tr.opts.root)) > 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Error("nothing happened") // the service does not read, so it answers no ping
				return
			}
		}
	}), 1)
	tr.wantLog("connection lost")

	tr = newTrial(t, harnessClaude, asks)
	tr.opts.ping = 20 * time.Millisecond
	wantCode(t, tr.serve(func(p peer) {
		p.awaited()
		late := make(chan struct{})
		time.AfterFunc(500*time.Millisecond, func() { defer close(late); p.send(example(t, "cancel.json")) })
		p.rest()
		<-late
	}), 0)
}

// refuses answers each request with a status, and then with a socket, on which it cancels.
func refuses(t *testing.T, tr *trial, statuses ...int) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tr.dials++
		if tr.dials <= len(statuses) {
			w.Header().Set("Location", "/elsewhere")
			http.Error(w, testToken, statuses[tr.dials-1])
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		p := peer{tr, conn}
		p.send(example(t, "cancel.json"))
		p.rest()
	}))
	t.Cleanup(server.Close)
	tr.address = "ws" + strings.TrimPrefix(server.URL, "http") + "/marker-of-the-id"
	return server
}

func TestTheConnection(t *testing.T) {
	for name, c := range map[string]struct {
		statuses    []int
		code, dials int
	}{
		"refused":                {[]int{401}, 1, 1},
		"gone":                   {[]int{404}, 1, 1},
		"sent elsewhere":         {[]int{302}, 1, 1},
		"no socket":              {[]int{200}, 1, 1},
		"broken":                 {[]int{500}, 1, 1},
		"nobody behind the edge": {[]int{502, 503, 504}, 0, 4},
		"then refused":           {[]int{503, 401}, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			tr := newTrial(t, harnessClaude, asks)
			refuses(t, tr, c.statuses...)
			wantCode(t, tr.run(), c.code)
			if tr.dials != c.dials {
				t.Errorf("%d connections, not %d", tr.dials, c.dials)
			}
			if c.code != 0 && tr.left("home") != "" {
				t.Error("the CLI ran without a connection")
			}
			tr.wantNothingLeaked()
		})
	}

	t.Run("nobody there for a while", func(t *testing.T) {
		tr := newTrial(t, harnessClaude, asks)
		server := refuses(t, tr)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		_ = listener.Close()
		tr.address = "ws://" + address + "/marker-of-the-id"
		time.AfterFunc(300*time.Millisecond, func() {
			again, err := net.Listen("tcp", address)
			if err != nil {
				t.Error(err)
				return
			}
			go func() { _ = http.Serve(again, server.Config.Handler) }()
			t.Cleanup(func() { _ = again.Close() })
		})
		wantCode(t, tr.run(), 0)
		tr.wantNothingLeaked()
	})
	t.Run("nobody there", func(t *testing.T) {
		tr := newTrial(t, harnessClaude, asks)
		tr.address, tr.opts = "ws://127.0.0.1:1/marker-of-the-id", short(tr.opts)
		t.Setenv("HTTP_PROXY", "::marker-of-the-id::") // the error for it quotes it
		wantCode(t, tr.run(), 1)
		tr.wantNothingLeaked()
		tr.wantLog(`"result":"not connected"`)
	})
}
