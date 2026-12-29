package workspacemode

import (
	"bytes"
	"io"
	"log/slog"
	"math"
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

// TranscriptShipper defaults.
const (
	DefaultTranscriptMaxChunkBytes = 128 * 1024
	// DefaultTranscriptPollBudget is the most data sent in one transcriptBudgetPeriod, over all files.
	DefaultTranscriptPollBudget = int64(2 * 1024 * 1024)
	TranscriptEndedLinger       = 5 * time.Minute
	TranscriptEndedRetention    = 24 * time.Hour
)

const (
	// transcriptAskOffset is the offset of a question: no file ends there, so the host appends nothing and
	// answers with the size it holds. Every host does, it is its answer to a chunk at a wrong offset.
	transcriptAskOffset = math.MaxInt64
	// transcriptWindow is how much of one file is sent before the host must have confirmed it.
	transcriptWindow = int64(1024 * 1024)
	// transcriptBudgetPeriod is the time the poll budget is for, however often Poll is called.
	transcriptBudgetPeriod = 3 * time.Second
	// transcriptAskWait is how long an answer is waited for before the question is repeated. It doubles up
	// to transcriptAskMaxWait. Without an answer nothing but the question is ever sent.
	transcriptAskWait    = 5 * time.Second
	transcriptAskMaxWait = 5 * time.Minute
	// transcriptConfirmAfter is how long a file rests before the host is asked whether it has the end of it.
	transcriptConfirmAfter = 30 * time.Second
	// transcriptMaxAnswers is how many answers of the host may wait for the shipper. Each open question has one,
	// so an honest host stays below it; the question of a dropped answer is repeated.
	transcriptMaxAnswers = 16 * 1024
)

// transcriptCursor is what the daemon knows of one file at the host. Data is sent only from a known
// position and never while a question is open, so a lost, late or repeated answer cannot start a flood.
type transcriptCursor struct {
	path string
	// known tells that position comes from the host's word.
	known bool
	// position is the next byte to send, confirmed the size the host last named.
	position, confirmed int64
	sentAt              int64

	// asking: a question is open since askedAt, and is repeated after wait.
	asking        bool
	askedAt, wait int64
	repeated      bool
	// doubted: the host named less than was sent. That may be an old answer, so the question is asked again
	// once no answer has come for wait. The answer to that one is sure, and is gone back to.
	doubted, sure bool

	shrunkLogged bool
	malformedLog bool
}

// setHeld takes size as what the host holds, and closes the question.
func (c *transcriptCursor) setHeld(size int64) {
	c.known, c.position, c.confirmed = true, size, size
	if !c.repeated {
		c.wait = 0
	}
	// After a repeated question wait stays long: the answers to the others are still to come.
	c.asking, c.repeated, c.doubted, c.sure = false, false, false, false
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
		files:     map[string]*transcriptCursor{TranscriptMain: {path: mainPath}},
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
	c := &transcriptCursor{path: path}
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
		if size := transcriptSizeOf(c.path); size > 0 && (!c.known || c.confirmed < size) {
			return false
		}
	}
	return true
}

// transcriptInbox is what the control socket leaves for the shipper. Its lock is held for a moment only, never
// while files are read or frames sent, so the reader of the socket does not wait behind a Poll (qits-5659).
type transcriptInbox struct {
	mu sync.Mutex
	// reconnected: a new connection began before answers, which are all of that connection.
	reconnected bool
	// answers are in the order of their arrival. An old one taken for the newest would lead to wrong chunks.
	answers []TranscriptResync
	// due: a Poll was asked for. working: the one goroutine that does it, and takes the answers, runs.
	due, working bool
	// refused: a frame could not be sent, so there may be more to send once the queue of the socket is empty.
	// goOn: it is empty now.
	refused, goOn bool
	// renewal: a Poll follows when the used up budget is renewed.
	renewal bool
}

