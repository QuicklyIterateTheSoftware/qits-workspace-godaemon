package codingagents

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// ArchiveAgyConversation marks an Antigravity conversation as archived in its
// annotations/<sessionID>.pbtxt file under the shared session mount so finished
// or rotated agent sessions do not accumulate unarchived in the Antigravity UI.
//
// Safe to call when the conversation has no annotations file yet, and idempotent
// when it is already marked archived:true.
func ArchiveAgyConversation(claudeMount, sessionID string, now time.Time) error {
	if claudeMount == "" || !isSafeAgySessionID(sessionID) {
		return nil
	}
	return archiveAgyAnnotation(configDirFor(claudeMount, apigen.AgentTypeAgy), sessionID, now)
}

// ArchiveAgyConversationForAgent marks an Antigravity conversation as archived in the
// agent's isolated state directory (agents/<agentID>/annotations/<sessionID>.pbtxt),
// and also updates the legacy shared annotations/<sessionID>.pbtxt when present.
func ArchiveAgyConversationForAgent(claudeMount, agentID, sessionID string, now time.Time) error {
	if claudeMount == "" || !isSafeAgySessionID(sessionID) {
		return nil
	}
	stateDir := AgyAgentStateDir(claudeMount, agentID)
	if stateDir == "" {
		return archiveAgyAnnotation(configDirFor(claudeMount, apigen.AgentTypeAgy), sessionID, now)
	}
	if err := archiveAgyAnnotation(stateDir, sessionID, now); err != nil {
		return err
	}
	legacyBase := configDirFor(claudeMount, apigen.AgentTypeAgy)
	legacyPath := filepath.Join(legacyBase, "annotations", sessionID+".pbtxt")
	if _, err := os.Stat(legacyPath); err == nil {
		return archiveAgyAnnotation(legacyBase, sessionID, now)
	}
	return nil
}

func archiveAgyAnnotation(baseDir, sessionID string, now time.Time) error {
	dir := filepath.Join(baseDir, "annotations")
	path := filepath.Join(dir, sessionID+".pbtxt")

	var existing string
	raw, err := os.ReadFile(path)
	if err == nil {
		existing = string(raw)
	} else if !os.IsNotExist(err) {
		return err
	}

	updated, changed := setPbtxtArchived(existing, now)
	if !changed {
		return nil
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".archive-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(updated); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func isSafeAgySessionID(id string) bool {
	if id == "" || strings.Contains(id, "..") {
		return false
	}
	return agyCommandID.MatchString(id)
}

// setPbtxtArchived sets top-level archived:true and archival_status_timestamp in a
// protobuf text-format ConversationAnnotations document without disturbing quoted
// string fields (such as title) or other annotations. Returns (content, false) if
// top-level archived:true is already present.
func setPbtxtArchived(text string, now time.Time) (string, bool) {
	if now.IsZero() {
		now = time.Now()
	}
	utc := now.UTC()

	var kept strings.Builder
	alreadyArchived := false

	i := 0
	n := len(text)
	for i < n {
		// Skip whitespace and comments between top-level fields.
		wsStart := i
		for i < n {
			if unicode.IsSpace(rune(text[i])) || text[i] == ',' || text[i] == ';' {
				i++
				continue
			}
			if text[i] == '#' {
				for i < n && text[i] != '\n' {
					i++
				}
				continue
			}
			break
		}
		if i >= n {
			break
		}

		// Read top-level field name.
		fieldStart := i
		for i < n && (isIdentByte(text[i])) {
			i++
		}
		fieldName := text[fieldStart:i]
		if fieldName == "" {
			// Unrecognized token; preserve the remainder verbatim so we never corrupt unknown text.
			kept.WriteString(text[wsStart:])
			break
		}

		// Optional whitespace + optional ':' before value.
		for i < n && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i < n && text[i] == ':' {
			i++
		}
		for i < n && (text[i] == ' ' || text[i] == '\t') {
			i++
		}

		// Read field value (message block, bracketed list, quoted string(s), or bare scalar).
		valStart := i
		i = scanPbtxtValue(text, i)
		val := strings.TrimSpace(text[valStart:i])

		if fieldName == "archived" {
			if val == "true" {
				alreadyArchived = true
			}
			continue
		}
		if fieldName == "archival_status_timestamp" {
			continue
		}

		if kept.Len() > 0 {
			kept.WriteString("  ")
		}
		kept.WriteString(strings.TrimSpace(text[fieldStart:i]))
	}

	if alreadyArchived {
		return text, false
	}

	if kept.Len() > 0 {
		kept.WriteString("  ")
	}
	fmt.Fprintf(&kept, "archived:true  archival_status_timestamp:{seconds:%d  nanos:%d}\n", utc.Unix(), utc.Nanosecond())
	return kept.String(), true
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// scanPbtxtValue advances past a single protobuf text-format field value starting at i.
func scanPbtxtValue(s string, i int) int {
	n := len(s)
	if i >= n {
		return i
	}
	switch s[i] {
	case '{', '<':
		return scanBalanced(s, i, s[i])
	case '[':
		return scanBalanced(s, i, '[')
	case '"', '\'':
		// Protobuf text format allows adjacent concatenated string literals.
		for i < n && (s[i] == '"' || s[i] == '\'') {
			i = scanQuoted(s, i)
			j := i
			for j < n && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			if j < n && (s[j] == '"' || s[j] == '\'') {
				i = j
				continue
			}
			break
		}
		return i
	default:
		for i < n && !unicode.IsSpace(rune(s[i])) && s[i] != ',' && s[i] != ';' && s[i] != '#' {
			i++
		}
		return i
	}
}

func scanQuoted(s string, i int) int {
	quote := s[i]
	i++
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == quote {
			return i + 1
		}
		i++
	}
	return len(s)
}

func scanBalanced(s string, i int, open byte) int {
	var closeCh byte
	switch open {
	case '{':
		closeCh = '}'
	case '<':
		closeCh = '>'
	case '[':
		closeCh = ']'
	}
	depth := 0
	for i < len(s) {
		switch s[i] {
		case '"', '\'':
			i = scanQuoted(s, i)
			continue
		case open:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
		i++
	}
	return len(s)
}
