package workspacemode

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// TranscriptShipper defaults matching Java's TranscriptShipper.
const (
	DefaultTranscriptMaxChunkBytes = 128 * 1024
	DefaultTranscriptPollBudget    = int64(2 * 1024 * 1024)
	TranscriptEndedLinger          = 5 * time.Minute
	TranscriptEndedRetention       = 24 * time.Hour
)

type transcriptCursor struct {
	path          string
	position      int64
	fresh         bool
	hasLastResync bool
	lastResync    int64
	shrunkLogged  bool
	malformedLog  bool
}

type transcriptSession struct {
	sessionID string
	main      string
	subagents string
	files     map[string]*transcriptCursor
	fileOrder []string
	agentID   string
	commandID string
	hasEnded  bool
	endedAt   int64
}

func newTranscriptSession(sessionID, mainPath string) *transcriptSession {
	base := strings.TrimSuffix(filepath.Base(mainPath), ".jsonl")
	subagents := filepath.Join(filepath.Dir(mainPath), base, TranscriptSubagents)
	return &transcriptSession{
		sessionID: sessionID,
		main:      mainPath,
		subagents: subagents,
		files:     map[string]*transcriptCursor{TranscriptMain: {path: mainPath, fresh: true}},
		fileOrder: []string{TranscriptMain},
	}
}

func (s *transcriptSession) end(nowMS int64) {
	if !s.hasEnded {
		s.hasEnded = true
		s.endedAt = nowMS
	}
}

func (s *transcriptSession) cursor(file string) *transcriptCursor {
	if c, ok := s.files[file]; ok {
		return c
	}
	if !strings.HasPrefix(file, TranscriptSubagents+"/") {
		return nil
	}
	name := strings.TrimPrefix(file, TranscriptSubagents+"/")
	path := filepath.Join(s.subagents, name)
	for _, child := range codingagents.AgySubagentsOf(s.main) {
		if file == agySidechainFile(child.ID) {
			path = child.Transcript
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	c := &transcriptCursor{path: path, fresh: true}
	s.files[file] = c
	s.fileOrder = append(s.fileOrder, file)
	return c
}

// agySidechainFile is the name an Antigravity subagent's transcript ships under: Claude's layout,
// which the host stores.
func agySidechainFile(id string) string {
	return TranscriptSubagents + "/agent-" + id + ".jsonl"
}

func (s *transcriptSession) discoverSidechains() {
	for _, child := range codingagents.AgySubagentsOf(s.main) {
		if file := agySidechainFile(child.ID); ValidTranscriptFile(file) {
			s.cursor(file)
		}
	}
	info, err := os.Lstat(s.subagents)
	if err != nil || !info.Mode().IsDir() {
		return
	}
	entries, err := os.ReadDir(s.subagents)
	if err != nil {
		return
	}
	var found []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		file := TranscriptSubagents + "/" + name
		if !ValidTranscriptFile(file) {
			continue
		}
		if _, known := s.files[file]; known {
			continue
		}
		fi, lerr := os.Lstat(filepath.Join(s.subagents, name))
		if lerr != nil || !fi.Mode().IsRegular() {
			continue
		}
		found = append(found, file)
	}
	sort.Strings(found)
	for _, file := range found {
		s.cursor(file)
	}
}

func (s *transcriptSession) drained() bool {
	for _, file := range s.fileOrder {
		c := s.files[file]
		if c.position < transcriptSizeOf(c.path) {
			return false
		}
	}
	return true
}

// TranscriptShipper ships agent session transcripts (main and subagent sidechains)
// as whole-line offset-checked TranscriptChunk frames over the control socket.
//
// 1:1 port of Java's TranscriptShipper (qits-1752).
type TranscriptShipper struct {
	send            func(TranscriptChunk) bool
	clockMS         func() int64
	roots           []string
	maxChunkBytes   int
	pollBudgetBytes int64
	logger          *slog.Logger
	redactor        *redact.Redactor

	mu           sync.Mutex
	sessions     map[string]*transcriptSession
	sessionOrder []string
}

// NewTranscriptShipper constructs a TranscriptShipper with default chunk/budget sizes.
func NewTranscriptShipper(
	send func(TranscriptChunk) bool,
	clockMS func() int64,
	roots []string,
) *TranscriptShipper {
	return NewTranscriptShipperWithLimits(
		send,
		clockMS,
		roots,
		DefaultTranscriptMaxChunkBytes,
		DefaultTranscriptPollBudget,
	)
}

// NewTranscriptShipperWithLimits constructs a TranscriptShipper with explicit chunk and poll limits.
func NewTranscriptShipperWithLimits(
	send func(TranscriptChunk) bool,
	clockMS func() int64,
	roots []string,
	maxChunkBytes int,
	pollBudgetBytes int64,
) *TranscriptShipper {
	if maxChunkBytes < 4 {
		maxChunkBytes = 4
	}
	if send == nil {
		send = func(TranscriptChunk) bool { return false }
	}
	if clockMS == nil {
		clockMS = func() int64 { return time.Now().UnixMilli() }
	}
	normRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		normRoots = append(normRoots, resolveExistingPath(filepath.Clean(abs)))
	}
	return &TranscriptShipper{
		send:            send,
		clockMS:         clockMS,
		roots:           normRoots,
		maxChunkBytes:   maxChunkBytes,
		pollBudgetBytes: pollBudgetBytes,
		logger:          slog.Default(),
		sessions:        make(map[string]*transcriptSession),
	}
}