// TranscriptShipper ships agent session transcripts (main and subagent sidechains)
// as whole-line offset-checked TranscriptChunk frames over the control socket.
//
// The host answers a chunk only when its offset is not the size it holds (TranscriptResync). So the shipper
// asks for the size of each file before it sends any of it, and again after each transcriptWindow, with an
// empty chunk at transcriptAskOffset (qits-5659).
type TranscriptShipper struct {
	send            func(TranscriptChunk) bool
	clockMS         func() int64
	roots           []string
	maxChunkBytes   int
	pollBudgetBytes int64
	logger          *slog.Logger
	redactor        *redact.Redactor

	inbox transcriptInbox

	mu           sync.Mutex
	looks        int               // at the size of a file, for the tests
	rest         []transcriptReady // what the last Poll had still to send when a frame was refused
	budget       int64
	budgetSince  int64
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
		// Monotonic: a clock set back must not stop the questions.
		start := time.Now()
		clockMS = func() int64 { return start.UnixMilli() + time.Since(start).Milliseconds() }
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
		budget:          pollBudgetBytes,
		budgetSince:     clockMS(),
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
// Returns true when the caller should poll promptly (Stop, Interrupt, or ENDED).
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
			ts.logger.Info("transcript moved; asking the host for its size", "sessionId", sessionID, "path", mainPath)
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
	return ended || V(activity.HookEvent) == "Stop" || V(activity.HookEvent) == "Interrupt"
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

// Resync leaves the host's word on the size it holds of a file for the next TakeAnswers or Poll. It never waits.
func (ts *TranscriptShipper) Resync(resync TranscriptResync) {
	ts.inbox.mu.Lock()
	defer ts.inbox.mu.Unlock()
	if len(ts.inbox.answers) < transcriptMaxAnswers {
		ts.inbox.answers = append(ts.inbox.answers, resync)
	}
}

// Connected tells of a new connection. It must be called before the first Resync of that connection, and never
// waits. Answers of the old connection that were not taken yet count no more.
func (ts *TranscriptShipper) Connected() {
	ts.inbox.mu.Lock()
	defer ts.inbox.mu.Unlock()
	ts.inbox.reconnected, ts.inbox.answers = true, nil
}

// QueueEmpty tells that no frame waits for the line any more. When one was refused before, another goroutine goes
// on there. It never waits.
func (ts *TranscriptShipper) QueueEmpty() {
	ts.inbox.mu.Lock()
	refused := ts.inbox.refused
	ts.inbox.refused, ts.inbox.goOn = false, ts.inbox.goOn || refused
	ts.inbox.mu.Unlock()
	if refused {
		ts.workSoon(false)
	}
}

// PollSoon has a Poll done by another goroutine. Calls that come before it starts lead to one Poll.
func (ts *TranscriptShipper) PollSoon() { ts.workSoon(true) }

// TakeAnswersSoon has TakeAnswers done by another goroutine, once for all answers that came meanwhile.
func (ts *TranscriptShipper) TakeAnswersSoon() { ts.workSoon(false) }

func (ts *TranscriptShipper) workSoon(poll bool) {
	ts.inbox.mu.Lock()
	defer ts.inbox.mu.Unlock()
	ts.inbox.due = ts.inbox.due || poll
	if !ts.inbox.working {
		ts.inbox.working = true
		go ts.work()
	}
}

// work ends as soon as nothing is left to do.
func (ts *TranscriptShipper) work() {
	for {
		ts.inbox.mu.Lock()
		poll := ts.inbox.due
		ts.inbox.due = false
		if !poll && !ts.inbox.goOn && !ts.inbox.reconnected && len(ts.inbox.answers) == 0 {
			ts.inbox.working = false
			ts.inbox.mu.Unlock()
			return
		}
		ts.inbox.mu.Unlock()
		if poll {
			ts.Poll()
		} else {
			ts.TakeAnswers()
		}
		ts.pollAtRenewal()
	}
}

// pollAtRenewal has a Poll done as soon as a used up budget is renewed. The poll of the runtime comes in the same
// period, so it can be just too early and would leave out every other one.
func (ts *TranscriptShipper) pollAtRenewal() {
	ts.mu.Lock()
	usedUp, wait := ts.budget <= 0, ts.budgetSince+transcriptBudgetPeriod.Milliseconds()-ts.clockMS()
	ts.mu.Unlock()
	ts.inbox.mu.Lock()
	defer ts.inbox.mu.Unlock()
	if !usedUp || ts.inbox.renewal {
		return
	}
	ts.inbox.renewal = true
	time.AfterFunc(time.Duration(wait)*time.Millisecond, func() {
		ts.inbox.mu.Lock()
		ts.inbox.renewal = false
		ts.inbox.mu.Unlock()
		ts.PollSoon()
	})
}

// TakeAnswers applies the answers that wait, and polls once when they leave something to send now. Else it goes on
// with what was refused, without another look at every file.
func (ts *TranscriptShipper) TakeAnswers() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	now := ts.clockMS()
	more, goOn := ts.takeInboxLocked()
	switch {
	case more && (ts.budget > 0 || ts.budgetIsOverLocked(now)), goOn && len(ts.rest) == 0:
		ts.pollLocked(now)
	case goOn:
		ts.shipReadyLocked(ts.rest, now)
	}
}

