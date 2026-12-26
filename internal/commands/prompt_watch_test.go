package commands

import (
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

type promptWatch struct{ blocked, dialog atomic.Bool }

func (w *promptWatch) UnlessDialog(_ string, write func()) bool { write(); return true }
func (w *promptWatch) Interrupted(string)                       {}
func (w *promptWatch) FreePrompt(string)                        { w.blocked.Store(false) }
func (w *promptWatch) DialogOpen(string) bool                   { return w.dialog.Load() }
func (w *promptWatch) PromptBlock(string) string {
	if w.blocked.Load() {
		return "DRAFT"
	}
	return ""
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
	send(t, conn, `{"type":"watchPrompt"}`)
	send(t, conn, `{"type":"watchPrompt"}`) // counts once
	for _, blocked := range []string{"", "DRAFT", ""} {
		if got, want := next(conn, websocket.MessageBinary), `{"blocked":"`+blocked+`","dialog":false,"type":"prompt"}`; got != want {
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
	if got, want := next(conn, websocket.MessageBinary), `{"blocked":"DRAFT","dialog":true,"type":"prompt"}`; got != want {
		t.Fatalf("%s, want %s", got, want)
	}
	// A viewer that did not ask gets text only.
	other := attach()
	send(t, other, `{"type":"data","data":"x\r"}`)
	if kind, _, err := other.Read(t.Context()); err != nil || kind != websocket.MessageText {
		t.Error(kind, err)
	}
}
