package signinmode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// No test here signs in: the harnesses are scripts, the service is a server of the test, and every login, code and
// address is one of the examples of the contract.

const (
	contract  = "../../docs/sign-in-socket/"
	testToken = "marker-of-the-socket-token"
)

func example(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(contract + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(content))
}

func parsed(t *testing.T, text string) map[string]any {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal([]byte(text), &frame); err != nil {
		t.Fatalf("not a JSON object: %v", err)
	}
	return frame
}

func wantExample(t *testing.T, name, got string) {
	t.Helper()
	if want := parsed(t, example(t, name)); !reflect.DeepEqual(parsed(t, got), want) {
		t.Errorf("the frame is\n%s, not the one of %s", got, name)
	}
}

// lines collects a log that several goroutines write.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// trial is one sign-in with a fake CLI and a fake service.
type trial struct {
	t       *testing.T
	harness string
	dir     string // what the fake CLI reads and leaves
	opts    options
	log     lines
	address string // the service, else the one of serve
	dials   int
	token   string // what the service got
	frames  []string
	ctx     context.Context
	stop    context.CancelFunc
}

// newTrial: scenario is the fake CLI, in bash. It has $ctl, a directory of the test, $address, the sign-in URL, and login,
// which leaves the login of the example.
func newTrial(t *testing.T, harness, scenario string) *trial {
	t.Helper()
	tr := &trial{t: t, harness: harness, dir: t.TempDir(), opts: defaults}
	tr.opts.root = filepath.Join(tr.dir, "root")
	tr.opts.redial, tr.opts.write = 10*time.Millisecond, 2*time.Second
	tr.ctx, tr.stop = context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(tr.stop)

	credential := parsed(t, example(t, "credential-"+harness+".json"))["credential"].(map[string]any)
	file, where := map[string]any{"claudeAiOauth": credential, "mcpOAuth": map[string]any{}}, ".claude/.credentials.json"
	if harness == harnessAgy {
		where = ".gemini/antigravity-cli/antigravity-oauth-token"
		file = map[string]any{"auth_method": credential["authMethod"], "id_token_email": credential["idTokenEmail"],
			"token": map[string]any{"access_token": credential["accessToken"], "refresh_token": credential["refreshToken"],
				"token_type": "Bearer", "expiry": "2026-12-31T00:00:00Z"}}
	}
	login, _ := json.Marshal(file)
	for name, content := range map[string]string{
		"login":   string(login),
		"address": signInAddress(t),
		"bin/" + harness: `#!/bin/bash
ctl='` + tr.dir + `'
address=$(cat "$ctl/address")
login() { mkdir -p "$(dirname "$HOME/` + where + `")"; cat "${1:-$ctl/login}" > "$HOME/` + where + `"; }
file="$HOME/` + where + `"
printf %s "$HOME" > "$ctl/home"
stat -c %a "$HOME" "$HOME/tmp" "$HOME/.claude" > "$ctl/modes"
printf '%s\n' "$PWD" "$@" > "$ctl/args"
cat /proc/self/environ > "$ctl/variables"
` + scenario + "\n",
	} {
		path := filepath.Join(tr.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(tr.opts.root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(tr.dir, "bin")+":"+os.Getenv("PATH"))
	return tr
}

func signInAddress(t *testing.T) string {
	return parsed(t, example(t, "progress-awaiting-code.json"))["url"].(string)
}

func theCode(t *testing.T) string { return parsed(t, example(t, "code.json"))["code"].(string) }

// asks is a CLI that prints the address and takes a line; then comes what is given.
const asks = `echo "If the browser didn't open, visit: $address"; printf 'Paste code here if prompted > '; read -r code; `

// peer is the service's side of the socket.
type peer struct {
	tr   *trial
	conn *websocket.Conn
}

// next is the next frame, "" when the connection is over.
func (p peer) next() string {
	_, data, err := p.conn.Read(p.tr.ctx)
	if err != nil {
		return ""
	}
	p.tr.frames = append(p.tr.frames, string(data))
	return string(data)
}

func (p peer) want(state string) string {
	p.tr.t.Helper()
	frame := p.next()
	if !strings.Contains(frame, state) {
		p.tr.t.Errorf("the frame is %q, not one with %s", frame, state)
	}
	return frame
}

func (p peer) send(text string) {
	if err := p.conn.Write(p.tr.ctx, websocket.MessageText, []byte(text)); err != nil {
		p.tr.t.Errorf("could not send: %v", err)
	}
}

func (p peer) sendCode() { p.send(example(p.tr.t, "code.json")) }

// awaited goes to where the code is awaited.
func (p peer) awaited() {
	p.want("STARTING")
	p.want("AWAITING_CODE")
}

func (p peer) rest() {
	for p.next() != "" {
	}
}

// serve signs in against service, answers the exit code, and holds the trial to what is true of each: nothing is left,
// and nothing leaked.
func (tr *trial) serve(service func(peer)) int {
	tr.t.Helper()
	served := make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { served <- struct{}{} }()
		tr.dials++
		tr.token = r.Header.Get("Authorization")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			tr.t.Errorf("no socket: %v", err)
			return
		}
		conn.SetReadLimit(maxFrame)
		defer func() { _ = conn.CloseNow() }()
		service(peer{tr, conn})
	}))
	defer server.Close()
	tr.address = "ws" + strings.TrimPrefix(server.URL, "http") + "/workspaces/sign-in/marker-of-the-id"
	code := tr.run()
	<-served
	tr.wantNothingLeaked()
	if tr.dials != 1 {
		tr.t.Errorf("%d connections", tr.dials)
	}
	return code
}

