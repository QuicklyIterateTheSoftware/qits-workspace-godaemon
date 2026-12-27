package commands

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

const (
	// DefaultRingCapacityBytes is the per-channel replay ring size (256 KiB),
	// matching Java's CommandSession.RING_CAPACITY_BYTES and ChatSession.RING_CAPACITY_BYTES.
	DefaultRingCapacityBytes = 256 * 1024

	// DefaultLogCapacity is the per-command line buffer limit, matching Java's
	// CommandLogBuffer.DEFAULT_CAPACITY.
	DefaultLogCapacity = 50_000

	// MaxLogChannelBytes bounds the text a command's log keeps of one channel. The channels are
	// bounded apart, so a long transcript does not push out the command's output, nor the other way.
	MaxLogChannelBytes = 16 << 20

	// MaxFinishedLogBytes is what the logs of all finished commands keep together. Above it, a log
	// loses all but the last DefaultRingCapacityBytes of each channel.
	MaxFinishedLogBytes = 2 * MaxLogChannelBytes
)

// RingChunk is a single chunk stored in a LogBuffer with its monotonic offset/sequence.
type RingChunk struct {
	Seq  int64
	Data []byte
}

// LogBufferSubscriber receives live chunks appended to a LogBuffer.
type LogBufferSubscriber struct {
	ch     chan RingChunk
	mu     sync.Mutex
	closed bool
}

// Ch returns the channel delivering live chunks. It is closed on Unsubscribe or
// when the subscriber is evicted for being too slow.
func (s *LogBufferSubscriber) Ch() <-chan RingChunk {
	return s.ch
}

func (s *LogBufferSubscriber) trySend(chunk RingChunk) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.ch <- chunk:
		return true
	default:
		// Slow subscriber: drop it rather than stalling the producer.
		s.closed = true
		close(s.ch)
		return false
	}
}

func (s *LogBufferSubscriber) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
}

// LogBuffer is a bounded 256 KiB replay ring buffer for one stream channel with
// monotonic sequence/offset tracking and non-blocking live subscriber fan-out.
// Safe for concurrent use.
type LogBuffer struct {
	mu           sync.Mutex
	capacity     int
	chunks       []RingChunk
	sizeBytes    int
	nextSeq      int64
	droppedBytes int64
	subscribers  map[*LogBufferSubscriber]struct{}
	subQueueSize int
}

// NewLogBuffer creates a LogBuffer with the given byte capacity (defaults to
// DefaultRingCapacityBytes when capacity <= 0).
func NewLogBuffer(capacity int) *LogBuffer {
	if capacity <= 0 {
		capacity = DefaultRingCapacityBytes
	}
	return &LogBuffer{
		capacity:     capacity,
		subscribers:  make(map[*LogBufferSubscriber]struct{}),
		subQueueSize: 256,
	}
}

// Append stores a copy of data in the ring buffer, evicting oldest chunks as
// needed to stay within capacity, and fans the chunk out non-blockingly to live
// subscribers. Returns the assigned sequence number.
func (b *LogBuffer) Append(data []byte) int64 {
	if len(data) == 0 {
		return b.NextSeq()
	}
	cp := make([]byte, len(data))
	copy(cp, data)

	b.mu.Lock()
	defer b.mu.Unlock()

	seq := b.nextSeq
	b.nextSeq++
	chunk := RingChunk{Seq: seq, Data: cp}
	b.chunks = append(b.chunks, chunk)
	b.sizeBytes += len(cp)
	for b.sizeBytes > b.capacity && len(b.chunks) > 1 {
		evicted := b.chunks[0]
		b.chunks = b.chunks[1:]
		b.sizeBytes -= len(evicted.Data)
		b.droppedBytes += int64(len(evicted.Data))
	}
	for sub := range b.subscribers {
		if !sub.trySend(chunk) {
			delete(b.subscribers, sub)
		}
	}
	return seq
}

// NextSeq returns the next sequence number that will be assigned.
func (b *LogBuffer) NextSeq() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.nextSeq
}

// Bytes returns the concatenated retained bytes (oldest first).
func (b *LogBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytesLocked()
}