// SetLogger overrides the logger used by TranscriptShipper.
func (ts *TranscriptShipper) SetLogger(logger *slog.Logger) {
	if logger != nil {
		ts.mu.Lock()
		ts.logger = logger
		ts.mu.Unlock()
	}
}

// SetRedactor sets the redactor that masks credentials in shipped data
// (qits-4720). Without one, platform tokens are still masked.
func (ts *TranscriptShipper) SetRedactor(redactor *redact.Redactor) {
	ts.mu.Lock()
	ts.redactor = redactor
	ts.mu.Unlock()
}

// Observe learns a session and its transcript path from a tagged AgentActivity frame.
// Returns true when the caller should poll promptly (Stop or ENDED).
func (ts *TranscriptShipper) Observe(activity AgentActivity) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	sessionID := V(activity.SessionID)
	if !ValidSessionID(sessionID) {
		return false
	}
	ended := V(activity.State) == StateEnded
	sess := ts.sessions[sessionID]
	mainPath := ts.validateTranscriptPath(V(activity.TranscriptPath))
	if mainPath != "" && (sess == nil || sess.main != mainPath) {
		if sess != nil {
			ts.logger.Info("transcript moved; shipping from 0", "sessionId", sessionID, "path", mainPath)
		} else {
			ts.sessionOrder = append(ts.sessionOrder, sessionID)
		}
		sess = newTranscriptSession(sessionID, mainPath)
		ts.sessions[sessionID] = sess
	}
	if sess == nil {
		return false
	}
	if activity.CommandID != nil {
		sess.commandID = *activity.CommandID
	}
	if activity.AgentID != nil {
		sess.agentID = *activity.AgentID
	}
	if ended {
		sess.end(ts.clockMS())
	} else {
		sess.hasEnded = false
		sess.endedAt = 0
	}
	return ended || V(activity.HookEvent) == "Stop"
}

