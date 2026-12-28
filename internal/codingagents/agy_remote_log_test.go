package codingagents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	agyRemote  = "59137ff2-ea58-4390-afca-50feb302eb34"
	agyRemote2 = "565a1115-9404-4eb9-9e2f-f6c920796ef0"
)

// The lines are what agy 1.6.4 logs.
var (
	agyOff       = "I1225 15:51:22.470953     276 server.go:11832] [RemoteControl] No validated signed-in account, staying disconnected\n"
	agyConnected = "I1225 15:51:24.444461     549 remote_control_v2.go:2784] [remote-control-" + agyRemote + "-v2] Connection status: Connected\n"
	agyDeleted   = "I1225 15:52:04.761697     549 server.go:10753] [RemoteControl] Deleted session instance " + agyRemote + "-v2\n"
	agyFailed    = "W1225 15:37:40.064724     659 server.go:10766] [RemoteControl] Failed to delete session instance " + agyRemote +
		"-v2: failed to send request: Post \"https://x\": oauth2: token expired and refresh token is not set\n"
)

func agyRemoteLog(t *testing.T, mount, name, text string) string {
	t.Helper()
	path := filepath.Join(mount, ".gemini", "antigravity-cli", "log", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnAntigravityLogTellsWhatBecameOfTheRemoteSession(t *testing.T) {
	for name, tc := range map[string]struct {
		log      string
		want     RemoteControlOutcome
		found    bool
		archived bool
	}{
		"deleted":              {agyOff + agyConnected + agyDeleted, RemoteControlOutcome{agyRemote, AgyRemoteDeleted}, true, true},
		"not deleted":          {agyConnected + agyFailed, RemoteControlOutcome{agyRemote, AgyRemoteFailed}, true, false},
		"killed":               {agyConnected, RemoteControlOutcome{agyRemote, NoArchive}, true, false},
		"never opened":         {agyOff, RemoteControlOutcome{Archive: NoArchive}, false, false},
		"opened another later": {agyConnected + agyDeleted + strings.ReplaceAll(agyConnected, agyRemote, agyRemote2), RemoteControlOutcome{agyRemote2, NoArchive}, true, false},
		"no line end":          {agyConnected + strings.TrimSpace(agyDeleted), RemoteControlOutcome{agyRemote, AgyRemoteDeleted}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			mount := t.TempDir()
			agyRemoteLog(t, mount, "cli-qits-c1.log", tc.log)
			got, found := AgyRemoteControlOutcome(mount, "c1")
			if got != tc.want || found != tc.found || got.Archived() != tc.archived {
				t.Fatalf("%+v %v", got, found)
			}
		})
	}
	for _, id := range []string{"", "none", "../c1", "a/b"} {
		if got, found := AgyRemoteControlOutcome(t.TempDir(), id); found {
			t.Fatalf("%q: %+v", id, got)
		}
	}
}

func TestOnlyOldLogsOfOurOwnArePruned(t *testing.T) {
	mount, now := t.TempDir(), time.Now()
	gone, fresh, theirs := agyRemoteLog(t, mount, "cli-qits-old.log", "x"), agyRemoteLog(t, mount, "cli-qits-new.log", "x"), agyRemoteLog(t, mount, "cli-20260101_000000.log", "x")
	old := now.Add(-agyRemoteLogKept - time.Hour)
	for _, p := range []string{gone, theirs} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	PruneAgyRemoteControlLogs(mount, now)
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatalf("kept: %v", err)
	}
	for _, p := range []string{fresh, theirs} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAnAntigravityLaunchWithRemoteControlNamesItsLogAfterItsCommand(t *testing.T) {
	const flag = ` --remote-control --log-file "$HOME/.gemini/antigravity-cli/log/cli-qits-c-1.log"`
	launch := func(remote, url string) (string, string) {
		a := NewAgyCodeAgent()
		a.RemoteControl(remote).SessionReporting(url)
		start, err := a.Start()
		if err != nil {
			t.Fatal(err)
		}
		chat, err := a.Chat()
		if err != nil {
			t.Fatal(err)
		}
		return start.Script, chat.Script
	}
	start, chat := launch("on", "http://127.0.0.1:1/hooks/claude-code?commandId=c-1")
	if !strings.Contains(start, flag) || !strings.Contains(chat, flag) {
		t.Fatalf("%s\n%s", start, chat)
	}
	for _, tc := range [][2]string{{"", "http://127.0.0.1:1/hooks/claude-code?commandId=c-1"}, {"on", ""}, {"on", "http://127.0.0.1:1/h?commandId=..%2Fx"}} {
		if start, chat = launch(tc[0], tc[1]); strings.Contains(start+chat, "--log-file") {
			t.Fatalf("%q: %s\n%s", tc, start, chat)
		}
	}

	// Fresh interactive launch with an opening prompt omits --remote-control (deferred to /remote-control)
	// while keeping --log-file so AgentKillWatch still finds the remote session (qits-5678).
	withPrompt, err := NewAgyCodeAgent().
		RemoteControl("on").
		SessionReporting("http://127.0.0.1:1/hooks/claude-code?commandId=c-1").
		InitialContext("hello").
		Start()
	if err != nil {
		t.Fatal(err)
	}
	const logOnly = ` --log-file "$HOME/.gemini/antigravity-cli/log/cli-qits-c-1.log"`
	if strings.Contains(withPrompt.Script, "--remote-control") || !strings.Contains(withPrompt.Script, logOnly) {
		t.Fatalf("expected --log-file without --remote-control:\n%s", withPrompt.Script)
	}
}