func (b *LogBuffer) bytesLocked() []byte {
	if b.sizeBytes == 0 {
		return nil
	}
	out := make([]byte, 0, b.sizeBytes)
	for _, c := range b.chunks {
		out = append(out, c.Data...)
	}
	return out
}

// Snapshot returns a copy of all retained chunks (oldest first).
func (b *LogBuffer) Snapshot() []RingChunk {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshotSinceLocked(0)
}

// SnapshotSince returns retained chunks with Seq >= minSeq (oldest first).
func (b *LogBuffer) SnapshotSince(minSeq int64) []RingChunk {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshotSinceLocked(minSeq)
}

func (b *LogBuffer) snapshotSinceLocked(minSeq int64) []RingChunk {
	if len(b.chunks) == 0 {
		return nil
	}
	out := make([]RingChunk, 0, len(b.chunks))
	for _, c := range b.chunks {
		if c.Seq >= minSeq {
			out = append(out, c)
		}
	}
	return out
}

// Subscribe atomically returns the replay snapshot (chunks with Seq >= sinceSeq)
// and a live subscriber that receives strictly subsequent chunks with no gaps
// and no duplicates.
func (b *LogBuffer) Subscribe(sinceSeq int64) ([]RingChunk, *LogBufferSubscriber) {
	b.mu.Lock()
	defer b.mu.Unlock()
	replay := b.snapshotSinceLocked(sinceSeq)
	sub := &LogBufferSubscriber{ch: make(chan RingChunk, b.subQueueSize)}
	b.subscribers[sub] = struct{}{}
	return replay, sub
}

// Unsubscribe removes sub and closes its channel.
func (b *LogBuffer) Unsubscribe(sub *LogBufferSubscriber) {
	if sub == nil {
		return
	}
	b.mu.Lock()
	delete(b.subscribers, sub)
	b.mu.Unlock()
	sub.close()
}

// CloseAllSubscribers disconnects and closes all live subscribers.
func (b *LogBuffer) CloseAllSubscribers() {
	b.mu.Lock()
	subs := make([]*LogBufferSubscriber, 0, len(b.subscribers))
	for sub := range b.subscribers {
		subs = append(subs, sub)
		delete(b.subscribers, sub)
	}
	b.mu.Unlock()
	for _, sub := range subs {
		sub.close()
	}
}

// Size returns the number of retained bytes currently in the ring.
func (b *LogBuffer) Size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sizeBytes
}

// Len returns the number of retained chunks currently in the ring.
func (b *LogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.chunks)
}

// DroppedBytes returns how many bytes have been evicted for capacity.
func (b *LogBuffer) DroppedBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.droppedBytes
}

// Clear empties all retained chunks (for example, before a full transcript re-import).
// Sequence numbers are not reset so consumers never mistake cleared data for old offsets.
func (b *LogBuffer) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.chunks = nil
	b.sizeBytes = 0
}

// --- Per-command line log buffer (1:1 port of Java's CommandLogBuffer) --------

// CommandLogBuffer retains the most recent capacity lines for one command, and at most
// MaxLogChannelBytes of each channel. Older lines are evicted FIFO and counted in Dropped.
type CommandLogBuffer struct {
	mu       sync.Mutex
	capacity int
	lines    []CommandLogLine
	bytes    map[apigen.LogChannel]int
	nextSeq  int64
	dropped  int64

	// A cursor (Read) counts in positions, the order in which the lines were appended: sequences start
	// again at an import, and a line of one channel can come after one of another with a higher sequence.
	position int64                       // of the last line appended
	evicted  map[apigen.LogChannel]int64 // the last position each channel lost
	epoch    string                      // random, and another one after each ClearChannel
}

// NewCommandLogBuffer creates a CommandLogBuffer with the given line capacity
// (defaults to DefaultLogCapacity when capacity <= 0).
func NewCommandLogBuffer(capacity int) *CommandLogBuffer {
	if capacity <= 0 {
		capacity = DefaultLogCapacity
	}
	return &CommandLogBuffer{
		capacity: capacity,
		bytes:    make(map[apigen.LogChannel]int),
		nextSeq:  1,
		evicted:  make(map[apigen.LogChannel]int64),
		epoch:    uuid.NewString(),
	}
}