// CommandEnded marks every session belonging to commandID as ended.
func (ts *TranscriptShipper) CommandEnded(commandID string) {
	if commandID == "" {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	now := ts.clockMS()
	for _, sess := range ts.sessions {
		if sess.commandID == commandID {
			sess.end(now)
		}
	}
}

// Resync moves a file's cursor to the size reported by the host, ignoring stale
// resyncs within a single connection and clamping to the local file size.
func (ts *TranscriptShipper) Resync(resync TranscriptResync) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	sessionID := V(resync.SessionID)
	file := V(resync.File)
	sess, ok := ts.sessions[sessionID]
	if !ok {
		ts.logger.Debug("resync for unknown transcript session ignored", "sessionId", sessionID)
		return
	}
	cursor := sess.cursor(file)
	if cursor == nil {
		ts.logger.Debug("resync for missing transcript file ignored", "sessionId", sessionID, "file", file)
		return
	}
	if cursor.hasLastResync && resync.Size <= cursor.lastResync {
		return
	}
	local := transcriptSizeOf(cursor.path)
	if resync.Size > local {
		ts.logger.Warn("host transcript exceeds local file; clamping to EOF", "reason", daemonlog.TranscriptBehind,
			"sessionId", sessionID, "file", file, "hostSize", resync.Size, "localSize", local)
		cursor.position = local
		return
	}
	cursor.position = resync.Size
	cursor.lastResync = resync.Size
	cursor.hasLastResync = true
}

// Connected marks every cursor fresh (one chunk per poll until resync) and
// clears remembered resync sizes after a (re)connect.
func (ts *TranscriptShipper) Connected() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, sess := range ts.sessions {
		for _, c := range sess.files {
			c.fresh = true
			c.hasLastResync = false
			c.lastResync = 0
		}
	}
}

// Poll ships new whole-line chunks across all known sessions up to the poll budget
// and evicts ended sessions past linger/retention windows.
func (ts *TranscriptShipper) Poll() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	now := ts.clockMS()
	budget := ts.pollBudgetBytes
	open := true
	for _, sid := range ts.sessionOrder {
		if !open || budget <= 0 {
			break
		}
		sess := ts.sessions[sid]
		sess.discoverSidechains()
		for _, file := range sess.fileOrder {
			if !ts.shipFileLocked(sess, file, sess.files[file], &budget) {
				open = false
				break
			}
		}
	}
	ts.evictLocked(now)
}

// SessionCount returns the number of tracked sessions.
func (ts *TranscriptShipper) SessionCount() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.sessions)
}

func (ts *TranscriptShipper) shipFileLocked(
	sess *transcriptSession,
	file string,
	cursor *transcriptCursor,
	budget *int64,
) bool {
	once := cursor.fresh
	cursor.fresh = false
	size := transcriptSizeOf(cursor.path)
	if cursor.position > size {
		if !cursor.shrunkLogged {
			ts.logger.Warn("transcript shrank below shipped offset; waiting for growth", "reason", daemonlog.TranscriptBehind,
				"sessionId", sess.sessionID, "file", file, "position", cursor.position, "size", size)
			cursor.shrunkLogged = true
		}
		return true
	}
	for cursor.position < size && *budget > 0 {
		slice, err := ts.nextSlice(cursor.path, cursor.position, size)
		if err != nil {
			ts.logger.Debug("could not read transcript", "path", cursor.path, "err", err)
			return true
		}
		if slice == nil {
			return true
		}
		slice = ts.holdBackPartialSecret(slice)
		var agentID *string
		if sess.agentID != "" {
			agentID = S(sess.agentID)
		}
		// Redaction is length-preserving, so Offset and the cursor stay on raw bytes.
		data := ts.redactor.String(decodeUTF8(slice, cursor, ts.logger))
		chunk := TranscriptChunk{
			AgentID:   agentID,
			CommandID: S(sess.commandID),
			SessionID: S(sess.sessionID),
			File:      S(file),
			Offset:    cursor.position,
			Data:      data,
		}
		if !ts.send(chunk) {
			return false
		}
		cursor.position += int64(len(slice))
		*budget -= int64(len(slice))
		if once {
			return true
		}
	}
	return true
}

