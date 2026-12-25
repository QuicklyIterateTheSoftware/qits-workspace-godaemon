package codingagents

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// The archive values of an Antigravity Remote Control session. agy deletes its session on the server
// as it exits, and logs only whether that worked, not a status.
const (
	AgyRemoteDeleted = "DELETED"
	AgyRemoteFailed  = "FAILED"
)

// agyRemoteLogKept is how long a command's log stays: agy (1.6.4) was not seen to remove one that it
// did not name itself.
const agyRemoteLogKept = 14 * 24 * time.Hour

const agyRemoteLogPrefix = "cli-qits-"

var (
	agyCommandID         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
	agyRemoteConnection  = regexp.MustCompile(`\[remote-control-([0-9a-f-]{36})-v\d+\]`)
	agyRemoteDeletedLine = regexp.MustCompile(`\[RemoteControl\] Deleted session instance ([0-9a-f-]{36})`)
	agyRemoteFailedLine  = regexp.MustCompile(`\[RemoteControl\] Failed to delete session instance ([0-9a-f-]{36})`)
)

// agyRemoteLogName is the file name of the log of an Antigravity command with Remote Control. False
// for an id that is no safe file name.
func agyRemoteLogName(commandID string) (string, bool) {
	return agyRemoteLogPrefix + commandID + ".log", agyCommandID.MatchString(commandID)
}

// AgyRemoteControlOutcome reads what became of the Remote Control session of an Antigravity command
// from its log. False when there is no log, or no session was ever opened.
func AgyRemoteControlOutcome(claudeMount, commandID string) (RemoteControlOutcome, bool) {
	name, ok := agyRemoteLogName(commandID)
	if !ok {
		return RemoteControlOutcome{}, false
	}
	f, err := os.Open(filepath.Join(configDirFor(claudeMount, apigen.AgentTypeAgy), "log", name))
	if err != nil {
		return RemoteControlOutcome{}, false
	}
	defer func() { _ = f.Close() }()
	outcome := RemoteControlOutcome{Archive: NoArchive}
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if m := agyRemoteConnection.FindStringSubmatch(line); m != nil && m[1] != outcome.Session {
			outcome = RemoteControlOutcome{Session: m[1], Archive: NoArchive}
		}
		if m := agyRemoteDeletedLine.FindStringSubmatch(line); m != nil {
			outcome = RemoteControlOutcome{Session: m[1], Archive: AgyRemoteDeleted}
		} else if m := agyRemoteFailedLine.FindStringSubmatch(line); m != nil {
			outcome = RemoteControlOutcome{Session: m[1], Archive: AgyRemoteFailed}
		}
		if err != nil {
			return outcome, errors.Is(err, io.EOF) && outcome.Session != ""
		}
	}
}

// PruneAgyRemoteControlLogs removes the logs that are older than agyRemoteLogKept.
func PruneAgyRemoteControlLogs(claudeMount string, now time.Time) {
	dir := filepath.Join(configDirFor(claudeMount, apigen.AgentTypeAgy), "log")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), agyRemoteLogPrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > agyRemoteLogKept {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
