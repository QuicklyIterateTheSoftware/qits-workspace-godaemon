//go:build linux

package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

type testCheckout struct{ branch, commit string }

func (c testCheckout) Branch() string     { return c.branch }
func (c testCheckout) CommitHash() string { return c.commit }

type testActions struct{ list []ResolvedAction }

func (a testActions) Resolve(id string) (ResolvedAction, bool) {
	for _, act := range a.list {
		if act.ID == id {
			return act, true
		}
	}
	return ResolvedAction{}, false
}
func (a testActions) Actions() []ResolvedAction { return a.list }

func TestCommandRegistrySpawnInputOutputAndLateAttach(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "sentinel.txt"), []byte("from-cwd"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewCommandRegistry(workspace, 2*time.Second)
	store := NewCommandStore()
	logs := NewCommandLogService(store, nil)

	// Exit code + output + env + cwd.
	done := make(chan int, 1)
	sink := newRecordingSink()
	err := reg.Spawn("c1", `echo "[$QITS_VAL]"; cat sentinel.txt; exit 7`, map[string]string{"QITS_VAL": "ok"},
		func(_ string, code int, _ bool) { done <- code }, logs, sink)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case code := <-done:
		if code != 7 {
			t.Fatalf("exit code = %d, want 7", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for c1 exit")
	}
	txt := sink.Text()
	if !strings.Contains(txt, "[ok]") || !strings.Contains(txt, "from-cwd") {
		t.Fatalf("unexpected output: %q", txt)
	}
	if len(logs.Log("c1", apigen.LogSeverity{}, apigen.LogChannelOutput)) < 2 {
		t.Fatalf("expected framed OUTPUT lines, got %+v", logs.Log("c1", apigen.LogSeverity{}, apigen.LogChannelOutput))
	}

	// Input + draft tracking + guarded input.
	done2 := make(chan struct{})
	sink2 := newRecordingSink()
	err = reg.Spawn("c2", "read -r line; echo got:$line", nil,
		func(string, int, bool) { close(done2) }, logs, sink2)
	if err != nil {
		t.Fatalf("Spawn c2: %v", err)
	}
	if reg.HasDraft("c2") {
		t.Fatal("fresh session should have no draft")
	}
	reg.PersonInput("c2", []byte("partial"))
	if !reg.HasDraft("c2") {
		t.Fatal("expected draft after PersonInput")
	}
	if got := reg.InputUnlessDraft("c2", []byte("blocked")); got != GuardedInputHeldForDraft {
		t.Fatalf("InputUnlessDraft = %v, want HELD_FOR_DRAFT", got)
	}
	reg.MarkDraft("c2", false)
	if got := reg.InputUnlessDraft("c2", []byte("!\n")); got != GuardedInputWritten {
		t.Fatalf("InputUnlessDraft = %v, want WRITTEN", got)
	}
	<-done2
	if !strings.Contains(sink2.Text(), "got:partial!") {
		t.Fatalf("unexpected echo output: %q", sink2.Text())
	}

	// Unknown command checks.
	if reg.InputUnlessDraft("missing", []byte("x")) != GuardedInputNotRunning {
		t.Fatal("expected NOT_RUNNING for missing command")
	}
	if reg.IsRunning("missing") || reg.Terminate("missing") || reg.Resize("missing", 80, 24) {
		t.Fatal("missing command should return false")
	}

	// Late attach replays scrollback.
	done3 := make(chan struct{})
	err = reg.Spawn("c3", "echo replay-me; read -r x", nil,
		func(string, int, bool) { close(done3) }, nil)
	if err != nil {
		t.Fatalf("Spawn c3: %v", err)
	}
	late := newRecordingSink()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		late.Reset()
		reg.Detach("c3", late)
		if reg.Attach("c3", late) && strings.Contains(late.Text(), "replay-me") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(late.Text(), "replay-me") {
		t.Fatalf("expected late attach replay, got %q", late.Text())
	}
	reg.Input("c3", []byte("\n"))
	<-done3
}

func TestCommandRegistryTerminateGroupAndShutdownSharedGrace(t *testing.T) {
	workspace := t.TempDir()
	grace := 1000 * time.Millisecond
	reg := NewCommandRegistry(workspace, grace)

	// Terminate kills background grandchild in the same process group.
	childPidFile := filepath.Join(workspace, "grandchild.pid")
	done := make(chan bool, 1)
	err := reg.Spawn("grp", "sleep 300 & echo $! > "+childPidFile+"; wait", nil,
		func(_ string, _ int, manual bool) { done <- manual }, nil)
	if err != nil {
		t.Fatalf("Spawn grp: %v", err)
	}
	waitFileNonEmpty(t, childPidFile, 5*time.Second)
	raw, _ := os.ReadFile(childPidFile)
	grandchild, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse grandchild pid: %v", err)
	}
	if !reg.Terminate("grp") {
		t.Fatal("expected Terminate to return true")
	}
	if manual := <-done; !manual {
		t.Fatal("expected manual=true on Terminate")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAliveNonZombie(grandchild) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pidAliveNonZombie(grandchild) {
		t.Fatalf("grandchild %d still alive after group Terminate", grandchild)
	}

	// Shutdown sends SIGTERM to all TERM-ignoring sessions and finishes within one shared grace.
	ids := []string{"sh-1", "sh-2", "sh-3"}
	var wg sync.WaitGroup
	wg.Add(len(ids))
	for _, id := range ids {
		up := filepath.Join(workspace, id+".up")
		if err := reg.Spawn(id, "trap '' TERM; touch "+up+"; sleep 300", nil,
			func(string, int, bool) { wg.Done() }, nil); err != nil {
			t.Fatalf("Spawn %s: %v", id, err)
		}
		waitFileExists(t, up, 5*time.Second)
	}
	start := time.Now()
	reg.Shutdown(grace)
	elapsed := time.Since(start)
	wg.Wait()
	if elapsed >= 2*grace {
		t.Fatalf("Shutdown took %v for %d sessions; expected ~one shared grace (%v)", elapsed, len(ids), grace)
	}
	for _, id := range ids {
		if reg.IsRunning(id) {
			t.Fatalf("session %s still running after Shutdown", id)
		}
	}

	// Chat receives SIGTERM before stdin closes.
	eventsFile := filepath.Join(workspace, "chat.events")
	chatUp := filepath.Join(workspace, "chat.up")
	var chatManual atomic.Bool
	chatDone := make(chan struct{})
	err = reg.SpawnChat("chat-term",
		"trap 'echo term >> "+eventsFile+"; exit 0' TERM; touch "+chatUp+"; while read -r l; do :; done; echo eof >> "+eventsFile,
		nil, nil,
		func(_ string, _ int, manual bool) {
			chatManual.Store(manual)
			close(chatDone)
		}, nil, nil)
	if err != nil {
		t.Fatalf("SpawnChat: %v", err)
	}
	waitFileExists(t, chatUp, 5*time.Second)
	if !reg.Terminate("chat-term") {
		t.Fatal("expected chat Terminate to return true")
	}
	<-chatDone
	ev, _ := os.ReadFile(eventsFile)
	if strings.TrimSpace(string(ev)) != "term" || !chatManual.Load() {
		t.Fatalf("expected TERM before EOF with manual=true, got events=%q manual=%v", string(ev), chatManual.Load())
	}
}

func TestCommandStoreEvictionAndServiceWireJSON(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := NewCommandStoreWithLimits(2, 100)

	live := NewRunningCommand("live", apigen.CommandKindTerminal, "main", "0123456789abcdef", "", "Live", "sleep 1", true, "", "", "", t0)
	fin1 := NewRunningCommand("fin1", apigen.CommandKindTerminal, "main", "abc", "", "F1", "true", false, "", "", "", t0.Add(time.Minute)).
		Finished(apigen.CommandStatusExited, 0, t0.Add(2*time.Minute))
	fin2 := NewRunningCommand("fin2", apigen.CommandKindTerminal, "main", "def", "", "F2", "true", false, "", "", "", t0.Add(3*time.Minute)).
		Finished(apigen.CommandStatusExited, 0, t0.Add(4*time.Minute))

	store.Put(live)
	store.Put(fin1)
	store.Log("fin1").Append(CommandLogLine{Sequence: 1, Channel: apigen.LogChannelOutput, Content: "hi", Timestamp: t0})
	store.Put(fin2)

	if store.Evicted() != 1 {
		t.Fatalf("evicted = %d, want 1", store.Evicted())
	}
	if _, ok := store.Find("live"); !ok {
		t.Fatal("RUNNING command must never be evicted")
	}
	if _, ok := store.Find("fin1"); ok {
		t.Fatal("oldest finished command should have been evicted")
	}
	if store.Log("fin1").Size() != 0 {
		t.Fatal("evicted command log buffer should have been removed")
	}

	// Verify CommandService secret redaction, session report validation, and golden JSON format.
	workspace := t.TempDir()
	reg := NewCommandRegistry(workspace, 2*time.Second)
	svcStore := NewCommandStore()
	logs := NewCommandLogService(svcStore, nil)
	lifecycle := NewCommandLifecycleService(svcStore, nil)
	svc := NewCommandService(svcStore, reg, lifecycle, logs,
		testCheckout{branch: "ticket/contract-1", commit: "0123456789abcdef0123456789abcdef01234567"},
		testActions{list: []ResolvedAction{{ID: "a1", Name: "Echo", ExecuteScript: "echo ok", Interactive: true}}},
	)

	cmd, err := svc.LaunchAgent(
		"Claude Code terminal",
		"echo secret-token-value; sleep 5",
		true,
		nil,
		"00000000-0000-4000-8000-000000000100",
		&AgentSessionRef{
			SessionID:  "00000000-0000-4000-8000-000000000101",
			Source:     apigen.AgentSessionSourcePinned,
			RecordedAt: t0,
		},
		nil,
		AgentLaunchMetadata{
			AgentType:    "CLAUDE",
			AgentSurface: "ticket.dispatch",
			LaunchRecord: `{"surface":"ticket.dispatch","harness":"CLAUDE"}`,
			Redactions:   []string{"secret-token-value"},
		},
	)
	if err != nil {
		t.Fatalf("LaunchAgent: %v", err)
	}
	defer reg.Terminate(cmd.ID)

	if strings.Contains(cmd.ExecuteScript, "secret-token-value") || !strings.Contains(cmd.ExecuteScript, RedactedPlaceholder) {
		t.Fatalf("stored script was not redacted: %q", cmd.ExecuteScript)
	}

	// Invalid session id rejected.
	if _, err := svc.ReportAgentSession(cmd.ID, "../bad/id", "/tmp/t.jsonl"); !errors.Is(err, ErrInvalidCommandRequest) {
		t.Fatalf("expected ErrInvalidCommandRequest, got %v", err)
	}
	// Valid UUID fills transcriptPath.
	updated, err := svc.ReportAgentSession(cmd.ID, "00000000-0000-4000-8000-000000000101", "/claude/t.jsonl")
	if err != nil {
		t.Fatalf("ReportAgentSession: %v", err)
	}
	if updated.CurrentSession().TranscriptPath != "/claude/t.jsonl" {
		t.Fatalf("expected transcriptPath filled, got %+v", updated.CurrentSession())
	}

	// Golden JSON shape check.
	payload := ToCommandResponse(updated, "ws-1")
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(rawJSON, &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	cmdObj := m["command"].(map[string]any)
	for _, key := range []string{"id", "workspaceId", "branch", "actionName", "status", "interactive", "kind", "launchedAt", "agentSessions", "commitHash", "shortCommitHash", "agentSurface", "agentLaunchRecord"} {
		if _, ok := cmdObj[key]; !ok {
			t.Fatalf("missing JSON key %q in %s", key, string(rawJSON))
		}
	}
	if _, ok := cmdObj["repoId"]; ok {
		t.Fatalf("the repository's technical id is in %s", rawJSON)
	}
	if cmdObj["shortCommitHash"] != "0123456" {
		t.Fatalf("shortCommitHash = %v, want 0123456", cmdObj["shortCommitHash"])
	}
	if _, isObj := cmdObj["agentLaunchRecord"].(map[string]any); !isObj {
		t.Fatalf("agentLaunchRecord must be a JSON object, got %T", cmdObj["agentLaunchRecord"])
	}
}

func waitFileExists(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for file %s", path)
}

func waitFileNonEmpty(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) != "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for non-empty file %s", path)
}

func pidAliveNonZombie(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	idx := strings.LastIndexByte(string(stat), ')')
	if idx < 0 {
		return false
	}
	fields := strings.Fields(string(stat[idx+1:]))
	// A process being reaped shows X for a moment after Z.
	return len(fields) > 0 && fields[0] != "Z" && fields[0] != "X"
}
