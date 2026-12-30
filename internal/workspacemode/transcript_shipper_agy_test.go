package workspacemode

import (
	"os"
	"path/filepath"
	"testing"
)

// An Antigravity subagent writes beside its parent, not below it. It ships as a sidechain.
// agy's hooks report transcript_full.jsonl.
func TestAnAgySubagentShipsAsASidechain(t *testing.T) {
	for _, file := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
		t.Run(file, func(t *testing.T) { agySubagentShips(t, file) })
	}
}

func agySubagentShips(t *testing.T, file string) {
	brain := filepath.Join(t.TempDir(), "brain")
	write := func(content string, parts ...string) string {
		t.Helper()
		path := filepath.Join(append([]string{brain}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	main := write("{\"p\":1}\n", "parent", ".system_generated", "logs", file)
	write("{\"other\":1}\n", "stranger", ".system_generated", "logs", file)
	write(`{"spawnStepIndex":2}`, "parent", ".system_generated", "subagents", "child-1.json")
	write("{\"c\":1}\n{\"c\":2}\n", "child-1", ".system_generated", "logs", file)

	const side = "subagents/agent-child-1.jsonl"
	got := map[string]string{}
	start := func() *TranscriptShipper {
		shipper := NewTranscriptShipper(func(c TranscriptChunk) bool {
			got[V(c.File)] += c.Data
			return true
		}, func() int64 { return 1 }, []string{brain})
		shipper.Observe(AgentActivity{SessionID: S("parent"), State: S(StateIdle), HookEvent: S("Stop"), TranscriptPath: S(main)})
		return shipper
	}
	shipper := start()
	shipper.Resync(TranscriptResync{SessionID: S("parent"), File: S(TranscriptMain), Size: 0})
	shipper.Resync(TranscriptResync{SessionID: S("parent"), File: S(side), Size: 0})
	shipper.Poll()
	if len(got) != 2 || got[TranscriptMain] != "{\"p\":1}\n" || got[side] != "{\"c\":1}\n{\"c\":2}\n" {
		t.Fatalf("%q", got)
	}
	// After a restart the host's resync may name the sidechain before the first poll found it.
	clear(got)
	shipper = start()
	shipper.Resync(TranscriptResync{SessionID: S("parent"), File: S(side), Size: 8})
	shipper.Poll()
	if got[side] != "{\"c\":2}\n" {
		t.Fatalf("%q", got)
	}
}

func TestIsolatedPerAgentAgyTranscriptAndSubagentShip(t *testing.T) {
	claudeMount := t.TempDir()
	agentState := filepath.Join(claudeMount, ".gemini", "antigravity-cli", "agents", "agent-iso")
	brain := filepath.Join(agentState, "brain")
	write := func(content string, parts ...string) string {
		t.Helper()
		path := filepath.Join(append([]string{brain}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("{\"p\":1}\n", "parent", ".system_generated", "logs", "transcript_full.jsonl")
	write(`{"spawnStepIndex":2}`, "parent", ".system_generated", "subagents", "child-1.json")
	write("{\"c\":1}\n", "child-1", ".system_generated", "logs", "transcript_full.jsonl")

	// Simulate per-launch $HOME/.gemini/antigravity-cli -> claudeMount/.gemini/antigravity-cli/agents/agent-iso
	perLaunchHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(perLaunchHome, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(agentState, filepath.Join(perLaunchHome, ".gemini", "antigravity-cli")); err != nil {
		t.Fatal(err)
	}
	reportedMain := filepath.Join(perLaunchHome, ".gemini", "antigravity-cli", "brain", "parent", ".system_generated", "logs", "transcript_full.jsonl")

	const side = "subagents/agent-child-1.jsonl"
	got := map[string]string{}
	shipper := NewTranscriptShipper(func(c TranscriptChunk) bool {
		got[V(c.File)] += c.Data
		return true
	}, func() int64 { return 1 }, []string{claudeMount})
	shipper.Observe(AgentActivity{AgentID: S("agent-iso"), SessionID: S("parent"), State: S(StateIdle), HookEvent: S("Stop"), TranscriptPath: S(reportedMain)})
	shipper.Resync(TranscriptResync{SessionID: S("parent"), File: S(TranscriptMain), Size: 0})
	shipper.Resync(TranscriptResync{SessionID: S("parent"), File: S(side), Size: 0})
	shipper.Poll()
	if got[TranscriptMain] != "{\"p\":1}\n" || got[side] != "{\"c\":1}\n" {
		t.Fatalf("expected isolated per-agent transcript and subagent to ship, got %q", got)
	}
}