func (tr *trial) run() int {
	tr.t.Helper()
	cfg := Config{harness: tr.harness, address: tr.address, token: testToken}
	code := run(tr.ctx, cfg, daemonlog.New(&tr.log, nil), tr.opts)
	tr.wantNothingLeft()
	return code
}

func (tr *trial) left(name string) string {
	content, _ := os.ReadFile(filepath.Join(tr.dir, name))
	return string(content)
}

func (tr *trial) wantNothingLeft() {
	tr.t.Helper()
	if entries, err := os.ReadDir(tr.opts.root); err != nil || len(entries) != 0 {
		tr.t.Errorf("%d homes are left (%v)", len(entries), err)
	}
	for _, pid := range processesOf(tr.opts.root) {
		tr.t.Errorf("process %s is left", pid)
	}
}

// processesOf are the processes that have dir in their environment.
func processesOf(dir string) []string {
	var found []string
	environs, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, path := range environs {
		if content, err := os.ReadFile(path); err == nil && bytes.Contains(content, []byte("HOME="+dir)) {
			found = append(found, filepath.Base(filepath.Dir(path)))
		}
	}
	return found
}

// markers are pieces of all that must not get out, by what they are of.
func markers(t *testing.T) map[string]string {
	found := map[string]string{"socket token": testToken, "id": "marker-of-the-id", "address": "https://",
		"challenge": "code-challenge", "client": "example-client", "state": "sign-in-state", "code": "authorization-code"}
	for _, harness := range []string{harnessClaude, harnessAgy} {
		found[harness+" access"], found[harness+" refresh"] = harness+"-access", harness+"-refresh"
	}
	return found
}

// wantNothingLeaked: the log holds none of them, and a frame only what it is for.
func (tr *trial) wantNothingLeaked() {
	tr.t.Helper()
	for of, marker := range markers(tr.t) {
		if strings.Contains(tr.log.String(), marker) {
			tr.t.Errorf("the %s is in the log", of)
		}
		for _, text := range tr.frames {
			frame := parsed(tr.t, text)
			if frame["type"] == "credential" {
				delete(frame, "credential")
			}
			if frame["state"] == "AWAITING_CODE" {
				delete(frame, "url")
			}
			if strings.Contains(fmt.Sprint(frame), marker) {
				tr.t.Errorf("the %s is in the frame %v", of, frame)
			}
		}
	}
}

func (tr *trial) wantLog(text string) {
	tr.t.Helper()
	if !strings.Contains(tr.log.String(), text) {
		tr.t.Errorf("no %q in the log\n%s", text, tr.log.String())
	}
}

func wantCode(t *testing.T, got, want int) {
	t.Helper()
	if got != want {
		t.Errorf("exit code %d, not %d", got, want)
	}
}
