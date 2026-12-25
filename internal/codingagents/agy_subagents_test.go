package codingagents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	agyParent     = "6f7a56ce-539a-4332-a363-cd54fbb4f443"
	agyChild      = "8837349f-21d0-4e3f-86ba-a5f3c16afba2"
	agyGrandchild = "99999999-21d0-4e3f-86ba-a5f3c16afba2"
)

func writeAgyFile(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// agyFamily writes the files agy 1.6.4 left for a session whose subagent started one too; the
// session's second call is the one that spawned.
func agyFamily(t *testing.T, config, file string) string {
	t.Helper()
	brain := filepath.Join(config, "brain")
	index := func(parent, child, role string, step string) {
		writeAgyFile(t, filepath.Join(brain, parent, ".system_generated", "subagents", child+".json"),
			`{"conversationId":"`+child+`", "subagentDescriptor":{"typeName":"self", "role":"`+role+`"}, "state":"SUBAGENT_STATE_ALIVE", "spawnStepIndex":`+step+`}`)
	}
	task := func(parent, text string) string {
		return `{"step_index":0,"type":"SYSTEM_MESSAGE","created_at":"2026-12-25T15:49:25Z","content":"The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-25T15:49:25Z sender=` + parent + ` priority=MESSAGE_PRIORITY_HIGH content=` + text + `\n</SYSTEM_MESSAGE>"}`
	}
	writeAgyFile(t, agyBrainTranscript(brain, agyParent, file),
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-25T15:49:21Z","content":"<USER_REQUEST>\ngo\n</USER_REQUEST>"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T15:49:21Z","tool_calls":[{"name":"run_command","args":{}},{"name":"invoke_subagent","args":{}}]}`,
		`{"step_index":2,"type":"GENERIC","created_at":"2026-12-25T15:49:25Z","content":"x"}`,
		`{"step_index":3,"type":"GENERIC","created_at":"2026-12-25T15:49:25Z","content":"Created the following subagent:"}`)
	index(agyParent, agyChild, "Command Runner", "3")
	writeAgyFile(t, agyBrainTranscript(brain, agyChild, file), task(agyParent, "run echo"),
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T15:49:25Z","tool_calls":[{"name":"invoke_subagent","args":{}}]}`,
		`{"step_index":2,"type":"GENERIC","created_at":"2026-12-25T15:49:28Z","content":"ok"}`)
	index(agyChild, agyGrandchild, "Helper", "2")
	writeAgyFile(t, agyBrainTranscript(brain, agyGrandchild, file), task(agyChild, "help"))
	// An index that names a path, and one that loops back, are not followed.
	writeAgyFile(t, filepath.Join(brain, agyChild, ".system_generated", "subagents", "...json"), `{}`)
	index(agyGrandchild, agyParent, "loop", "0")
	return agyBrainTranscript(brain, agyParent, file)
}

func TestTheSubagentsOfAnAgySessionAreFoundAtEveryDepth(t *testing.T) {
	for _, file := range agyTranscriptFiles {
		transcript := agyFamily(t, t.TempDir(), file)
		for _, child := range AgySubagentsOf(transcript) {
			if filepath.Base(child.Transcript) != file || !isRegularFile(child.Transcript) {
				t.Errorf("%s: %+v", file, child)
			}
		}
	}
	got := AgySubagentsOf(agyFamily(t, t.TempDir(), "transcript_full.jsonl"))
	if len(got) != 2 || got[0].ID != agyChild || got[0].Parent != agyParent || got[0].Type != "self" ||
		got[0].Role != "Command Runner" || got[0].SpawnStep != 3 || got[1].ID != agyGrandchild || got[1].Parent != agyChild {
		t.Fatalf("%+v", got)
	}
	for _, other := range []string{"/x/.claude/projects/p/s.jsonl", "", "transcript.jsonl"} {
		if got := AgySubagentsOf(other); got != nil {
			t.Errorf("%s: %+v", other, got)
		}
	}
}

func TestAgySidechainsAreImportedBehindTheirCall(t *testing.T) {
	mount := t.TempDir()
	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	sessions := NewAgentSessionStore(10)
	service := NewAgentTranscriptService(store, logs, sessions, mount, nil)
	config := service.configDir(apigen.AgentTypeAgy)
	agyFamily(t, config, "transcript.jsonl")
	cmd := commands.NewRunningCommand("cmd-1", apigen.CommandKindChat, "main", "abc", "", "Antigravity", "", false, "AGY", "epic.chat", "", time.Now().UTC())
	store.Put(cmd.WithSession(commands.AgentSessionRef{SessionID: agyParent, Source: apigen.AgentSessionSourcePinned, RecordedAt: time.Now().UTC()}))

	service.OnCommandExit("cmd-1")

	type line struct {
		Type, AgentID, AgentType, Description, ToolUseID, UUID string
		IsSidechain                                            bool
		Message                                                struct {
			Content []struct{ Type, ID, Text string }
		}
	}
	var metas, sides []line
	uuids, callIDs := map[string]bool{}, map[string]bool{}
	for _, l := range agyLogLines(t, logs, "cmd-1") {
		var got line
		if err := json.Unmarshal([]byte(l), &got); err != nil {
			t.Fatalf("%s: %v", l, err)
		}
		switch {
		case got.Type == AgentMetaLineType:
			metas = append(metas, got)
			continue
		case len(metas) > 0:
			sides = append(sides, got)
			if !got.IsSidechain || got.AgentID != metas[len(metas)-1].AgentID {
				t.Errorf("%s", l)
			}
		case got.IsSidechain:
			t.Errorf("%s", l)
		}
		if uuids[got.UUID] {
			t.Errorf("the uuid of %s came twice", l)
		}
		uuids[got.UUID] = true
		for _, b := range got.Message.Content {
			if b.Type == "tool_use" {
				if callIDs[b.ID] {
					t.Errorf("the call id of %s came twice", l)
				}
				callIDs[b.ID] = true
			}
		}
	}
	if len(metas) != 2 || metas[0].AgentID != agyChild || metas[0].AgentType != "self" || metas[0].Description != "Command Runner" ||
		metas[0].ToolUseID != "agy-step-1-1" || metas[1].ToolUseID != "agy-"+agyChild+"-step-1-0" || !callIDs[metas[1].ToolUseID] {
		t.Fatalf("%+v", metas)
	}
	if len(sides) == 0 || sides[0].Type != "user" || sides[0].Message.Content[0].Text != "run echo" {
		t.Fatalf("%+v", sides)
	}
}

func agyLogLines(t *testing.T, logs *commands.CommandLogService, command string) []string {
	t.Helper()
	var out []string
	for _, l := range logs.TranscriptLines(command) {
		out = append(out, l.Content)
	}
	return out
}
