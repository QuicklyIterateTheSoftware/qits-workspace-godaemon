package workspacemode

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// What the Chat tab does (qits-5544): it reads the transcript, then asks for what is new only.
func TestCommandLogAnswersOnlyWhatIsNew(t *testing.T) {
	api, _, store, _, _, _, _ := covAPISetup(t, false)
	store.Put(commands.NewRunningCommand("c", apigen.CommandKindTerminal, "main", "a", "", "C", "", true, "CLAUDE", "epic.chat", "", time.Now().UTC()))
	add := func(sequence int64, content string) {
		store.Log("c").Append(commands.CommandLogLine{Sequence: sequence, Channel: apigen.LogChannelTranscript, Content: content, Timestamp: time.Now().UTC()})
	}
	type answer struct {
		Lines []struct {
			Content string `json:"content"`
		} `json:"lines"`
		Cursor *string `json:"cursor"`
		Reset  *bool   `json:"reset"`
	}
	size := 0
	get := func(query string) (answer, string) {
		t.Helper()
		r := covAPIDo(api, http.MethodGet, "/commands/c/log?channel=TRANSCRIPT"+query, nil)
		size = r.Body.Len()
		var a answer
		if err := json.Unmarshal(r.Body.Bytes(), &a); r.Code != http.StatusOK || err != nil {
			t.Fatalf("%q: %d %v %s", query, r.Code, err, r.Body)
		}
		if a.Lines == nil || a.Cursor == nil || a.Reset == nil {
			t.Fatalf("%q lacks lines, cursor or reset: %.200s", query, r.Body)
		}
		contents := make([]string, len(a.Lines))
		for i, line := range a.Lines {
			contents[i] = line.Content
		}
		return a, strings.Join(contents, " ")
	}
	after := func(a answer) string { return "&cursor=" + url.QueryEscape(*a.Cursor) }

	add(1<<40, strings.Repeat("x", 1<<20))
	add(1<<40+1, "b")
	first, all := get("")
	if !*first.Reset || !strings.HasSuffix(all, " b") {
		t.Fatalf("the first call: reset %v, %d lines", *first.Reset, len(first.Lines))
	}
	unchanged, _ := get(after(first))
	if *unchanged.Reset || len(unchanged.Lines) != 0 || size > 200 {
		t.Fatalf("an unchanged log answers %d bytes, reset %v", size, *unchanged.Reset)
	}
	add(1<<40+2, "c")
	if next, got := get(after(unchanged)); *next.Reset || got != "c" {
		t.Fatalf("reset %v, lines %q", *next.Reset, got)
	}
	// A blank cursor is none, as a blank channel is; one of another daemon or a later format is
	// well formed and gets everything.
	for _, query := range []string{"", "&cursor=", "&cursor=+", "&cursor=elsewhere.7"} {
		if a, _ := get(query); !*a.Reset || len(a.Lines) != 3 {
			t.Fatalf("%q: reset %v, %d lines", query, *a.Reset, len(a.Lines))
		}
	}
	for _, bad := range []string{"a b", "a/b", "ä", strings.Repeat("a", 101)} {
		r := covAPIDo(api, http.MethodGet, "/commands/c/log?channel=TRANSCRIPT&cursor="+url.QueryEscape(bad), nil)
		if r.Code != http.StatusBadRequest {
			t.Errorf("cursor %q: %d", bad, r.Code)
		}
	}
}

// A parameter this daemon does not know is ignored. So a daemon from before the cursor answers a
// caller that sends one in full, without cursor and reset.
func TestCommandLogIgnoresAnUnknownParameter(t *testing.T) {
	api, _, store, _, _, _, _ := covAPISetup(t, false)
	store.Put(commands.NewRunningCommand("c", apigen.CommandKindTerminal, "main", "a", "", "C", "", true, "CLAUDE", "epic.chat", "", time.Now().UTC()))
	store.Log("c").Append(commands.CommandLogLine{Sequence: 1 << 40, Channel: apigen.LogChannelTranscript, Content: "a", Timestamp: time.Now().UTC()})
	r := covAPIDo(api, http.MethodGet, "/commands/c/log?channel=TRANSCRIPT&later=x.TRANSCRIPT..1", nil)
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"content":"a"`) {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
}
