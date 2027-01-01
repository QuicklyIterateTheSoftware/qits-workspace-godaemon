package commands

import (
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

type promptWatch struct {
	blocked, dialog, starting atomic.Bool
	held                      atomic.Pointer[bool] // nil where nobody can
	answers                   atomic.Int32
	beforeCalls               atomic.Int32
	onBefore                  func(commandID string)
}

func (w *promptWatch) UnlessDialog(_ string, write func()) bool { write(); return true }
func (w *promptWatch) Interrupted(string)                       {}
func (w *promptWatch) Answered(string)                          { w.answers.Add(1) }
func (w *promptWatch) FreePrompt(string)                        { w.blocked.Store(false) }
func (w *promptWatch) BeforePersonInput(id string) {
	w.beforeCalls.Add(1)
	if w.onBefore != nil {
		w.onBefore(id)
	}
}
func (w *promptWatch) BlockNotifications(_ string, block bool) { w.held.Store(&block) }
func (w *promptWatch) NotificationsBlocked(string) (blocked, ok bool) {
	if held := w.held.Load(); held != nil {
		return *held, true
	}
	return false, false
}
func (w *promptWatch) DialogOpen(string) bool { return w.dialog.Load() }
func (w *promptWatch) Starting(string) bool   { return w.starting.Load() }
func (w *promptWatch) PromptBlock(string) string {
	if w.blocked.Load() {
		return "DRAFT"
	}
	return ""
}

func TestBeforePersonInputSkipsTerminalReportsAndPrecedesWrite(t *testing.T) {
	reg, _, _ := viewerTerminal(t, "stty raw -echo; echo ready; exec cat")
	watch := &promptWatch{}
	reg.SetWatch(watch)

	for _, report := range []string{"\x1b[I", "\x1b[O", "\x1b[<0;10;5M", "\x1b[1;1R"} {
		reg.PersonInput("t", []byte(report))
	}
	if got := watch.beforeCalls.Load(); got != 0 {
		t.Fatalf("terminal reports triggered BeforePersonInput %d times", got)
	}

	var observedDraftBeforeWrite bool
	reg.MarkDraft("t", true)
	watch.onBefore = func(id string) {
		reg.Input(id, []byte("PRE:"))
		reg.MarkDraft(id, false)
		observedDraftBeforeWrite = reg.HasDraft(id)
	}
	reg.PersonInput("t", []byte("hi\r"))
	if got := watch.beforeCalls.Load(); got != 1 {
		t.Fatalf("BeforePersonInput called %d times, want 1", got)
	}
	if observedDraftBeforeWrite || reg.HasDraft("t") {
		t.Fatalf("draft state: before=%v after=%v", observedDraftBeforeWrite, reg.HasDraft("t"))
	}
}

func TestAnAnswerIsAnEnterOrADigit(t *testing.T) {
	reg, _, _ := viewerTerminal(t, "echo ready; exec cat")
	watch := &promptWatch{}
	reg.SetWatch(watch)
	for input, want := range map[string]int32{"\r": 1, "\x1b[13u": 1, "1": 1, "0": 0, "x": 0, "12": 0, "\x1b": 0, "\x1b[B": 0, "\x1b[I": 0} {
		watch.answers.Store(0)
		reg.PersonInput("t", []byte(input))
		if got := watch.answers.Load(); got != want {
			t.Errorf("%q: %d answers", input, got)
		}
	}
}

func TestAViewerHearsWhatBlocksThePrompt(t *testing.T) {
	reg, _, attach := viewerTerminal(t, "echo ready; exec cat")
	watch := &promptWatch{}
	reg.SetWatch(watch)
	next := func(conn *websocket.Conn, kind websocket.MessageType) string {
		t.Helper()
		for {
			got, raw, err := conn.Read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if got == kind {
				return string(raw)
			}
		}
	}
	conn := attach()
	watch.starting.Store(true)
	send(t, conn, `{"type":"watchPrompt"}`)
	send(t, conn, `{"type":"watchPrompt"}`) // counts once
	if got, want := next(conn, websocket.MessageBinary), `{"blocked":"","dialog":false,"starting":true,"type":"prompt"}`; got != want {
		t.Fatalf("%s, want %s", got, want)
	}
	watch.starting.Store(false)
	for _, blocked := range []string{"", "DRAFT", ""} {
		if got, want := next(conn, websocket.MessageBinary), `{"blocked":"`+blocked+`","dialog":false,"starting":false,"type":"prompt"}`; got != want {
			t.Fatalf("%s, want %s", got, want)
		}
		if blocked == "" {
			watch.blocked.Store(true)
		} else {
			send(t, conn, `{"type":"freePrompt"}`)
		}
	}
	next(conn, websocket.MessageBinary) // blocked again
	watch.dialog.Store(true)
	if got, want := next(conn, websocket.MessageBinary), `{"blocked":"DRAFT","dialog":true,"starting":false,"type":"prompt"}`; got != want {
		t.Fatalf("%s, want %s", got, want)
	}
	send(t, conn, `{"type":"blockNotifications"}`) // does not say what
	for _, block := range []string{"true", "false"} {
		send(t, conn, `{"type":"blockNotifications","block":`+block+`}`)
		if got, want := next(conn, websocket.MessageBinary), `{"blocked":"DRAFT","dialog":true,"notificationsBlocked":`+block+`,"starting":false,"type":"prompt"}`; got != want {
			t.Fatalf("%s, want %s", got, want)
		}
	}
	// A viewer that did not ask gets text only.
	other := attach()
	send(t, other, `{"type":"data","data":"x\r"}`)
	if kind, _, err := other.Read(t.Context()); err != nil || kind != websocket.MessageText {
		t.Error(kind, err)
	}
}
