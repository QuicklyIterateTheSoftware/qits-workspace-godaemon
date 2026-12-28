//go:build linux

package commands

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// viewerTerminal serves one running terminal and returns a way to attach to it.
func viewerTerminal(t *testing.T, script string) (*CommandRegistry, *CommandSockets, func() *websocket.Conn) {
	t.Helper()
	reg := NewCommandRegistry(t.TempDir(), 300*time.Millisecond)
	if _, err := reg.Start(CommandSpec{ID: "t", Script: script}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.TerminateAll)
	sockets := NewCommandSockets(reg, nil)
	srv := httptest.NewServer(sockets)
	t.Cleanup(srv.Close)
	return reg, sockets, func() *websocket.Conn {
		conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/terminal/commands/t", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
}

func send(t *testing.T, conn *websocket.Conn, frame string) {
	t.Helper()
	if err := conn.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
		t.Fatal(err)
	}
}

func awaitSize(t *testing.T, reg *CommandRegistry, cols, rows int) {
	t.Helper()
	size := ""
	for range 250 {
		ws, err := reg.Session("t").pty.(*LinuxPty).Winsize()
		if err != nil {
			t.Fatal(err)
		}
		if size = fmt.Sprintf("%dx%d", ws.Col, ws.Row); size == fmt.Sprintf("%dx%d", cols, rows) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the terminal is %s, want %dx%d", size, cols, rows)
}

func TestTerminalHasTheSizeOfTheViewerInUse(t *testing.T) {
	reg, sockets, attach := viewerTerminal(t, "exec sleep 60")
	big, small, silent := attach(), attach(), attach()

	send(t, big, `{"type":"resize","cols":150,"rows":50}`)
	awaitSize(t, reg, 150, 50)
	send(t, small, `{"type":"resize","cols":70,"rows":20}`)
	awaitSize(t, reg, 70, 20)

	send(t, big, `{"type":"data","data":"x"}`) // typing takes the terminal back
	awaitSize(t, reg, 150, 50)

	// Neither a focus report nor a viewer that told no size takes it.
	send(t, small, `{"type":"data","data":"\u001b[I"}`)
	send(t, silent, `{"type":"data","data":"y"}`)
	time.Sleep(100 * time.Millisecond)
	awaitSize(t, reg, 150, 50)

	big.Close(websocket.StatusNormalClosure, "") // the viewer that is left gets its size back
	awaitSize(t, reg, 70, 20)
	small.Close(websocket.StatusNormalClosure, "")
	waitUntil(t, func() bool {
		sockets.mu.Lock()
		defer sockets.mu.Unlock()
		return len(sockets.attached["t"]) == 1
	}, 5*time.Second)
	awaitSize(t, reg, 70, 20) // nobody told another size, so it stays
	if !reg.IsRunning("t") {
		t.Fatal("a detach ended the terminal")
	}
}

func TestATerminalComesBeforeABrowser(t *testing.T) {
	reg, _, attach := viewerTerminal(t, "exec sleep 60")
	browser, cli, other := attach(), attach(), attach()

	send(t, browser, `{"type":"resize","cols":150,"rows":50}`)
	awaitSize(t, reg, 150, 50)
	send(t, cli, `{"type":"resize","cols":90,"rows":30,"viewer":"terminal"}`)
	awaitSize(t, reg, 90, 30)

	// Neither a new size of the browser nor typing there takes it.
	send(t, browser, `{"type":"resize","cols":140,"rows":45}`)
	send(t, browser, `{"type":"data","data":"x"}`)
	time.Sleep(100 * time.Millisecond)
	awaitSize(t, reg, 90, 30)

	// Of two terminals the one used last has it.
	send(t, other, `{"type":"resize","cols":60,"rows":25,"viewer":"terminal"}`)
	awaitSize(t, reg, 60, 25)
	send(t, cli, `{"type":"data","data":"x"}`)
	awaitSize(t, reg, 90, 30)

	// The browser gets it once no terminal is left.
	cli.Close(websocket.StatusNormalClosure, "")
	awaitSize(t, reg, 60, 25)
	other.Close(websocket.StatusNormalClosure, "")
	awaitSize(t, reg, 140, 45)
}

func TestDetachAndAttachAgainReplaysTheScreen(t *testing.T) {
	_, _, attach := viewerTerminal(t, "echo before; read x; echo got-$x; exec sleep 60")
	first := attach()
	awaitWSContains(t, t.Context(), first, "before")
	first.CloseNow()

	second := attach()
	send(t, second, `{"type":"data","data":"it\r"}`)
	awaitWSContains(t, t.Context(), second, "got-it")
	third := attach()
	awaitWSContains(t, t.Context(), third, "got-it")
}

func TestTerminalFramesAreWholeCharacters(t *testing.T) {
	// The box character's bytes come apart, and one byte that is no UTF-8 at all.
	_, _, attach := viewerTerminal(t, `printf 'go '; read x; printf '\342\224'; sleep 0.3; printf '\200 \377 end'; exec sleep 60`)
	conn := attach()
	awaitWSContains(t, t.Context(), conn, "go ")
	send(t, conn, `{"type":"data","data":"\r"}`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := ""
	for !strings.Contains(got, "end") {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("%v after %q", err, got)
		}
		if !utf8.Valid(data) {
			t.Fatalf("a frame is not valid UTF-8: %q", data)
		}
		got += string(data)
	}
	if !strings.Contains(got, "─ \uFFFD end") {
		t.Fatalf("got %q", got)
	}
}

func TestAHeldInputLineKeepsKeystrokesAndOtherTurnsOut(t *testing.T) {
	reg, _, attach := viewerTerminal(t, "exec cat")
	conn := attach()
	end, ok := reg.HoldInputLine("t")
	if !ok {
		t.Fatal("the line is taken")
	}
	typed := make(chan struct{})
	go func() {
		reg.PersonInput("t", []byte("person\r"))
		close(typed)
	}()
	time.Sleep(50 * time.Millisecond)
	reg.Input("t", []byte("turn-"))
	reg.Input("t", []byte("text\r"))
	select {
	case <-typed:
		t.Fatal("the person's keystrokes did not wait")
	default:
	}
	if _, ok := reg.HoldInputLine("t"); ok {
		t.Fatal("two turns hold the line")
	}
	if _, ok := reg.BeginTyping("t"); ok {
		t.Fatal("two turns type")
	}
	if reg.PersonKeys("t") != 0 {
		t.Fatal("server input or waiting keystrokes were counted")
	}
	end()
	<-typed
	if got := awaitWSContains(t, t.Context(), conn, "person"); !strings.Contains(got, "turn-text") {
		t.Fatalf("the person's keystrokes came before the turn: %q", got)
	}
	reg.PersonInput("t", []byte("\x1b[I")) // a focus report is no key
	if got := reg.PersonKeys("t"); got != 1 {
		t.Fatalf("%d inputs", got)
	}
	end, ok = reg.BeginTyping("t")
	if !ok {
		t.Fatal("the line was not given back")
	}
	end()

	if _, ok := reg.HoldInputLine("gone"); ok || reg.PersonKeys("gone") != 0 {
		t.Fatal("a terminal that does not run")
	}
	if end, ok := reg.BeginTyping("gone"); !ok {
		t.Fatal("typing itself reports a terminal that does not run")
	} else {
		end()
	}
}

func TestWaitingForTheInputLine(t *testing.T) {
	reg, _, _ := viewerTerminal(t, "exec cat")
	end, _ := reg.BeginTyping("t")
	if _, claimed := reg.WaitTyping("t", 10*time.Millisecond); claimed != GuardedInputLineBusy {
		t.Fatal(claimed)
	}
	wait := func() chan GuardedInput {
		got := make(chan GuardedInput, 1)
		go func() {
			end, claimed := reg.WaitTyping("t", time.Minute)
			if claimed == GuardedInputWritten {
				end()
			}
			got <- claimed
		}()
		time.Sleep(20 * time.Millisecond)
		return got
	}
	waiter := wait()
	end()
	if claimed := <-waiter; claimed != GuardedInputWritten {
		t.Fatal(claimed)
	}

	// The terminal ends while its line is taken: whoever waits returns.
	end, ok := reg.BeginTyping("t")
	if !ok {
		t.Fatal("the line was not given back")
	}
	waiter = wait()
	reg.Terminate("t")
	select {
	case claimed := <-waiter:
		if claimed != GuardedInputNotRunning {
			t.Fatal(claimed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waits for a terminal that ended")
	}
	end()
	if _, claimed := reg.WaitTyping("t", time.Minute); claimed != GuardedInputNotRunning {
		t.Fatal(claimed)
	}
}

func TestHoldTypingSerializesTurnsAndPersonInput(t *testing.T) {
	reg, _, attach := viewerTerminal(t, "exec cat")
	conn := attach()

	// Missing terminal returns GuardedInputNotRunning for both immediate and waiting calls.
	if _, _, claimed := reg.HoldTyping("gone", 0); claimed != GuardedInputNotRunning {
		t.Fatalf("missing immediate: %v", claimed)
	}
	if _, _, claimed := reg.HoldTyping("gone", time.Second); claimed != GuardedInputNotRunning {
		t.Fatalf("missing waiting: %v", claimed)
	}

	// Immediate claim holds both typing and personLock.
	releasePerson, endTyping, claimed := reg.HoldTyping("t", 0)
	if claimed != GuardedInputWritten {
		t.Fatalf("immediate claim: %v", claimed)
	}
	if _, _, got := reg.HoldTyping("t", 0); got != GuardedInputHeldForDraft {
		t.Fatalf("second immediate claim: %v", got)
	}
	if _, _, got := reg.HoldTyping("t", 15*time.Millisecond); got != GuardedInputLineBusy {
		t.Fatalf("timed-out waiting claim: %v", got)
	}
	personDone := make(chan struct{})
	go func() {
		reg.PersonInput("t", []byte("person\r"))
		close(personDone)
	}()
	time.Sleep(40 * time.Millisecond)
	select {
	case <-personDone:
		t.Fatal("person input did not wait for releasePerson")
	default:
	}

	// Releasing personLock lets the person type while typing stays claimed for other turns.
	reg.Input("t", []byte("server\r"))
	releasePerson()
	releasePerson() // idempotent
	select {
	case <-personDone:
	case <-time.After(5 * time.Second):
		t.Fatal("person input still blocked after releasePerson")
	}
	if got := awaitWSContains(t, t.Context(), conn, "person"); !strings.Contains(got, "server") {
		t.Fatalf("person input came before server turn: %q", got)
	}
	if _, _, got := reg.HoldTyping("t", 0); got != GuardedInputHeldForDraft {
		t.Fatalf("typing released too early: %v", got)
	}

	// A waiting caller acquires both locks once endTyping runs; endTyping alone also releases personLock.
	waiterGot := make(chan GuardedInput, 1)
	waiterRelease := make(chan struct{})
	go func() {
		_, end, got := reg.HoldTyping("t", time.Minute)
		waiterGot <- got
		if got == GuardedInputWritten {
			<-waiterRelease
			end()
			end() // idempotent
		}
	}()
	time.Sleep(20 * time.Millisecond)
	endTyping()
	endTyping() // idempotent
	if got := <-waiterGot; got != GuardedInputWritten {
		t.Fatalf("waiting claim: %v", got)
	}
	// While waiter holds both locks, PersonInput waits.
	personDone2 := make(chan struct{})
	go func() {
		reg.PersonInput("t", []byte("after\r"))
		close(personDone2)
	}()
	time.Sleep(40 * time.Millisecond)
	select {
	case <-personDone2:
		t.Fatal("person input did not wait for waiting HoldTyping")
	default:
	}
	close(waiterRelease)
	select {
	case <-personDone2:
	case <-time.After(5 * time.Second):
		t.Fatal("endTyping did not release personLock")
	}

	// When the terminal ends while another caller waits, HoldTyping returns GuardedInputNotRunning.
	_, end, claimed := reg.HoldTyping("t", 0)
	if claimed != GuardedInputWritten {
		t.Fatalf("re-claim: %v", claimed)
	}
	endedGot := make(chan GuardedInput, 1)
	go func() {
		_, endW, got := reg.HoldTyping("t", time.Minute)
		if got == GuardedInputWritten {
			endW()
		}
		endedGot <- got
	}()
	time.Sleep(20 * time.Millisecond)
	reg.Terminate("t")
	select {
	case got := <-endedGot:
		if got != GuardedInputNotRunning {
			t.Fatalf("ended while waiting: %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waits for an ended terminal")
	}
	end()
	if _, _, got := reg.HoldTyping("t", 0); got != GuardedInputNotRunning {
		t.Fatalf("after end: %v", got)
	}
}