// takeInboxLocked applies what waits. more: an answer leaves something to send. goOn: the queue is empty again
// after a frame was refused.
func (ts *TranscriptShipper) takeInboxLocked() (more, goOn bool) {
	ts.inbox.mu.Lock()
	reconnected, answers, goOn := ts.inbox.reconnected, ts.inbox.answers, ts.inbox.goOn
	ts.inbox.reconnected, ts.inbox.answers, ts.inbox.goOn = false, nil, false
	ts.inbox.mu.Unlock()
	if reconnected {
		ts.forgetConnectionLocked()
	}
	for _, answer := range answers {
		more = ts.resyncLocked(answer) || more
	}
	return more, goOn
}

// resyncLocked answers whether there is more to send of the file.
func (ts *TranscriptShipper) resyncLocked(resync TranscriptResync) bool {
	sessionID := V(resync.SessionID)
	file := V(resync.File)
	sess, ok := ts.sessions[sessionID]
	if !ok {
		ts.logger.Debug("resync for unknown transcript session ignored", "sessionId", sessionID)
		return false
	}
	cursor := sess.cursor(file)
	if cursor == nil {
		ts.logger.Debug("resync for missing transcript file ignored", "sessionId", sessionID, "file", file)
		return false
	}
	if cursor.known && resync.Size < cursor.position && !cursor.sure {
		cursor.asking, cursor.doubted = true, true
		cursor.askedAt = ts.clockMS()
		cursor.wait = max(cursor.wait, transcriptAskWait.Milliseconds())
		return false
	}
	local := transcriptSizeOf(cursor.path)
	if resync.Size > local && !cursor.shrunkLogged {
		ts.logger.Warn("host transcript exceeds local file; waiting for growth", "reason", daemonlog.TranscriptBehind,
			"sessionId", sessionID, "file", file, "hostSize", resync.Size, "localSize", local)
		cursor.shrunkLogged = true
	}
	cursor.setHeld(resync.Size)
	return resync.Size < local
}

// forgetConnectionLocked forgets the questions of the old connection and the position of each file with bytes
// the host has not confirmed: they may be lost with that connection.
func (ts *TranscriptShipper) forgetConnectionLocked() {
	for _, sess := range ts.sessions {
		for _, c := range sess.files {
			c.known = c.known && !c.asking && c.confirmed == c.position
			c.asking, c.repeated, c.doubted, c.sure, c.wait = false, false, false, false, 0
		}
	}
}

// transcriptReady is a file with bytes to send from a known position.
type transcriptReady struct {
	sess   *transcriptSession
	file   string
	cursor *transcriptCursor
	size   int64
}

// Poll takes the answers that wait, asks the host for the sizes that are not known, ships new whole-line chunks
// across all known sessions up to the budget, and evicts ended sessions past linger/retention windows. The file
// with the least to send goes first, so the new lines of a live session do not wait behind old files.
func (ts *TranscriptShipper) Poll() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.takeInboxLocked()
	ts.pollLocked(ts.clockMS())
}

func (ts *TranscriptShipper) budgetIsOverLocked(now int64) bool {
	return now-ts.budgetSince >= transcriptBudgetPeriod.Milliseconds()
}

// sendLocked sends a frame. When it is refused, QueueEmpty leads to the next try. That is noted before the
// queue is looked at, or it could become empty in between.
func (ts *TranscriptShipper) sendLocked(chunk TranscriptChunk) bool {
	ts.setRefused(true)
	if !ts.send(chunk) {
		return false
	}
	ts.setRefused(false)
	return true
}

func (ts *TranscriptShipper) setRefused(refused bool) {
	ts.inbox.mu.Lock()
	ts.inbox.refused = refused
	ts.inbox.mu.Unlock()
}

func (ts *TranscriptShipper) pollLocked(now int64) {
	if ts.budget == ts.pollBudgetBytes || ts.budgetIsOverLocked(now) {
		ts.budget, ts.budgetSince = ts.pollBudgetBytes, now
	}
	ts.shipLocked(now)
	ts.evictLocked(now)
}