func (ts *TranscriptShipper) nextSlice(path string, position, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	length := int(min(int64(ts.maxChunkBytes)+1, size-position))
	buf := make([]byte, length)
	n, err := io.ReadFull(io.NewSectionReader(f, position, int64(length)), buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	buf = buf[:n]
	window := min(n, ts.maxChunkBytes)
	for i := window - 1; i >= 0; i-- {
		if buf[i] == '\n' {
			return buf[:i+1], nil
		}
	}
	if n <= ts.maxChunkBytes || !hasNewlineFrom(f, position+int64(ts.maxChunkBytes), size) {
		return nil, nil
	}
	cut := ts.maxChunkBytes
	for cut > 0 && (buf[cut]&0xC0) == 0x80 {
		cut--
	}
	if cut == 0 {
		cut = ts.maxChunkBytes
	}
	return buf[:cut], nil
}

// holdBackPartialSecret shortens a slice cut mid-line so that a token or
// secret straddling the cut ships whole (and masked) in the next chunk.
func (ts *TranscriptShipper) holdBackPartialSecret(slice []byte) []byte {
	if len(slice) == 0 || slice[len(slice)-1] == '\n' {
		return slice
	}
	hold := ts.redactor.TrailingPartial(slice)
	if hold <= 0 || hold >= len(slice) {
		return slice
	}
	return slice[:len(slice)-hold]
}

func hasNewlineFrom(f *os.File, from, size int64) bool {
	block := make([]byte, 64*1024)
	for at := from; at < size; {
		toRead := int64(len(block))
		if size-at < toRead {
			toRead = size - at
		}
		n, err := f.ReadAt(block[:toRead], at)
		if n > 0 && bytes.IndexByte(block[:n], '\n') >= 0 {
			return true
		}
		if n <= 0 || err != nil {
			return false
		}
		at += int64(n)
	}
	return false
}

func decodeUTF8(b []byte, cursor *transcriptCursor, logger *slog.Logger) string {
	if utf8.Valid(b) {
		return string(b)
	}
	if !cursor.malformedLog {
		logger.Warn("transcript is not valid UTF-8; shipping with replacements", "reason", daemonlog.InvalidText, "path", cursor.path)
		cursor.malformedLog = true
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

func (ts *TranscriptShipper) evictLocked(nowMS int64) {
	kept := ts.sessionOrder[:0]
	for _, sid := range ts.sessionOrder {
		sess := ts.sessions[sid]
		if !sess.hasEnded {
			kept = append(kept, sid)
			continue
		}
		elapsed := nowMS - sess.endedAt
		if elapsed >= TranscriptEndedRetention.Milliseconds() {
			if !sess.drained() {
				ts.logger.Warn("forgetting ended transcript session with unshipped bytes", "reason", daemonlog.TranscriptUnfinished, "sessionId", sid)
			}
			delete(ts.sessions, sid)
			continue
		}
		if elapsed >= TranscriptEndedLinger.Milliseconds() && sess.drained() {
			delete(ts.sessions, sid)
			continue
		}
		kept = append(kept, sid)
	}
	ts.sessionOrder = kept
}

func (ts *TranscriptShipper) validateTranscriptPath(reported string) string {
	if isJavaBlank(reported) {
		return ""
	}
	if !filepath.IsAbs(reported) {
		return ""
	}
	cleaned := filepath.Clean(reported)
	if !strings.HasSuffix(filepath.Base(cleaned), ".jsonl") {
		return ""
	}
	resolved := resolveExistingPath(cleaned)
	for _, root := range ts.roots {
		if resolved != root && strings.HasPrefix(resolved, root+string(filepath.Separator)) {
			return resolved
		}
	}
	ts.logger.Debug("transcript path outside harness config directories; not shipped", "path", cleaned, "resolved", resolved)
	return ""
}

// resolveExistingPath resolves symlinks in path, walking up to the deepest existing ancestor when
// the target file itself does not yet exist (e.g. SessionStart reported before first write).
func resolveExistingPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	cur := path
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(path)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func transcriptSizeOf(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
