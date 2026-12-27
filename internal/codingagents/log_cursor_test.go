package codingagents

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// The Chat tab's cursor (qits-5544) over an agent's file as it grows, is replaced and is imported
// again at the exit: only the last two start it again, and the caller always has the whole log.
func TestCursorFollowsATranscript(t *testing.T) {
	mount, day := t.TempDir(), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const session = "00000000-0000-4000-8000-000000000055"
	project := filepath.Join(mount, ".claude", "projects", escapeCwd(ContainerCwd))
	file := filepath.Join(project, session+".jsonl")
	line := func(text string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-01T00:00:01Z","message":{"content":"%s"}}`, text) + "\n"
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(content); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	svc := NewAgentTranscriptService(store, logs, NewAgentSessionStore(0), mount, nil)
	tail := NewAgentTranscriptTailService(svc, logs, 0)
	store.Put(commands.NewRunningCommand("c", apigen.CommandKindTerminal, "main", "a", "", "C", "", true, "CLAUDE", "epic.chat", "", day).
		WithSession(commands.AgentSessionRef{SessionID: session, RecordedAt: day}))

	var have []commands.CommandLogLine
	cursor := ""
	read := func(reset bool, lines int) {
		t.Helper()
		q := commands.LogQuery{Channel: apigen.LogChannelTranscript}
		full := logs.Read("c", q)
		q.Cursor = cursor
		page := logs.Read("c", q)
		if page.Reset != reset || len(page.Lines) != lines {
			t.Fatalf("reset %v with %d lines, want %v with %d", page.Reset, len(page.Lines), reset, lines)
		}
		if page.Reset {
			have = nil
		}
		have, cursor = append(have, page.Lines...), page.Cursor
		if !slices.EqualFunc(have, full.Lines, func(a, b commands.CommandLogLine) bool {
			return cmp.Compare(a.Sequence, b.Sequence) == 0 && a.Content == b.Content
		}) {
			t.Fatalf("the caller has %d lines of %d", len(have), len(full.Lines))
		}
	}

	write(file, line("a")+line("b"))
	tail.StartTail("c", apigen.AgentTypeClaude)
	tail.PollNow("c")
	read(true, 2)
	half := line("c")
	write(file, half[:20])
	tail.PollNow("c")
	read(false, 0) // a line that is not complete yet is not in the log
	write(file, half[20:]+line("d"))
	tail.PollNow("c")
	read(false, 2)

	// Replaced by a longer file: the same sequences are other lines now.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	tail.PollNow("c")
	read(false, 0)
	write(file, strings.Repeat(line("new"), 6))
	tail.PollNow("c")
	read(true, 6)

	// The exit imports the subagents too.
	write(filepath.Join(project, session, "subagents", "agent-s1.meta.json"), `{"agentType":"Explore","description":"scan","toolUseId":"t1"}`)
	write(filepath.Join(project, session, "subagents", "agent-s1.jsonl"), line("found"))
	tail.StopAndDrain("c")
	svc.OnCommandExit("c")
	read(true, 8)
	read(false, 0)
}
