package workspacemode

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func TestSessionFilesExistForAgy(t *testing.T) {
	mount := t.TempDir()
	rt := &AgentRuntime{
		claudeMount:  mount,
		sessionFiles: NewSessionFiles(mount),
	}
	const sid = "3adc8836-3858-4148-8ec1-8172d76fd405"
	if rt.SessionFilesExist(apigen.AgentTypeAgy, "/workspace", sid) {
		t.Fatal("expected false before transcript exists")
	}
	path := filepath.Join(mount, ".gemini", "antigravity-cli", "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !rt.SessionFilesExist(apigen.AgentTypeAgy, "/workspace", sid) {
		t.Fatal("expected true when agy transcript exists")
	}
	if rt.restoreWanted(&runtimeAgent{harness: apigen.AgentTypeAgy, directory: "/workspace", sessionID: sid}) {
		t.Fatal("expected restoreWanted false for AGY")
	}

	const isoSID = "4adc8836-3858-4148-8ec1-8172d76fd405"
	isoPath := filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-1", "brain", isoSID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(isoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(isoPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !rt.SessionFilesExistForAgent("agent-1", apigen.AgentTypeAgy, "/workspace", isoSID) {
		t.Fatal("expected true for agent-1's isolated transcript")
	}
	if rt.SessionFilesExistForAgent("agent-2", apigen.AgentTypeAgy, "/workspace", isoSID) {
		t.Fatal("expected false for agent-2 checking agent-1's isolated transcript")
	}
	if !rt.SessionFilesExistForAgent("agent-2", apigen.AgentTypeAgy, "/workspace", sid) {
		t.Fatal("expected legacy fallback true for agent-2")
	}
}

func TestSessionFilesStageAtomicRestoreAndOffsetMismatch(t *testing.T) {
	mount := t.TempDir()
	dir := "/workspace/agents/a1/wrapper"
	sf := NewSessionFiles(mount)

	// Stage first chunk (not last) -> .restoring exists, final does not.
	w1, err := sf.Write(dir, "sess-1", TranscriptMain, 0, "{\"a\":1}\n", false)
	if err != nil {
		t.Fatalf("write chunk 1: %v", err)
	}
	if w1.Size != 8 || w1.Restored {
		t.Fatalf("unexpected chunk 1 result: %+v", w1)
	}
	mainPath, ok := sf.MainFile(dir, "sess-1")
	if !ok {
		t.Fatal("expected MainFile ok")
	}
	if _, err := os.Stat(mainPath); !os.IsNotExist(err) {
		t.Fatal("expected target absent before last chunk")
	}
	if _, err := os.Stat(mainPath + SessionFileStagingSuffix); err != nil {
		t.Fatalf("expected staging file present: %v", err)
	}

	// Wrong offset -> OffsetMismatchError with size=8.
	_, err = sf.Write(dir, "sess-1", TranscriptMain, 3, "x", false)
	var mismatch *OffsetMismatchError
	if !errors.As(err, &mismatch) || mismatch.Size != 8 {
		t.Fatalf("expected OffsetMismatchError(8), got %v", err)
	}

	// Final chunk moves atomically into place.
	w2, err := sf.Write(dir, "sess-1", TranscriptMain, 8, "{\"a\":2}\n", true)
	if err != nil {
		t.Fatalf("write chunk 2: %v", err)
	}
	if w2.Size != 16 || !w2.Restored {
		t.Fatalf("unexpected chunk 2 result: %+v", w2)
	}
	got, err := os.ReadFile(mainPath)
	if err != nil || string(got) != "{\"a\":1}\n{\"a\":2}\n" {
		t.Fatalf("unexpected restored file content: %q err=%v", string(got), err)
	}

	// Already in place is never overwritten.
	w3, err := sf.Write(dir, "sess-1", TranscriptMain, 0, "overwrite", true)
	if err != nil || w3.Restored || w3.Size != 16 {
		t.Fatalf("expected existing file untouched, got %+v err=%v", w3, err)
	}

	// Sidechain file path works.
	ws, err := sf.Write(dir, "sess-1", "subagents/agent-sub1.jsonl", 0, "{}\n", true)
	if err != nil || !ws.Restored || ws.Size != 3 {
		t.Fatalf("unexpected sidechain write: %+v err=%v", ws, err)
	}
	subPath := filepath.Join(filepath.Dir(mainPath), "sess-1", "subagents", "agent-sub1.jsonl")
	if _, err := os.Stat(subPath); err != nil {
		t.Fatalf("expected sidechain at %s: %v", subPath, err)
	}

	// Traversal / invalid grammar rejected.
	if _, err := sf.Write(dir, "../bad", TranscriptMain, 0, "x", true); err == nil {
		t.Fatal("expected invalid sessionId rejected")
	}
	if _, err := sf.Write(dir, "sess-1", "subagents/../x.jsonl", 0, "x", true); err == nil {
		t.Fatal("expected invalid file rejected")
	}
}
