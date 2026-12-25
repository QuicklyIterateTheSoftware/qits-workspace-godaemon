package commands

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func TestLogBufferRingEvictionAndOffset(t *testing.T) {
	buf := NewLogBuffer(16)
	s0 := buf.Append([]byte("01234567")) // 8
	s1 := buf.Append([]byte("89abcdef")) // 16
	s2 := buf.Append([]byte("ghij"))     // 20 -> evicts s0 (8), size=12

	if s0 != 0 || s1 != 1 || s2 != 2 {
		t.Fatalf("unexpected seqs: %d, %d, %d", s0, s1, s2)
	}
	if buf.DroppedBytes() != 8 {
		t.Fatalf("droppedBytes = %d, want 8", buf.DroppedBytes())
	}
	if got := string(buf.Bytes()); got != "89abcdefghij" {
		t.Fatalf("bytes = %q, want %q", got, "89abcdefghij")
	}
	if buf.Size() != 12 || buf.Len() != 2 {
		t.Fatalf("size=%d len=%d, want 12/2", buf.Size(), buf.Len())
	}

	// A single chunk larger than capacity is still retained (matches Java ring behavior).
	big := strings.Repeat("Z", 32)
	buf.Append([]byte(big))
	if got := string(buf.Bytes()); got != big {
		t.Fatalf("oversized chunk should be kept intact; got len=%d", len(got))
	}

	// Clear resets content but preserves monotonic sequence.
	buf.Clear()
	if buf.Size() != 0 || buf.Len() != 0 {
		t.Fatalf("expected empty after Clear, got size=%d len=%d", buf.Size(), buf.Len())
	}
	if seq := buf.Append([]byte("next")); seq != 4 {
		t.Fatalf("expected seq=4 after Clear, got %d", seq)
	}
}