func (ts *TranscriptShipper) shipLocked(now int64) {
	ts.rest = nil
	var ready []transcriptReady
	for _, sid := range ts.sessionOrder {
		sess := ts.sessions[sid]
		sess.discoverSidechains()
		for _, file := range sess.fileOrder {
			f := transcriptReady{sess: sess, file: file, cursor: sess.files[file]}
			f.size = transcriptSizeOf(f.cursor.path)
			ts.looks++
			if !ts.askLocked(f, now) {
				return
			}
			if !f.cursor.known || f.cursor.asking {
				continue
			}
			if f.cursor.position > f.size && !f.cursor.shrunkLogged {
				ts.logger.Warn("transcript shrank below shipped offset; waiting for growth", "reason", daemonlog.TranscriptBehind,
					"sessionId", sid, "file", file, "position", f.cursor.position, "size", f.size)
				f.cursor.shrunkLogged = true
			}
			if f.cursor.position < f.size {
				ready = append(ready, f)
			}
		}
	}
	sort.SliceStable(ready, func(i, j int) bool {
		return ready[i].size-ready[i].cursor.position < ready[j].size-ready[j].cursor.position
	})
	ts.shipReadyLocked(ready, now)
}

func (ts *TranscriptShipper) shipReadyLocked(ready []transcriptReady, now int64) {
	ts.rest = nil
	for i, f := range ready {
		// The files of a rest may have changed since they were looked at.
		if ts.sessions[f.sess.sessionID] != f.sess || !f.cursor.known || f.cursor.asking {
			continue
		}
		if !ts.shipFileLocked(f, now) || !ts.askLocked(f, now) {
			ts.rest = ready[i:]
			return
		}
	}
}

// askLocked asks the host for the size it holds of a file, when that is due. False when the frame could not
// be sent.
func (ts *TranscriptShipper) askLocked(f transcriptReady, now int64) bool {
	c := f.cursor
	if c.asking {
		if now-c.askedAt < c.wait {
			return true
		}
	} else {
		unconfirmed := c.position - c.confirmed
		switch {
		case !c.known && f.size > 0:
		case c.known && unconfirmed >= transcriptWindow:
		case c.known && unconfirmed > 0 && now-c.sentAt >= transcriptConfirmAfter.Milliseconds():
		default:
			return true
		}
	}
	if !ts.sendLocked(f.chunk(transcriptAskOffset, "")) {
		return false
	}
	switch {
	case !c.asking:
		c.asking = true
		c.wait = max(c.wait, transcriptAskWait.Milliseconds())
	case c.doubted:
		c.repeated, c.doubted, c.sure = true, false, true
	default:
		c.repeated = true
		c.wait = min(2*c.wait, transcriptAskMaxWait.Milliseconds())
	}
	c.askedAt = now
	return true
}

func (f transcriptReady) chunk(offset int64, data string) TranscriptChunk {
	var agentID *string
	if f.sess.agentID != "" {
		agentID = S(f.sess.agentID)
	}
	return TranscriptChunk{
		AgentID:   agentID,
		CommandID: S(f.sess.commandID),
		SessionID: S(f.sess.sessionID),
		File:      S(f.file),
		Offset:    offset,
		Data:      data,
	}
}

// SessionCount returns the number of tracked sessions.
func (ts *TranscriptShipper) SessionCount() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.sessions)
}

// shipFileLocked sends a file up to its window and the budget. False when a frame could not be sent.
func (ts *TranscriptShipper) shipFileLocked(f transcriptReady, now int64) bool {
	cursor := f.cursor
	for cursor.position < f.size && ts.budget > 0 && cursor.position-cursor.confirmed < transcriptWindow {
		slice, err := ts.nextSlice(cursor.path, cursor.position, f.size)
		if err != nil {
			ts.logger.Debug("could not read transcript", "path", cursor.path, "err", err)
			return true
		}
		if len(slice) == 0 {
			return true
		}
		slice = ts.holdBackPartialSecret(slice)
		// Redaction is length-preserving, so Offset and the cursor stay on raw bytes.
		data := ts.redactor.String(decodeUTF8(slice, cursor, ts.logger))
		if !ts.sendLocked(f.chunk(cursor.position, data)) {
			return false
		}
		cursor.position += int64(len(slice))
		cursor.sentAt = now
		ts.budget -= int64(len(slice))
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
			// A session of no agent, such as a sign-in terminal, is one the host never answers for.
			if !sess.drained() && sess.agentID != "" {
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
