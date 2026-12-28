package workspacemode

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTranscriptShipperChunkingSidechainsAndResync(t *testing.T) {
	root := t.TempDir()
	mainPath := filepath.Join(root, ".claude", "projects", "-ws", "sess-1.jsonl")
	sidePath := filepath.Join(root, ".claude", "projects", "-ws", "sess-1", "subagents", "agent-a1.jsonl")
	if err := os.MkdirAll(filepath.Dir(sidePath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Incomplete line at tail must be held until newline lands.
	if err := os.WriteFile(mainPath, []byte("{\"n\":1}\n{\"n\":2}\n{\"partial\""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidePath, []byte("{\"sub\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	nowMS := int64(1000)
	var got []string
	shipper := NewTranscriptShipperWithLimits(
		func(c TranscriptChunk) bool {
			got = append(got, fmt.Sprintf("%s@%d:%s", V(c.File), c.Offset, c.Data))
			return true
		},
		func() int64 { return nowMS },
		[]string{root},
		12,
		1024,
	)
	expect := func(want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("got  %q\nwant %q", got, want)
		}
		got = nil
	}
	answer := func(file string, size int64) bool {
		shipper.Resync(TranscriptResync{SessionID: S("sess-1"), File: S(file), Size: size})
		more, _ := shipper.takeInboxLocked()
		return more
	}
	const side = "subagents/agent-a1.jsonl"
	ask := func(file string) string { return fmt.Sprintf("%s@%d:", file, int64(math.MaxInt64)) }

	prompt := shipper.Observe(AgentActivity{
		AgentID:        S("agent-1"),
		CommandID:      S("cmd-1"),
		SessionID:      S("sess-1"),
		State:          S(StateIdle),
		HookEvent:      S("Stop"),
		TranscriptPath: S(mainPath),
	})
	if !prompt {
		t.Fatal("expected Stop to request prompt poll")
	}

	// Nothing but the question goes out before the host's word, and it is not repeated at each poll.
	shipper.Poll()
	shipper.Poll()
	expect(ask(TranscriptMain), ask(side))
	if !answer(TranscriptMain, 0) || !answer(side, 0) {
		t.Fatal("there is something to send")
	}
	// Whole lines only: the partial tail is held.
	shipper.Poll()
	expect("subagents/agent-a1.jsonl@0:{\"sub\":1}\n", "main@0:{\"n\":1}\n", "main@8:{\"n\":2}\n")

	// A line longer than a chunk is split once it is complete.
	f, err := os.OpenFile(mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(":true}\n")
	_ = f.Close()
	shipper.Poll()
	expect("main@16:{\"partial\":t", "main@28:rue}\n")

	// The host names less than was sent: only the answer to a second question is believed.
	if answer(TranscriptMain, 8) || answer(TranscriptMain, 8) {
		t.Fatal("an answer that may be old must not send anything")
	}
	shipper.Poll()
	expect()
	nowMS += transcriptAskWait.Milliseconds()
	shipper.Poll()
	expect(ask(TranscriptMain))
	answer(TranscriptMain, 8)
	shipper.Poll()
	expect("main@8:{\"n\":2}\n", "main@16:{\"partial\":t", "main@28:rue}\n")

	// What was not confirmed is asked for after a new connection, and only what is missing is sent.
	answer(side, 10)
	shipper.Connected()
	shipper.Poll()
	expect(ask(TranscriptMain))
	answer(TranscriptMain, 28)
	shipper.Poll()
	expect("main@28:rue}\n")

	// An ended session stays until the host has confirmed all of it.
	shipper.CommandEnded("cmd-1")
	nowMS += TranscriptEndedLinger.Milliseconds() + 1
	shipper.Poll()
	expect(ask(TranscriptMain))
	if shipper.SessionCount() != 1 {
		t.Fatal("forgotten before the host confirmed it")
	}
	answer(TranscriptMain, transcriptSizeOf(mainPath))
	shipper.Poll()
	if shipper.SessionCount() != 0 {
		t.Fatalf("expected ended drained session evicted, got %d", shipper.SessionCount())
	}
}

func TestTranscriptShipperRejectsOutsideRoot(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	outside := filepath.Join(other, "secret.jsonl")
	_ = os.WriteFile(outside, []byte("{}\n"), 0o644)

	shipper := NewTranscriptShipper(func(TranscriptChunk) bool { return true }, nil, []string{root})
	shipper.Observe(AgentActivity{
		SessionID:      S("sess-out"),
		State:          S(StateIdle),
		HookEvent:      S("Stop"),
		TranscriptPath: S(outside),
	})
	if shipper.SessionCount() != 0 {
		t.Fatal("expected transcript outside roots to be ignored")
	}
}

func TestTranscriptShipperResolvesAgyPerLaunchSymlink(t *testing.T) {
	sharedHome := t.TempDir()
	realAgyDir := filepath.Join(sharedHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(realAgyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	perLaunchHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(perLaunchHome, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realAgyDir, filepath.Join(perLaunchHome, ".gemini", "antigravity-cli")); err != nil {
		t.Fatal(err)
	}

	const sid = "44444444-5555-6666-7777-888888888888"
	symlinkedTranscript := filepath.Join(perLaunchHome, ".gemini", "antigravity-cli", "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	realTranscript := filepath.Join(realAgyDir, "brain", sid, ".system_generated", "logs", "transcript.jsonl")

	var chunks []TranscriptChunk
	shipper := NewTranscriptShipper(
		func(c TranscriptChunk) bool {
			chunks = append(chunks, c)
			return true
		},
		nil,
		[]string{sharedHome},
	)

	// SessionStart may fire before the transcript file exists on disk; parent symlink still resolves under sharedHome.
	shipper.Observe(AgentActivity{
		AgentID:        S("agent-agy"),
		CommandID:      S("cmd-agy"),
		SessionID:      S(sid),
		State:          S(StateIdle),
		HookEvent:      S("SessionStart"),
		TranscriptPath: S(symlinkedTranscript),
	})
	if shipper.SessionCount() != 1 {
		t.Fatalf("expected symlinked AGY transcript under sharedHome accepted, got %d sessions", shipper.SessionCount())
	}

	// Write transcript to the real shared volume and delete the per-launch temp home (simulating agy EXIT trap).
	if err := os.MkdirAll(filepath.Dir(realTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realTranscript, []byte("{\"step_index\":1,\"type\":\"USER_INPUT\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(perLaunchHome); err != nil {
		t.Fatal(err)
	}

	shipper.Resync(TranscriptResync{SessionID: S(sid), File: S(TranscriptMain), Size: 0})
	shipper.Poll()
	if len(chunks) != 1 || V(chunks[0].SessionID) != sid || chunks[0].Data != "{\"step_index\":1,\"type\":\"USER_INPUT\"}\n" {
		t.Fatalf("expected AGY transcript shipped from resolved sharedHome path after temp home removal, got %+v", chunks)
	}
}
