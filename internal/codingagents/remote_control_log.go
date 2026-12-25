package codingagents

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// NoArchive indicates a Remote Control log exists but recorded no archive attempt.
const NoArchive = "NONE"

// RemoteControlBridgeMarkers are the line prefixes retained by CompactRemoteControlLog.
var RemoteControlBridgeMarkers = []string{
	"[remote-bridge]",
	"[code-session]",
	"[bridge:repl]",
	"[bridge]",
}

var (
	remoteSessionPattern = regexp.MustCompile(`(?:Created session |\[code-session] Archive |teardown for session=)(cse_[A-Za-z0-9_]+)`)
	remoteArchivePattern = regexp.MustCompile(`\[code-session] Archive cse_[A-Za-z0-9_]+ status=([^\s)]+)|Torn down \(archive=([^\s)]+)\)`)
)

// RemoteControlOutcome summarizes what a Remote Control debug log reported at exit.
type RemoteControlOutcome struct {
	Session string
	Archive string
}

// Archived reports whether the harness closed its remote session: Claude Code archives it, with the
// status 200, and Antigravity deletes it.
func (o RemoteControlOutcome) Archived() bool {
	return o.Archive == "200" || o.Archive == AgyRemoteDeleted
}

// ResolveRemoteControlLog resolves <configDir>/projects/<escaped-cwd>/<sessionID>.remote.log.
func ResolveRemoteControlLog(configDir, cwd, sessionID string) string {
	if cwd == "" {
		cwd = ContainerCwd
	}
	return filepath.Join(configDir, RemoteControlLogPath(cwd, sessionID))
}

// ReadRemoteControlLog parses file for the last cse_* session id and archive status.
// Returns (zero, false) if the file does not exist or cannot be read.
func ReadRemoteControlLog(file string) (RemoteControlOutcome, bool) {
	if strings.TrimSpace(file) == "" {
		return RemoteControlOutcome{}, false
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return RemoteControlOutcome{}, false
	}
	f, err := os.Open(file)
	if err != nil {
		return RemoteControlOutcome{}, false
	}
	defer func() { _ = f.Close() }()

	outcome := RemoteControlOutcome{Archive: NoArchive}
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			for _, m := range remoteSessionPattern.FindAllStringSubmatch(line, -1) {
				if len(m) >= 2 && m[1] != "" {
					outcome.Session = m[1]
				}
			}
			for _, m := range remoteArchivePattern.FindAllStringSubmatch(line, -1) {
				if len(m) >= 3 {
					if m[1] != "" {
						outcome.Archive = m[1]
					} else if m[2] != "" {
						outcome.Archive = m[2]
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return outcome, true
}

// CompactRemoteControlLog rewrites file atomically in place keeping only lines
// matching RemoteControlBridgeMarkers. Safe to call after harness exit; never errors.
func CompactRemoteControlLog(file string) bool {
	if strings.TrimSpace(file) == "" {
		return false
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	src, err := os.Open(file)
	if err != nil {
		return false
	}
	dir := filepath.Dir(file)
	tmp, err := os.CreateTemp(dir, filepath.Base(file)+".compacting*")
	if err != nil {
		_ = src.Close()
		return false
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = src.Close()
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	writer := bufio.NewWriter(tmp)
	reader := bufio.NewReaderSize(src, 64*1024)
	for {
		line, readErr := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if len(trimmed) > 0 && isBridgeLine(trimmed) {
			if _, werr := writer.WriteString(trimmed + "\n"); werr != nil {
				cleanup()
				return false
			}
		}
		if readErr != nil {
			break
		}
	}
	if err := writer.Flush(); err != nil {
		cleanup()
		return false
	}
	if err := tmp.Close(); err != nil {
		_ = src.Close()
		_ = os.Remove(tmpPath)
		return false
	}
	_ = src.Close()
	if err := os.Rename(tmpPath, file); err != nil {
		_ = os.Remove(tmpPath)
		return false
	}
	return true
}

func isBridgeLine(line string) bool {
	for _, marker := range RemoteControlBridgeMarkers {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}