// NextSequence takes the next monotonic per-command ordinal.
func (b *CommandLogBuffer) NextSequence() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	seq := b.nextSeq
	b.nextSeq++
	return seq
}

// Append adds one already-sequenced line, evicting the oldest if at capacity. A channel over its
// bytes loses its oldest lines down to 7/8 of them, so that not every line costs a pass.
func (b *CommandLogBuffer) Append(line CommandLogLine) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lines) >= b.capacity {
		b.bytes[b.lines[0].Channel] -= len(b.lines[0].Content)
		b.evicted[b.lines[0].Channel] = b.lines[0].position
		b.lines[0] = CommandLogLine{} // the array under the slice would keep the text
		b.lines = b.lines[1:]
		b.dropped++
	}
	b.position++
	line.position = b.position
	b.lines = append(b.lines, line)
	b.bytes[line.Channel] += len(line.Content)
	if b.bytes[line.Channel] > MaxLogChannelBytes {
		b.dropped += b.trimLocked(line.Channel, max(MaxLogChannelBytes/8*7, len(line.Content)))
	}
	if line.Sequence >= b.nextSeq {
		b.nextSeq = line.Sequence + 1
	}
}

// All returns a copy of all retained lines, oldest first.
func (b *CommandLogBuffer) All() []CommandLogLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]CommandLogLine, len(b.lines))
	copy(out, b.lines)
	return out
}

// Channel returns retained lines on one channel, oldest first.
func (b *CommandLogBuffer) Channel(channel apigen.LogChannel) []CommandLogLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []CommandLogLine
	for _, line := range b.lines {
		if line.Channel == channel {
			out = append(out, line)
		}
	}
	return out
}

// ChannelBefore returns retained lines on channel with Sequence < sequenceExclusive.
func (b *CommandLogBuffer) ChannelBefore(channel apigen.LogChannel, sequenceExclusive int64) []CommandLogLine {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []CommandLogLine
	for _, line := range b.lines {
		if line.Channel == channel && line.Sequence < sequenceExclusive {
			out = append(out, line)
		}
	}
	return out
}

// LogQuery is what a caller asks a log for. The zero one is everything.
type LogQuery struct {
	Severity apigen.LogSeverity
	Channel  apigen.LogChannel
	// Chat shows the transcript with the error results of the output, by their timestamps, and the
	// output while there is no transcript. It is for LogChannelTranscript.
	Chat bool
	// Cursor is the one of the answer that the caller has; empty for none.
	Cursor string
}

// LogPage is the answer to a LogQuery.
type LogPage struct {
	Lines []CommandLogLine
	// Cursor asks for what comes after these lines.
	Cursor string
	// Reset says that Lines is all there is, in place of what the caller has. Without it, Lines is
	// what was appended since the query's cursor.
	Reset bool
}

// Read answers q. Only what came after q's cursor is in the answer, unless the cursor is not one of
// this log, of the same question and of the same import, or a line after it was evicted. A line never
// changes once it is appended, so what the caller has stays right. Lines evicted after the caller got
// them need no reset.
func (b *CommandLogBuffer) Read(q LogQuery) LogPage {
	b.mu.Lock()
	defer b.mu.Unlock()
	view, merged := q.Channel.String(), false
	if q.Chat {
		merged = slices.ContainsFunc(b.lines, func(line CommandLogLine) bool { return line.Channel == apigen.LogChannelTranscript })
		if view = "CHAT"; !merged {
			view, q.Channel = "CHAT-OUTPUT", apigen.LogChannelOutput
		}
	}
	reads := func(channel apigen.LogChannel) bool {
		return q.Channel.IsZero() || channel == q.Channel || merged && channel == apigen.LogChannelOutput
	}

	mine := b.epoch + "." + view + "." + q.Severity.String() + "."
	after, known := b.afterLocked(q.Cursor, mine)
	for channel, position := range b.evicted {
		known = known && (position <= after || !reads(channel))
	}
	if !known {
		after = 0
	}
	start, _ := slices.BinarySearchFunc(b.lines, after+1, func(line CommandLogLine, position int64) int {
		return cmp.Compare(line.position, position)
	})
	lines, errs := make([]CommandLogLine, 0, len(b.lines)-start), []CommandLogLine(nil)
	for _, line := range b.lines[start:] {
		switch {
		case !reads(line.Channel) || !q.Severity.IsZero() && line.Severity != q.Severity:
		case !merged || line.Channel == apigen.LogChannelTranscript:
			lines = append(lines, line)
		case IsErrorResultLine(line.Content):
			errs = append(errs, line)
		}
	}
	return LogPage{
		Lines:  mergeLogLinesByTimestamp(lines, errs),
		Cursor: mine + strconv.FormatInt(b.position, 10),
		Reset:  !known,
	}
}

