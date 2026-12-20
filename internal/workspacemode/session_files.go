package workspacemode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// SessionFileStagingSuffix is appended to a file while its chunks are staged.
// Not .jsonl so Claude never lists a partial restore.
const SessionFileStagingSuffix = ".restoring"

var sessionFileSafePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
var nonAlnumPattern = regexp.MustCompile(`[^A-Za-z0-9]`)

// SessionFileWritten reports the result of a SessionFiles.Write call.
type SessionFileWritten struct {
	Size     int64
	Restored bool
}

// OffsetMismatchError indicates an uploaded chunk's offset does not match the
// staged byte count.
type OffsetMismatchError struct {
	Size int64
}

func (e *OffsetMismatchError) Error() string {
	return fmt.Sprintf("The restore holds %d bytes of that file; send from there", e.Size)
}

// SessionFiles manages Claude session files on the shared credential volume and
// atomically stages/restores evicted transcripts (qits-2088).
//
// 1:1 port of Java's SessionFiles.
type SessionFiles struct {
	claudeMount string
}

// NewSessionFiles constructs a SessionFiles manager rooted at claudeMount.
func NewSessionFiles(claudeMount string) *SessionFiles {
	return &SessionFiles{claudeMount: claudeMount}
}

// MainFile returns <mount>/.claude/projects/<escaped directory>/<session>.jsonl,
// or ("", false) when no credential volume is configured or session is invalid.
func (s *SessionFiles) MainFile(directory, session string) (string, bool) {
	if strings.TrimSpace(s.claudeMount) == "" ||
		session == "" ||
		!sessionFileSafePattern.MatchString(session) {
		return "", false
	}
	escaped := nonAlnumPattern.ReplaceAllString(directory, "-")
	return filepath.Join(s.claudeMount, ".claude", "projects", escaped, session+".jsonl"), true
}

// Write appends one chunk of a session file to <target>.restoring and atomically
// moves it into place when last is true. Existing target files (including symlinks)
// are never overwritten and return restored=false.
func (s *SessionFiles) Write(
	directory, session, file string,
	offset int64,
	data string,
	last bool,
) (SessionFileWritten, error) {
	if !ValidSessionID(session) || !ValidTranscriptFile(file) {
		return SessionFileWritten{}, fmt.Errorf("Not a session file: %s %s", session, file)
	}
	if offset < 0 {
		return SessionFileWritten{}, errors.New("offset must not be negative")
	}
	mainPath, ok := s.MainFile(directory, session)
	if !ok {
		return SessionFileWritten{}, errors.New("No credential volume to restore to")
	}
	var target string
	if file == TranscriptMain {
		target = mainPath
	} else {
		rel := strings.TrimPrefix(file, TranscriptSubagents+"/")
		target = filepath.Join(filepath.Dir(mainPath), session, TranscriptSubagents, rel)
	}
	staging := target + SessionFileStagingSuffix

	if info, err := os.Lstat(target); err == nil {
		_ = os.Remove(staging)
		size := int64(0)
		if info.Mode().IsRegular() {
			size = info.Size()
		}
		return SessionFileWritten{Size: size, Restored: false}, nil
	} else if !os.IsNotExist(err) {
		return SessionFileWritten{}, err
	}

	var held int64
	if info, err := os.Lstat(staging); err == nil && info.Mode().IsRegular() {
		held = info.Size()
	}
	if offset != 0 && offset != held {
		return SessionFileWritten{}, &OffsetMismatchError{Size: held}
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return SessionFileWritten{}, err
	}

	var flags int
	if offset == 0 {
		if err := os.Remove(staging); err != nil && !os.IsNotExist(err) {
			return SessionFileWritten{}, err
		}
		flags = os.O_CREATE | os.O_EXCL | os.O_WRONLY | syscall.O_NOFOLLOW
		held = 0
	} else {
		flags = os.O_WRONLY | os.O_APPEND | syscall.O_NOFOLLOW
	}
	f, err := os.OpenFile(staging, flags, 0o644)
	if err != nil {
		return SessionFileWritten{}, err
	}
	payload := []byte(data)
	n, writeErr := f.Write(payload)
	closeErr := f.Close()
	if writeErr != nil {
		return SessionFileWritten{}, writeErr
	}
	if closeErr != nil {
		return SessionFileWritten{}, closeErr
	}
	size := held + int64(n)
	if !last {
		return SessionFileWritten{Size: size, Restored: false}, nil
	}
	if err := os.Rename(staging, target); err != nil {
		return SessionFileWritten{}, err
	}
	return SessionFileWritten{Size: size, Restored: true}, nil
}
