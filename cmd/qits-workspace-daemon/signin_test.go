package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"log/slog"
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

	"qits.wohlben.eu/qits-workspace-godaemon/internal/signinmode"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/startup"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

// asDaemon in the environment makes this test binary the daemon, for what only a process of its own shows: signals, exit
// codes and stdout.
const asDaemon = "QITS_TEST_AS_DAEMON"

// The CLI waits for a code that never comes. It leaves the name of its home, and a child that ignores signals.
const waitingCLI = `#!/bin/bash
echo "$HOME" > '%dir%/home'
(trap '' HUP TERM INT QUIT; setsid sleep 60 &)
echo "visit: https://claude.example/authorize?state=marker-of-the-state"
read -r code
`

// signInDaemon runs the daemon in its sign-in mode until the service sees AWAITING_CODE, then calls end. It answers what the
// daemon wrote, the last frame, and the exit code.
func signInDaemon(t *testing.T, variables map[string]string, end func(*exec.Cmd, *websocket.Conn, io.Closer)) (string, string, int) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(strings.ReplaceAll(waitingCLI, "%dir%", dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	conns := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := websocket.Accept(w, r, nil); err == nil {
			conns <- conn
			<-ctx.Done()
		}
	}))
	defer server.Close()
	defer cancel()

	cmd := exec.Command(os.Args[0])
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "QITS_") && !strings.HasPrefix(entry, "PATH=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, asDaemon+"=1", "PATH="+dir+":"+os.Getenv("PATH"), envMode+"="+modeSignIn,
		workspacemode.EnvClaudeMount+"="+testHome,
		signinmode.EnvHarness+"=claude", signinmode.EnvToken+"=marker-of-the-token",
		signinmode.EnvURL+"=ws"+strings.TrimPrefix(server.URL, "http")+"/marker-of-the-id")
	for name, value := range variables {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	out := make(chan string, 1)
	first := make(chan struct{})
	go func() {
		reader := bufio.NewReader(r)
		line, _ := reader.ReadString('\n')
		close(first)
		rest, _ := io.ReadAll(reader)
		out <- line + string(rest)
	}()
	<-first
	last := ""
	if end != nil {
		select {
		case conn := <-conns:
			for !strings.Contains(last, "AWAITING_CODE") {
				_, data, err := conn.Read(ctx)
				if err != nil {
					t.Fatalf("no AWAITING_CODE: %v", err)
				}
				last = string(data)
			}
			end(cmd, conn, r)
			for {
				_, data, err := conn.Read(ctx)
				if err != nil {
					break
				}
				last = string(data)
			}
		case <-ctx.Done():
			t.Fatal("the daemon did not connect")
		}
	}
	_ = cmd.Wait()
	if home, err := os.ReadFile(filepath.Join(dir, "home")); err == nil {
		at := strings.TrimSpace(string(home))
		if filepath.Dir(at) != "/tmp" {
			t.Errorf("the home was %q", at)
		}
		if _, err := os.Stat(at); !os.IsNotExist(err) {
			t.Errorf("the home is still there (%v)", err)
		}
		environs, _ := filepath.Glob("/proc/[0-9]*/environ")
		for _, path := range environs {
			if content, err := os.ReadFile(path); err == nil && strings.Contains(string(content), "HOME="+at) {
				t.Errorf("%s is left", path)
			}
		}
	} else if end != nil {
		t.Error("the CLI did not run")
	}
	text := <-out
	if strings.Contains(text, "marker-") || (!strings.Contains(last, "AWAITING_CODE") && strings.Contains(last, "marker-")) {
		t.Errorf("it leaks\n%s\n%s", text, last)
	}
	return text, last, cmd.ProcessState.ExitCode()
}

func TestTheSignInModeClearsUpAfterASignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			text, last, code := signInDaemon(t, nil, func(cmd *exec.Cmd, _ *websocket.Conn, _ io.Closer) { _ = cmd.Process.Signal(sig) })
			if code != 1 || last != `{"type":"failed","detail":"the daemon was stopped before the sign-in ended"}` {
				t.Errorf("exit code %d, last frame %s\n%s", code, last, text)
			}
		})
	}
	t.Run("a closed stdout", func(t *testing.T) {
		_, _, code := signInDaemon(t, nil, func(_ *exec.Cmd, conn *websocket.Conn, stdout io.Closer) {
			_ = stdout.Close()
			_ = conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"code","code":"a\nb"}`)) // a line for the log
			_ = conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"cancel"}`))
		})
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	})
}

// Nothing of a workspace: no runtime, and the credential volume stays as it is.
func TestTheSignInModeIsNoWorkspace(t *testing.T) {
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	text, _, code := signInDaemon(t, map[string]string{
		"HOME": mount, "TMPDIR": mount, "CLAUDE_CONFIG_DIR": mount, "QITS_WORKSPACE_CLAUDE_MOUNT": mount,
		envWorkspaceURL: "ws://127.0.0.1:1/x", startup.Variable: "begin=1",
	}, func(_ *exec.Cmd, conn *websocket.Conn, _ io.Closer) {
		_ = conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"cancel"}`))
	})
	if code != 0 {
		t.Errorf("exit code %d", code)
	}
	var messages []string
	for line := range strings.Lines(text) {
		_, message, _ := strings.Cut(line, `"msg":"`)
		message, _, _ = strings.Cut(message, `"`)
		messages = append(messages, message)
	}
	if want := []string{"starting unified agent daemon", "the sign-in waits for its code", "the sign-in ended"}; !slices.Equal(messages, want) {
		t.Errorf("the log is\n%s", text)
	}
	if entries, err := os.ReadDir(mount); err != nil || len(entries) != 1 {
		t.Errorf("the volume has %d entries (%v)", len(entries), err)
	}
}

func TestTheSignInModeWithAWrongVariable(t *testing.T) {
	text, _, code := signInDaemon(t, map[string]string{signinmode.EnvHarness: "marker-of-a-harness",
		signinmode.EnvURL: "https://marker-of-the-id.example/"}, nil)
	if code != 2 || !strings.Contains(text, signinmode.EnvHarness+" "+signinmode.EnvURL+"]") {
		t.Errorf("exit code %d\n%s", code, text)
	}
}

// In this process, as the receiver is seen from here only. The first line would be exported already.
func TestTheSignInModeExportsNothing(t *testing.T) {
	r := receiver.New(t, nil)
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	stdout, logger, writer := os.Stdout, slog.Default(), log.Writer()
	os.Stdout = out
	defer func() {
		os.Stdout = stdout
		slog.SetDefault(logger)
		log.SetOutput(writer)
		out.Close()
	}()
	t.Setenv(envMode, modeSignIn)
	t.Setenv(telemetry.Switch, "true")
	t.Setenv(signinmode.EnvHarness, "")
	t.Setenv(signinmode.EnvURL, "")
	t.Setenv(signinmode.EnvToken, "marker-of-the-token")
	if code := run(t.Context(), os.Getenv, nil); code != 2 {
		t.Errorf("exit code %d", code)
	}
	if _, ok := os.LookupEnv(signinmode.EnvToken); ok {
		t.Error("the token is still in the environment")
	}
	if n := r.Requests(); n != 0 {
		t.Errorf("%d requests of telemetry", n)
	}
}