func TestLogBufferSubscribeReplayAndLive(t *testing.T) {
	buf := NewLogBuffer(DefaultRingCapacityBytes)
	buf.Append([]byte("one-"))
	buf.Append([]byte("two-"))

	replay, sub := buf.Subscribe(0)
	defer buf.Unsubscribe(sub)

	if len(replay) != 2 || string(replay[0].Data) != "one-" || string(replay[1].Data) != "two-" {
		t.Fatalf("unexpected replay: %+v", replay)
	}

	buf.Append([]byte("three"))
	select {
	case chunk, ok := <-sub.Ch():
		if !ok || chunk.Seq != 2 || !bytes.Equal(chunk.Data, []byte("three")) {
			t.Fatalf("unexpected live chunk: ok=%v chunk=%+v", ok, chunk)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live chunk")
	}

	// Slow subscriber eviction must not block Append.
	_, slow := buf.Subscribe(0)
	for i := 0; i < 400; i++ {
		buf.Append([]byte("x"))
	}
	// Drain until closed.
	closed := false
	for i := 0; i < 500; i++ {
		if _, ok := <-slow.Ch(); !ok {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatal("expected slow subscriber channel to be closed")
	}
}

func TestCommandLogBufferAndService(t *testing.T) {
	buf := NewCommandLogBuffer(3)
	now := time.Now().UTC()
	for i := 1; i <= 5; i++ {
		buf.Append(CommandLogLine{
			Sequence:  int64(i),
			Channel:   apigen.LogChannelOutput,
			Content:   string(rune('a' + i - 1)),
			Timestamp: now,
		})
	}
	if buf.Size() != 3 || buf.Dropped() != 2 {
		t.Fatalf("size=%d dropped=%d, want 3/2", buf.Size(), buf.Dropped())
	}
	all := buf.All()
	if all[0].Content != "c" || all[2].Content != "e" {
		t.Fatalf("unexpected retained lines: %+v", all)
	}

	before := buf.ChannelBefore(apigen.LogChannelOutput, 5)
	if len(before) != 2 || before[0].Sequence != 3 || before[1].Sequence != 4 {
		t.Fatalf("unexpected ChannelBefore: %+v", before)
	}

	store := NewCommandStore()
	classifier := func(line string) (apigen.LogSeverity, bool) {
		if strings.Contains(line, "ERR") {
			return apigen.LogSeverityError, true
		}
		return apigen.LogSeverity{}, false
	}
	svc := NewCommandLogService(store, classifier)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc.Append("cmd-1", 1, apigen.LogChannelStdin, "ERR should not be classified", t0)
	svc.Append("cmd-1", 2, apigen.LogChannelOutput, "ERR boom", t0.Add(time.Second))
	svc.Append("cmd-1", 3, apigen.LogChannelOutput, "ok line", t0.Add(2*time.Second))

	if lines := svc.Log("cmd-1", apigen.LogSeverityError, apigen.LogChannel{}); len(lines) != 1 || lines[0].Sequence != 2 {
		t.Fatalf("expected only OUTPUT ERR classified, got %+v", lines)
	}

	// ChatLog falls back to OUTPUT when no TRANSCRIPT exists.
	chatFallback := svc.ChatLog("cmd-1", apigen.LogSeverity{})
	if len(chatFallback) != 2 {
		t.Fatalf("expected 2 OUTPUT lines in ChatLog fallback, got %d", len(chatFallback))
	}

	// Once TRANSCRIPT exists, ChatLog merges transcript + error-result OUTPUT lines only.
	errResult := `{"type":"result","subtype":"error","is_error":true,"result":"boom"}`
	svc.Append("cmd-1", 4, apigen.LogChannelOutput, errResult, t0.Add(1500*time.Millisecond))
	svc.ImportLines([]PendingLogLine{
		{CommandID: "cmd-1", Sequence: 100, Channel: apigen.LogChannelTranscript, Content: `{"type":"user","text":"hi"}`, Timestamp: t0.Add(1 * time.Second)},
		{CommandID: "cmd-1", Sequence: 101, Channel: apigen.LogChannelTranscript, Content: `{"type":"assistant","text":"bye"}`, Timestamp: t0.Add(3 * time.Second)},
	})
	merged := svc.ChatLog("cmd-1", apigen.LogSeverity{})
	if len(merged) != 3 {
		t.Fatalf("expected 3 merged chat lines, got %+v", merged)
	}
	if merged[1].Content != errResult {
		t.Fatalf("expected error result interleaved at index 1, got %+v", merged)
	}

	removed := svc.DeleteChannel("cmd-1", apigen.LogChannelTranscript)
	if removed != 2 {
		t.Fatalf("DeleteChannel removed %d, want 2", removed)
	}
}

// A log is bounded by its text too, each channel by itself (qits-5356).
func TestCommandLogBufferHoldsEachChannelToItsBytes(t *testing.T) {
	buf := NewCommandLogBuffer(100)
	buf.Append(CommandLogLine{Sequence: 1, Channel: apigen.LogChannelOutput, Content: "first"})
	text := strings.Repeat("x", MaxLogChannelBytes/20)
	for i := range int64(50) {
		buf.Append(CommandLogLine{Sequence: 100 + i, Channel: apigen.LogChannelTranscript, Content: text})
	}
	kept := buf.Channel(apigen.LogChannelTranscript)
	held := len(buf.Channel(apigen.LogChannelOutput)[0].Content)
	for i, line := range kept {
		held += len(line.Content)
		if want := 150 - int64(len(kept)) + int64(i); line.Sequence != want {
			t.Fatalf("kept line %d has sequence %d, want %d", i, line.Sequence, want)
		}
	}
	if len(kept) < 17 || held > MaxLogChannelBytes+len("first") || held != buf.Bytes() {
		t.Fatalf("kept %d lines of %d bytes, counted %d", len(kept), held, buf.Bytes())
	}
	if buf.Dropped() != 50-int64(len(kept)) || buf.Size() != len(kept)+1 {
		t.Fatalf("dropped %d of 50, kept %d", buf.Dropped(), len(kept))
	}

	// A line larger than the bound is kept alone, and an evicted one is not held by the slice's array.
	buf.Append(CommandLogLine{Sequence: 200, Channel: apigen.LogChannelTranscript, Content: strings.Repeat("y", MaxLogChannelBytes+1)})
	if kept := buf.Channel(apigen.LogChannelTranscript); len(kept) != 1 || kept[0].Sequence != 200 {
		t.Fatalf("kept %d lines beside the large one", len(kept)-1)
	}
	small := NewCommandLogBuffer(1)
	small.Append(CommandLogLine{Channel: apigen.LogChannelOutput, Content: "gone"})
	array := small.lines
	small.Append(CommandLogLine{Channel: apigen.LogChannelOutput, Content: "kept"})
	if array[0].Content != "" || small.Bytes() != len("kept") {
		t.Fatalf("the array still holds %q, %d bytes counted", array[0].Content, small.Bytes())
	}
}

func TestCommandStoreHoldsFinishedLogsTogether(t *testing.T) {
	store := NewCommandStore()
	launched := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	text := strings.Repeat("x", DefaultRingCapacityBytes)
	run := func(id, session string, channel apigen.LogChannel, lines int) {
		launched = launched.Add(time.Minute)
		cmd := NewRunningCommand(id, apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", launched)
		if session != "" {
			cmd = cmd.WithSession(AgentSessionRef{SessionID: session, RecordedAt: launched})
		}
		store.Put(cmd)
		for i := range lines {
			store.Log(id).Append(CommandLogLine{Sequence: int64(i), Channel: channel, Content: text})
		}
		finished := launched
		store.Update(id, func(c Command) Command {
			c.Status, c.FinishedAt = apigen.CommandStatusExited, &finished
			return c
		})
	}
	size := func(id string) int { return store.Log(id).Size() }

	run("short", "", apigen.LogChannelOutput, 1)
	run("agent-1", "s", apigen.LogChannelTranscript, 50)
	run("agent-2", "s", apigen.LogChannelTranscript, 50)
	if size("agent-1") != 1 || store.Log("agent-1").Dropped() != 49 || size("agent-2") != 50 {
		t.Fatalf("agent-1 keeps %d lines, agent-2 %d", size("agent-1"), size("agent-2"))
	}
	run("build-1", "", apigen.LogChannelOutput, 50)
	run("build-2", "", apigen.LogChannelOutput, 50)
	run("last", "", apigen.LogChannelOutput, 1)
	if size("short") != 1 || size("agent-2") != 1 || size("build-1") != 50 || size("build-2") != 50 {
		t.Fatalf("short %d, agent-2 %d, build-1 %d, build-2 %d", size("short"), size("agent-2"), size("build-1"), size("build-2"))
	}
}