// afterLocked is the position in cursor, false for a cursor that does not begin with mine.
func (b *CommandLogBuffer) afterLocked(cursor, mine string) (int64, bool) {
	raw, ok := strings.CutPrefix(cursor, mine)
	if !ok {
		return 0, false
	}
	position, err := strconv.ParseInt(raw, 10, 64)
	return position, err == nil && position >= 0 && position <= b.position
}

// ClearChannel drops every line on channel, returning how many were removed. All cursors end with it,
// also when nothing was left to remove: a caller may have lines of channel that were evicted since.
func (b *CommandLogBuffer) ClearChannel(channel apigen.LogChannel) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.epoch = uuid.NewString()
	return b.trimLocked(channel, -1)
}

// trimLocked removes channel's oldest lines until it holds at most size bytes; -1 removes all.
func (b *CommandLogBuffer) trimLocked(channel apigen.LogChannel, size int) int64 {
	kept := b.lines[:0]
	var removed int64
	for _, line := range b.lines {
		if line.Channel == channel && b.bytes[channel] > size {
			b.bytes[channel] -= len(line.Content)
			b.evicted[channel] = line.position
			removed++
			continue
		}
		kept = append(kept, line)
	}
	clear(b.lines[len(kept):]) // for GC
	b.lines = kept
	return removed
}

// Skip counts lines that were never appended because there is no room for them.
func (b *CommandLogBuffer) Skip(lines int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropped += lines
}

// Bytes returns the bytes of text currently retained.
func (b *CommandLogBuffer) Bytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytesLocked()
}

func (b *CommandLogBuffer) bytesLocked() int {
	var total int
	for _, n := range b.bytes {
		total += n
	}
	return total
}

// Trim evicts the oldest lines of each of channels, or of all without one, down to size bytes. It returns
// the bytes freed.
func (b *CommandLogBuffer) Trim(size int, channels ...apigen.LogChannel) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	before, dropped := b.bytesLocked(), b.dropped
	if len(channels) == 0 {
		channels = slices.Collect(maps.Keys(b.bytes))
	}
	for _, channel := range channels {
		b.dropped += b.trimLocked(channel, size)
	}
	if b.dropped != dropped {
		b.lines = slices.Clone(b.lines) // a smaller array
	}
	return before - b.bytesLocked()
}

// Dropped returns how many lines have been evicted for capacity.
func (b *CommandLogBuffer) Dropped() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// Size returns the number of lines currently retained.
func (b *CommandLogBuffer) Size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.lines)
}

// PendingLogLine is one line to import, already sequenced by its producer.
type PendingLogLine struct {
	CommandID string
	Sequence  int64
	Channel   apigen.LogChannel
	Content   string
	Timestamp time.Time
}

// CommandLogService captures command log lines and answers reads over them.
// Implements both CommandLogWriter and CommandLogReader.
type CommandLogService struct {
	store      *CommandStore
	classifier LogLineClassifier
	redactor   atomic.Pointer[redact.Redactor]
}

// NewCommandLogService creates a CommandLogService backed by store. classifier may be nil.
func NewCommandLogService(store *CommandStore, classifier LogLineClassifier) *CommandLogService {
	return &CommandLogService{
		store:      store,
		classifier: classifier,
	}
}

