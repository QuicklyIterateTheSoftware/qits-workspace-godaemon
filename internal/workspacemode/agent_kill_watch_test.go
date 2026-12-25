package workspacemode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestAgentKillWatchOOMVsKilledVsDaemonYieldAndRemoteLog(t *testing.T) {
	cgroupDir := t.TempDir()
	claudeConfig := t.TempDir()

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(cgroupDir, "memory.events"), "low 0\noom_kill 1\n")
	writeFile(filepath.Join(cgroupDir, "memory.max"), "4294967296\n")

	// Prepare a Claude Remote Control log that was not archived.
	logPath := codingagents.ResolveRemoteControlLog(claudeConfig, codingagents.ContainerCwd, "sess-1")
	writeFile(logPath, "noise line\n[remote-bridge] Created session cse_abc123\n[code-session] Archive cse_abc123 status=500\n")

	store := commands.NewCommandStore()
	var killedEvents []string
	var killedMsgs []string
	var exits []AgentHarnessExit
	owners := map[string]*KillWatchOwner{
		"cmd-oom":   {AgentID: "agent-1"},
		"cmd-sig":   {AgentID: "agent-2"},
		"cmd-yield": {AgentID: "agent-3", StoppedBy: "yield"},
		"cmd-rem":   {AgentID: "agent-4", StoppedBy: "remove"},
	}

	watch := NewAgentKillWatch(
		store,
		NewCgroupMemory(cgroupDir),
		func(commandID, hookEvent string, exitCode int, message string) {
			killedEvents = append(killedEvents, commandID+":"+hookEvent)
			killedMsgs = append(killedMsgs, message)
		},
		func(id string) *KillWatchOwner { return owners[id] },
		func(exit AgentHarnessExit) { exits = append(exits, exit) },
		claudeConfig,
	)

	now := time.Now().UTC()
	makeCmd := func(id, agentType, sessID string) commands.Command {
		c := commands.NewRunningCommand(id, apigen.CommandKindChat, "b", "", "", "a", "echo", false, agentType, "ticket.dispatch", "", now)
		if sessID != "" {
			c = c.WithSession(commands.AgentSessionRef{SessionID: sessID, Source: apigen.AgentSessionSourcePinned, RecordedAt: now})
		}
		return c
	}

	// Baseline running commands at oom_kill=1.
	store.Put(makeCmd("cmd-oom", "CLAUDE", "sess-1"))
	store.Put(makeCmd("cmd-sig", "CLAUDE", ""))
	store.Put(makeCmd("cmd-yield", "CLAUDE", ""))
	store.Put(makeCmd("cmd-rem", "CLAUDE", ""))
	watch.CommandsChanged()

	// Plain SIGKILL (oom_kill unchanged at 1).
	store.Update("cmd-sig", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusExited, SIGKILLExit, now)
	})
	watch.CommandsChanged()

	// OOM kill (oom_kill rises to 2).
	writeFile(filepath.Join(cgroupDir, "memory.events"), "low 0\noom_kill 2\n")
	store.Update("cmd-oom", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusExited, SIGKILLExit, now)
	})
	// Daemon yield and remove also exiting with 137 must classify as DAEMON_YIELD / DAEMON_REMOVE.
	store.Update("cmd-yield", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusTerminated, SIGKILLExit, now)
	})
	store.Update("cmd-rem", func(c commands.Command) commands.Command {
		return c.Finished(apigen.CommandStatusTerminated, SIGKILLExit, now)
	})
	watch.CommandsChanged()

	if len(killedEvents) != 2 {
		t.Fatalf("expected 2 kill notifications, got %v", killedEvents)
	}
	if killedEvents[0] != "cmd-sig:Killed" {
		t.Fatalf("expected cmd-sig:Killed, got %s", killedEvents[0])
	}
	if killedEvents[1] != "cmd-oom:OomKilled" {
		t.Fatalf("expected cmd-oom:OomKilled, got %s", killedEvents[1])
	}
	if !strings.Contains(killedMsgs[1], "memory cap 4 GiB") {
		t.Fatalf("expected memory cap in OOM message, got %s", killedMsgs[1])
	}

	byCmd := map[string]AgentHarnessExit{}
	for _, ex := range exits {
		byCmd[V(ex.CommandID)] = ex
	}
	if V(byCmd["cmd-oom"].StoppedBy) != StoppedByKilled {
		t.Fatalf("expected KILLED, got %s", V(byCmd["cmd-oom"].StoppedBy))
	}
	if V(byCmd["cmd-oom"].RemoteSession) != "cse_abc123" || V(byCmd["cmd-oom"].RemoteArchive) != "500" {
		t.Fatalf("expected remote outcome cse_abc123/500, got %s/%s",
			V(byCmd["cmd-oom"].RemoteSession), V(byCmd["cmd-oom"].RemoteArchive))
	}
	if V(byCmd["cmd-yield"].StoppedBy) != StoppedByDaemonYield {
		t.Fatalf("expected DAEMON_YIELD, got %s", V(byCmd["cmd-yield"].StoppedBy))
	}
	if V(byCmd["cmd-rem"].StoppedBy) != StoppedByDaemonRemove {
		t.Fatalf("expected DAEMON_REMOVE, got %s", V(byCmd["cmd-rem"].StoppedBy))
	}

	// Verify log was compacted (noise line removed, bridge line preserved).
	compacted, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(compacted), "noise line") {
		t.Fatalf("expected remote log to be compacted, got %q", string(compacted))
	}
	if !strings.Contains(string(compacted), "[remote-bridge]") {
		t.Fatalf("expected bridge line preserved, got %q", string(compacted))
	}
}

func TestAnAntigravityExitCarriesItsRemoteSession(t *testing.T) {
	mount := t.TempDir()
	logDir := filepath.Join(mount, ".gemini", "antigravity-cli", "log")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const id = "59137ff2-ea58-4390-afca-50feb302eb34"
	if err := os.WriteFile(filepath.Join(logDir, "cli-qits-c1.log"),
		[]byte("I1225 15:52:04.761697 549 server.go:10753] [RemoteControl] Deleted session instance "+id+"-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := commands.NewCommandStore()
	exits := map[string]AgentHarnessExit{}
	watch := NewAgentKillWatch(store, nil, nil, func(string) *KillWatchOwner { return &KillWatchOwner{AgentID: "one"} },
		func(e AgentHarnessExit) { exits[V(e.CommandID)] = e }, filepath.Join(mount, ".claude"))
	now := time.Now()
	for _, cmd := range []string{"c1", "c2"} { // c2 had no Remote Control, so no log
		store.Put(commands.NewRunningCommand(cmd, apigen.CommandKindTerminal, "b", "", "", "a", "echo", true, "AGY", "workspace.chat", "", now))
	}
	watch.CommandsChanged()
	for _, cmd := range []string{"c1", "c2"} {
		store.Update(cmd, func(c commands.Command) commands.Command { return c.Finished(apigen.CommandStatusExited, 0, now) })
	}
	watch.CommandsChanged()
	if e := exits["c1"]; V(e.RemoteSession) != id || V(e.RemoteArchive) != "DELETED" {
		t.Fatalf("%+v", e)
	}
	if e, ok := exits["c2"]; !ok || e.RemoteSession != nil || e.RemoteArchive != nil {
		t.Fatalf("%v %+v", ok, e)
	}
}
