package workspacemode

import (
	"os"
	"path/filepath"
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
	var chunks []TranscriptChunk
	shipper := NewTranscriptShipperWithLimits(
		func(c TranscriptChunk) bool {
			chunks = append(chunks, c)
			return true
		},
		func() int64 { return nowMS },
		[]string{root},
		12,
		1024,
	)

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

	// First poll ships one chunk per fresh cursor.
	shipper.Poll()
	if len(chunks) != 2 {
		t.Fatalf("expected 2 initial chunks (main + sidechain), got %d: %+v", len(chunks), chunks)
	}
	if V(chunks[0].File) != TranscriptMain || chunks[0].Offset != 0 || chunks[0].Data != "{\"n\":1}\n" {
		t.Fatalf("unexpected main chunk: %+v", chunks[0])
	}
	if V(chunks[1].File) != "subagents/agent-a1.jsonl" || chunks[1].Data != "{\"sub\":1}\n" {
		t.Fatalf("unexpected sidechain chunk: %+v", chunks[1])
	}

	// Second poll ships the next complete line, still holding the partial tail.
	shipper.Poll()
	if len(chunks) != 3 || chunks[2].Offset != 8 || chunks[2].Data != "{\"n\":2}\n" {
		t.Fatalf("unexpected second main chunk: %+v", chunks)
	}

	// Finish partial line.
	f, err := os.OpenFile(mainPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(":true}\n")
	_ = f.Close()

	// Resync back to 8, then verify stale resync <= 8 is ignored until Connected().
	// maxChunkBytes=12 splits the 17-byte complete line {"partial":true}\n into 12 + 5 bytes.
	shipper.Resync(TranscriptResync{SessionID: S("sess-1"), File: S(TranscriptMain), Size: 8})
	shipper.Resync(TranscriptResync{SessionID: S("sess-1"), File: S(TranscriptMain), Size: 0})
	shipper.Poll()
	if len(chunks) != 6 ||
		chunks[3].Offset != 8 || chunks[3].Data != "{\"n\":2}\n" ||
		chunks[4].Offset != 16 || chunks[4].Data != "{\"partial\":t" ||
		chunks[5].Offset != 28 || chunks[5].Data != "rue}\n" {
		t.Fatalf("expected resync to 8, stale 0 ignored, and oversized line split, got %+v", chunks[3:])
	}

	// Connected() clears remembered resync so 0 is accepted again.
	shipper.Connected()
	shipper.Resync(TranscriptResync{SessionID: S("sess-1"), File: S(TranscriptMain), Size: 0})
	shipper.Poll()
	if len(chunks) != 7 || chunks[6].Offset != 0 {
		t.Fatalf("expected reconnect resync to 0, got %+v", chunks[6:])
	}

	// Eviction after linger once ended and drained.
	shipper.Resync(TranscriptResync{SessionID: S("sess-1"), File: S(TranscriptMain), Size: transcriptSizeOf(mainPath)})
	shipper.CommandEnded("cmd-1")
	nowMS += TranscriptEndedLinger.Milliseconds() + 1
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

	shipper.Poll()
	if len(chunks) != 1 || V(chunks[0].SessionID) != sid || chunks[0].Data != "{\"step_index\":1,\"type\":\"USER_INPUT\"}\n" {
		t.Fatalf("expected AGY transcript shipped from resolved sharedHome path after temp home removal, got %+v", chunks)
	}
}