// SetRedactor sets the redactor every stored line passes through (qits-4720).
// Without one, platform tokens are still masked.
func (s *CommandLogService) SetRedactor(redactor *redact.Redactor) {
	s.redactor.Store(redactor)
}

// Append redacts credentials, classifies (OUTPUT only) and appends one line to
// the command's buffer. Every channel enters a buffer here.
func (s *CommandLogService) Append(
	commandID string,
	sequence int64,
	channel apigen.LogChannel,
	content string,
	timestamp time.Time,
) {
	content = s.redactor.Load().String(content)
	var severity apigen.LogSeverity
	if s.classifier != nil && channel == apigen.LogChannelOutput {
		if sev, ok := s.classifier(content); ok {
			severity = sev
		}
	}
	s.store.Log(commandID).Append(CommandLogLine{
		Sequence:  sequence,
		Channel:   channel,
		Content:   content,
		Severity:  severity,
		Timestamp: timestamp,
	})
}

// TranscriptLines returns the command's imported TRANSCRIPT lines in order.
func (s *CommandLogService) TranscriptLines(commandID string) []TimedLine {
	lines := s.store.Log(commandID).Channel(apigen.LogChannelTranscript)
	out := make([]TimedLine, len(lines))
	for i, l := range lines {
		out[i] = TimedLine{Seq: l.Sequence, Content: l.Content, Timestamp: l.Timestamp}
	}
	return out
}

// OutputLinesBefore returns OUTPUT lines with Sequence < sequenceExclusive.
func (s *CommandLogService) OutputLinesBefore(commandID string, sequenceExclusive int64) []TimedLine {
	lines := s.store.Log(commandID).ChannelBefore(apigen.LogChannelOutput, sequenceExclusive)
	out := make([]TimedLine, len(lines))
	for i, l := range lines {
		out[i] = TimedLine{Seq: l.Sequence, Content: l.Content, Timestamp: l.Timestamp}
	}
	return out
}

// Read answers q from a command's log.
func (s *CommandLogService) Read(commandID string, q LogQuery) LogPage {
	return s.store.Log(commandID).Read(q)
}

// Log returns a command's captured log, optionally filtered by severity and/or channel.
func (s *CommandLogService) Log(commandID string, severity apigen.LogSeverity, channel apigen.LogChannel) []CommandLogLine {
	return s.Read(commandID, LogQuery{Severity: severity, Channel: channel}).Lines
}

// ChatLog returns a chat's conversation: imported TRANSCRIPT lines interleaved
// with recorded error-result OUTPUT lines by timestamp, falling back to full
// OUTPUT when no TRANSCRIPT lines exist yet.
func (s *CommandLogService) ChatLog(commandID string, severity apigen.LogSeverity) []CommandLogLine {
	return s.Read(commandID, LogQuery{Severity: severity, Channel: apigen.LogChannelTranscript, Chat: true}).Lines
}

func mergeLogLinesByTimestamp(transcript, errs []CommandLogLine) []CommandLogLine {
	if len(errs) == 0 {
		return transcript
	}
	merged := make([]CommandLogLine, 0, len(transcript)+len(errs))
	e := 0
	for _, line := range transcript {
		for e < len(errs) && !errs[e].Timestamp.After(line.Timestamp) {
			merged = append(merged, errs[e])
			e++
		}
		merged = append(merged, line)
	}
	for e < len(errs) {
		merged = append(merged, errs[e])
		e++
	}
	return merged
}

// ImportLines appends already-sequenced lines (used by the transcript sweep).
func (s *CommandLogService) ImportLines(lines []PendingLogLine) {
	for _, l := range lines {
		s.Append(l.CommandID, l.Sequence, l.Channel, l.Content, l.Timestamp)
	}
}

// DeleteChannel clears all lines on channel for commandID.
func (s *CommandLogService) DeleteChannel(commandID string, channel apigen.LogChannel) int64 {
	return s.store.Log(commandID).ClearChannel(channel)
}

// NextSequence takes the next sequence number from commandID's buffer.
func (s *CommandLogService) NextSequence(commandID string) int64 {
	return s.store.Log(commandID).NextSequence()
}
