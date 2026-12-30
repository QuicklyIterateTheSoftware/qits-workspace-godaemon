package codingagents

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestArchiveAgyConversationCreatesNewFile(t *testing.T) {
	mount := t.TempDir()
	const sid = "11111111-2222-4333-8444-555555555555"
	now := time.Date(2026, 12, 30, 15, 4, 5, 123456789, time.UTC)

	if err := ArchiveAgyConversation(mount, sid, now); err != nil {
		t.Fatalf("ArchiveAgyConversation: %v", err)
	}
	path := filepath.Join(mount, ".gemini", "antigravity-cli", "annotations", sid+".pbtxt")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := fmt.Sprintf("archived:true  archival_status_timestamp:{seconds:%d  nanos:%d}\n", now.Unix(), now.Nanosecond())
	if string(raw) != want {
		t.Fatalf("annotations = %q, want %q", string(raw), want)
	}
}

func TestArchiveAgyConversationPreservesExistingFieldsAndQuotedStrings(t *testing.T) {
	mount := t.TempDir()
	const sid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	dir := filepath.Join(mount, ".gemini", "antigravity-cli", "annotations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sid+".pbtxt")
	initial := "# header comment\n" +
		`title:"fix archived:false bug with \"quotes\""` + "  " +
		`last_user_view_time:{seconds:1700000000  nanos:123}` + "  " +
		`marked_as_unread:true` + "  " +
		`tags:"alpha"` + "  " +
		`tags:"beta"` + "\n"
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 30, 16, 0, 0, 42, time.UTC)
	if err := ArchiveAgyConversation(mount, sid, now); err != nil {
		t.Fatalf("ArchiveAgyConversation: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(raw)
	for _, want := range []string{
		`title:"fix archived:false bug with \"quotes\""`,
		`last_user_view_time:{seconds:1700000000  nanos:123}`,
		`marked_as_unread:true`,
		`tags:"alpha"`,
		`tags:"beta"`,
		`archived:true`,
		fmt.Sprintf(`archival_status_timestamp:{seconds:%d  nanos:%d}`, now.Unix(), now.Nanosecond()),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestArchiveAgyConversationReplacesArchivedFalseAndTimestamp(t *testing.T) {
	mount := t.TempDir()
	const sid = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"
	dir := filepath.Join(mount, ".gemini", "antigravity-cli", "annotations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sid+".pbtxt")
	initial := `title:"standing worker"  archived:false  archival_status_timestamp:{seconds:100  nanos:5}  marked_as_unread:false` + "\n"
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 30, 16, 30, 0, 99, time.UTC)
	if err := ArchiveAgyConversation(mount, sid, now); err != nil {
		t.Fatalf("ArchiveAgyConversation: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(raw)
	if strings.Contains(got, "archived:false") {
		t.Fatalf("stale archived:false remained in:\n%s", got)
	}
	if strings.Contains(got, "seconds:100") {
		t.Fatalf("stale archival_status_timestamp remained in:\n%s", got)
	}
	if strings.Count(got, "archived:true") != 1 || strings.Count(got, "archival_status_timestamp:") != 1 {
		t.Fatalf("expected exactly one archived and timestamp field in:\n%s", got)
	}
	for _, want := range []string{
		`title:"standing worker"`,
		`marked_as_unread:false`,
		fmt.Sprintf(`archival_status_timestamp:{seconds:%d  nanos:%d}`, now.Unix(), now.Nanosecond()),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestArchiveAgyConversationIsIdempotent(t *testing.T) {
	mount := t.TempDir()
	const sid = "cccccccc-dddd-4eee-8fff-111111111111"
	dir := filepath.Join(mount, ".gemini", "antigravity-cli", "annotations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sid+".pbtxt")
	initial := `title:"done"  archived:true  archival_status_timestamp:{seconds:100  nanos:5}` + "\n"
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ArchiveAgyConversation(mount, sid, time.Date(2026, 12, 30, 17, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("ArchiveAgyConversation: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(raw) != initial {
		t.Fatalf("expected already-archived file to stay untouched:\ngot:  %q\nwant: %q", string(raw), initial)
	}
}

func TestArchiveAgyConversationRejectsUnsafeSessionIDs(t *testing.T) {
	mount := t.TempDir()
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", "foo bar", "-leading-dash"} {
		if err := ArchiveAgyConversation(mount, bad, time.Now()); err != nil {
			t.Fatalf("ArchiveAgyConversation(%q) returned error %v", bad, err)
		}
	}
	if _, err := os.Stat(filepath.Join(mount, ".gemini", "antigravity-cli", "annotations")); !os.IsNotExist(err) {
		t.Fatalf("expected no annotations dir for invalid session IDs, stat err=%v", err)
	}
}

func TestAgyWrapperWaitsForChildOnSIGTERM(t *testing.T) {
	// Every launch shape must install the SIGTERM wait trap in its wrapper prelude.
	for name, build := range map[string]func() (LaunchSpec, error){
		"start": func() (LaunchSpec, error) { return NewAgyCodeAgent().SkipPermissions().Start() },
		"chat":  func() (LaunchSpec, error) { return NewAgyCodeAgent().SkipPermissions().Chat() },
		"run":   func() (LaunchSpec, error) { return NewAgyCodeAgent().SkipPermissions().Run("hi") },
	} {
		spec, err := build()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(spec.Script, "\ntrap ':' TERM\n") {
			t.Fatalf("%s script missing SIGTERM wait trap:\n%s", name, spec.Script)
		}
	}

	// Execute a real wrapper script with a fake agy binary that needs ~150ms on SIGTERM
	// to write a remote-control shutdown log entry through the per-launch $HOME symlink.
	sharedHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sharedHome, ".gemini", "antigravity-cli", "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	readyFile := filepath.Join(t.TempDir(), "ready")
	homeFile := filepath.Join(t.TempDir(), "home")
	fakeAgy := filepath.Join(binDir, "agy")
	fakeScript := fmt.Sprintf(`#!/usr/bin/env bash
set -e
printf '%%s' "$HOME" > %q
printf '[remote-control-11111111-2222-4333-8444-555555555555-v1] connected\n' >> "$HOME/.gemini/antigravity-cli/log/cli-qits-cmd-term.log"
on_term() {
	sleep 0.15
	printf '[RemoteControl] Deleted session instance 11111111-2222-4333-8444-555555555555\n' >> "$HOME/.gemini/antigravity-cli/log/cli-qits-cmd-term.log"
	exit 0
}
trap on_term TERM
printf 'ready\n' > %q
while true; do sleep 0.05; done
`, homeFile, readyFile)
	if err := os.WriteFile(fakeAgy, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	spec, err := NewAgyCodeAgent().
		Environment("HOME", sharedHome).
		SkipPermissions().
		Chat()
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	cmd := exec.Command("bash", "-c", spec.Script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"HOME="+sharedHome,
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			t.Fatal("timed out waiting for fake agy to start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	sentAt := time.Now()
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM process group: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wrapper did not exit cleanly after SIGTERM: %v", err)
	}
	elapsed := time.Since(sentAt)
	if elapsed < 100*time.Millisecond {
		t.Fatalf("wrapper exited in %v without waiting for agy graceful shutdown", elapsed)
	}

	// Verify the remote-control shutdown log was written to the shared mount before temp $HOME was removed.
	outcome, found := AgyRemoteControlOutcome(sharedHome, "cmd-term")
	if !found || outcome.Archive != AgyRemoteDeleted || !outcome.Archived() {
		t.Fatalf("expected AgyRemoteControlOutcome archived/DELETED, got found=%v outcome=%+v", found, outcome)
	}

	// Verify the EXIT trap still removed the per-launch temp $HOME once agy finished.
	perLaunchHomeBytes, err := os.ReadFile(homeFile)
	if err != nil {
		t.Fatalf("ReadFile(homeFile): %v", err)
	}
	perLaunchHome := strings.TrimSpace(string(perLaunchHomeBytes))
	if perLaunchHome == "" || perLaunchHome == sharedHome {
		t.Fatalf("expected distinct per-launch $HOME, got %q", perLaunchHome)
	}
	if _, err := os.Stat(perLaunchHome); !os.IsNotExist(err) {
		t.Fatalf("expected per-launch $HOME %q to be cleaned up on exit, stat err=%v", perLaunchHome, err)
	}
}

func TestArchiveAgyConversationForAgentAndRemoveState(t *testing.T) {
	mount := t.TempDir()
	const sid = "dddddddd-eeee-4fff-8000-111111111111"
	now := time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)

	// Without a legacy annotation file, only the agent's isolated annotations dir is written.
	if err := ArchiveAgyConversationForAgent(mount, "agent-a", sid, now); err != nil {
		t.Fatalf("ArchiveAgyConversationForAgent: %v", err)
	}
	agentAnn := filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-a", "annotations", sid+".pbtxt")
	if raw, err := os.ReadFile(agentAnn); err != nil || !strings.Contains(string(raw), "archived:true") {
		t.Fatalf("expected agent annotation archived, got %q err=%v", string(raw), err)
	}
	legacyAnn := filepath.Join(mount, ".gemini", "antigravity-cli", "annotations", sid+".pbtxt")
	if _, err := os.Stat(legacyAnn); !os.IsNotExist(err) {
		t.Fatalf("expected no legacy annotation created when absent, stat err=%v", err)
	}

	// When a legacy annotation file already exists, it is also marked archived.
	if err := os.MkdirAll(filepath.Dir(legacyAnn), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyAnn, []byte(`title:"legacy"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ArchiveAgyConversationForAgent(mount, "agent-a", sid, now); err != nil {
		t.Fatalf("ArchiveAgyConversationForAgent with legacy: %v", err)
	}
	if raw, err := os.ReadFile(legacyAnn); err != nil || !strings.Contains(string(raw), "archived:true") || !strings.Contains(string(raw), `title:"legacy"`) {
		t.Fatalf("expected legacy annotation archived with title preserved, got %q err=%v", string(raw), err)
	}

	// RemoveAgyAgentState deletes only agent-a's isolated dir, leaving other agents and shared files untouched.
	otherAgentFile := filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-b", "conversations", "keep.pb")
	if err := os.MkdirAll(filepath.Dir(otherAgentFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherAgentFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAgyAgentState(mount, "agent-a"); err != nil {
		t.Fatalf("RemoveAgyAgentState: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-a")); !os.IsNotExist(err) {
		t.Fatalf("expected agent-a state dir removed, stat err=%v", err)
	}
	if _, err := os.Stat(otherAgentFile); err != nil {
		t.Fatalf("expected agent-b state intact, stat err=%v", err)
	}
}
