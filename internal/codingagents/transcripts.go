package codingagents

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents/acp"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

const (
	// TranscriptSeqBase starts TRANSCRIPT sequences disjoint from live stdio (0-based).
	TranscriptSeqBase int64 = 1 << 40

	// AgentMetaLineType is the synthetic line type preceding each sidechain's lines.
	AgentMetaLineType = "qits_agent_meta"

	// DefaultTranscriptTailPoll is the live tail poll cadence (500ms).
	DefaultTranscriptTailPoll = 500 * time.Millisecond

	settleAttempts  = 4
	settleDelay     = 250 * time.Millisecond
	importFlushSize = 256

	sidechainMetaRoom = 2048 // the line before a sidechain's own
)

var claudeSidechainFileRegex = regexp.MustCompile(`^agent-.*\.jsonl$`)

// TranscriptSessionInfo identifies one session belonging to a command.
type TranscriptSessionInfo struct {
	SessionID              string
	ReportedTranscriptPath string
	AgentType              apigen.AgentType
}

// AgentTranscriptService imports session transcripts (including subagent sidechains)
// into CommandLogService on LogChannelTranscript.
type AgentTranscriptService struct {
	store             *commands.CommandStore
	commandLogService *commands.CommandLogService
	sessionStore      *AgentSessionStore
	claudeMount       string
	onChanged         commands.CommandChangeListener
}

// NewAgentTranscriptService constructs an AgentTranscriptService.
func NewAgentTranscriptService(
	store *commands.CommandStore,
	commandLogService *commands.CommandLogService,
	sessionStore *AgentSessionStore,
	claudeMount string,
	onChanged commands.CommandChangeListener,
) *AgentTranscriptService {
	return &AgentTranscriptService{
		store:             store,
		commandLogService: commandLogService,
		sessionStore:      sessionStore,
		claudeMount:       claudeMount,
		onChanged:         onChanged,
	}
}

func (s *AgentTranscriptService) configDir(agentType apigen.AgentType) string {
	return configDirFor(s.claudeMount, agentType)
}

func (s *AgentTranscriptService) harnessOf(commandID string) apigen.AgentType {
	cmd, ok := s.store.Find(commandID)
	if !ok {
		return apigen.AgentTypeClaude
	}
	if parsed, ok := ParseAgentType(cmd.AgentType); ok {
		return parsed
	}
	return apigen.AgentTypeClaude
}

// OnCommandExit runs a delete-and-reimport sweep for commandID.
func (s *AgentTranscriptService) OnCommandExit(commandID string) {
	s.Sweep(commandID, s.configDir(s.harnessOf(commandID)))
}

// OnChatExit waits briefly for the harness JSONL flush to catch up with
// expectedMainLines before running the delete-and-reimport sweep.
func (s *AgentTranscriptService) OnChatExit(commandID string, expectedMainLines int64) {
	s.ChatSweep(commandID, expectedMainLines, s.configDir(s.harnessOf(commandID)))
}

// ChatSweep settles up to settleAttempts*settleDelay then calls Sweep.
func (s *AgentTranscriptService) ChatSweep(commandID string, expectedMainLines int64, configDir string) {
	s.awaitSettled(commandID, expectedMainLines, configDir)
	s.Sweep(commandID, configDir)
}

func (s *AgentTranscriptService) awaitSettled(commandID string, expectedMainLines int64, configDir string) {
	if expectedMainLines <= 0 {
		return
	}
	if info, err := os.Stat(configDir); err != nil || !info.IsDir() {
		return
	}
	main := s.MainSession(commandID)
	if main == nil {
		return
	}
	agent, err := NewCodingAgent(main.AgentType)
	if err != nil {
		return
	}
	for attempt := 0; attempt < settleAttempts; attempt++ {
		transcript := s.ResolveTranscript(configDir, agent, *main)
		if transcript != "" && countNonBlankLines(transcript) >= expectedMainLines {
			return
		}
		if attempt < settleAttempts-1 {
			time.Sleep(settleDelay)
		}
	}
}

// MainSession returns the command's first session ref, or nil.
func (s *AgentTranscriptService) MainSession(commandID string) *TranscriptSessionInfo {
	cmd, ok := s.store.Find(commandID)
	if !ok || len(cmd.AgentSessions) == 0 {
		return nil
	}
	ref := cmd.AgentSessions[0]
	harness := apigen.AgentTypeClaude
	if parsed, ok := ParseAgentType(cmd.AgentType); ok {
		harness = parsed
	}
	return &TranscriptSessionInfo{
		SessionID:              ref.SessionID,
		ReportedTranscriptPath: ref.TranscriptPath,
		AgentType:              harness,
	}
}

// LineTimestamp extracts and parses the JSON `timestamp` field if present.
func (s *AgentTranscriptService) LineTimestamp(line string) time.Time {
	return ownTimestampString(line)
}

// Sweep performs an idempotent delete-and-reimport of commandID's TRANSCRIPT channel.
func (s *AgentTranscriptService) Sweep(commandID, configDir string) {
	cmd, ok := s.store.Find(commandID)
	if !ok || len(cmd.AgentSessions) == 0 {
		return
	}
	if info, err := os.Stat(configDir); err != nil || !info.IsDir() {
		return
	}
	harness := apigen.AgentTypeClaude
	if parsed, ok := ParseAgentType(cmd.AgentType); ok {
		harness = parsed
	}
	agent, err := NewCodingAgent(harness)
	if err != nil {
		return
	}

	s.commandLogService.DeleteChannel(commandID, apigen.LogChannelTranscript)

	buf := &importBuffer{
		commandID:  commandID,
		logService: s.commandLogService,
		seq:        TranscriptSeqBase,
		room:       commands.MaxLogChannelBytes,
	}
	// The sidechains come after the conversation and would push it out: they get what it leaves.
	for _, ref := range cmd.AgentSessions {
		if info, err := os.Stat(s.ResolveTranscript(configDir, agent, TranscriptSessionInfo{
			SessionID: ref.SessionID, ReportedTranscriptPath: ref.TranscriptPath, AgentType: harness,
		})); err == nil {
			buf.room -= info.Size()
		}
	}
	visited := make(map[string]struct{})
	var stats []SessionStat
	var sessionIDs []string

	for _, ref := range cmd.AgentSessions {
		session := TranscriptSessionInfo{
			SessionID:              ref.SessionID,
			ReportedTranscriptPath: ref.TranscriptPath,
			AgentType:              harness,
		}
		_, seen := visited[session.SessionID]
		firstVisit := !seen
		if firstVisit {
			visited[session.SessionID] = struct{}{}
			sessionIDs = append(sessionIDs, session.SessionID)
		}

		transcript := s.ResolveTranscript(configDir, agent, session)
		col := &statCollector{agentType: harness}
		if transcript != "" {
			s.importJSONL(buf, transcript, col, newTranscriptNormalizer(harness, session.SessionID, ""))
			if firstVisit {
				stats = append(stats, col.toStat(commandID, session.SessionID, "", sidechainMeta{}))
			}
		}

		var subStats []SessionStat
		if harness == apigen.AgentTypeAgy {
			subStats = s.importAgySidechains(buf, transcript, commandID, session.SessionID)
		} else {
			subDir := filepath.Join(configDir, agent.SubagentsDir(ContainerCwd, session.SessionID))
			subStats = s.importSidechains(buf, subDir, commandID, session.SessionID, harness)
		}
		buf.skipping = false
		if firstVisit {
			stats = append(stats, subStats...)
		}
	}
	buf.flush()
	s.store.Log(commandID).Skip(buf.skipped)
	if len(stats) > 0 && s.sessionStore != nil {
		s.sessionStore.Replace(sessionIDs, stats)
	}
	if s.onChanged != nil {
		s.onChanged()
	}
}

// ResolveTranscript locates the session transcript via hook-reported path,
// harness convention, or filename lookup under the config dir.
func (s *AgentTranscriptService) ResolveTranscript(configDir string, agent CodingAgent, session TranscriptSessionInfo) string {
	if strings.TrimSpace(session.ReportedTranscriptPath) != "" {
		reported := filepath.Clean(session.ReportedTranscriptPath)
		// Antigravity reports a path in its per-launch home, which links to the config dir, so
		// containment is decided on what both paths resolve to (qits-5314).
		if resolved, err := filepath.EvalSymlinks(reported); err == nil {
			reported = resolved
		}
		root := configDir
		if resolved, err := filepath.EvalSymlinks(configDir); err == nil {
			root = resolved
		}
		if isUnderDir(reported, root) && isRegularFile(reported) {
			return reported
		}
	}
	conventional := filepath.Join(configDir, agent.TranscriptPath(ContainerCwd, session.SessionID))
	if isRegularFile(conventional) {
		return conventional
	}
	switch session.AgentType {
	case apigen.AgentTypeClaude:
		return findByFilename(filepath.Join(configDir, "projects"), session.SessionID+".jsonl")
	case apigen.AgentTypeKimi:
		return findKimiTranscript(filepath.Join(configDir, "sessions"), session.SessionID)
	default:
		return ""
	}
}

func findByFilename(projectsDir, filename string) string {
	info, err := os.Stat(projectsDir)
	if err != nil || !info.IsDir() {
		return ""
	}
	var found string
	_ = filepath.WalkDir(projectsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		rel, relErr := filepath.Rel(projectsDir, path)
		if relErr != nil {
			return nil
		}
		depth := 0
		if rel != "." {
			depth = strings.Count(rel, string(filepath.Separator)) + 1
		}
		if depth > 3 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && filepath.Base(path) == filename {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func findKimiTranscript(sessionsDir, sessionID string) string {
	info, err := os.Stat(sessionsDir)
	if err != nil || !info.IsDir() {
		return ""
	}
	var found string
	_ = filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		rel, relErr := filepath.Rel(sessionsDir, path)
		if relErr != nil {
			return nil
		}
		depth := 0
		if rel != "." {
			depth = strings.Count(rel, string(filepath.Separator)) + 1
		}
		if depth > 2 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() && filepath.Base(path) == sessionID {
			candidate := filepath.Join(path, "agents", "main", "wire.jsonl")
			if isRegularFile(candidate) {
				found = candidate
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found
}

type transcriptNormalizer interface {
	OnWireLine(rawLine string) []string
	Reset()
}

func newTranscriptNormalizer(agentType apigen.AgentType, sessionID, sidechainAgentID string) transcriptNormalizer {
	switch agentType {
	case apigen.AgentTypeKimi:
		n := acp.NewKimiEventNormalizer(sessionID)
		if sidechainAgentID != "" {
			n.AsSidechain(sidechainAgentID)
		}
		return n
	case apigen.AgentTypeAgy:
		n := NewAgyTranscriptNormalizer(sessionID)
		if sidechainAgentID != "" {
			n.AsSidechain(sidechainAgentID)
		}
		return n
	default:
		return nil
	}
}

func (s *AgentTranscriptService) importJSONL(
	buf *importBuffer,
	path string,
	stats *statCollector,
	normalizer transcriptNormalizer,
) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(line) != "" {
			ts := ownTimestampString(line)
			when := ts
			if when.IsZero() {
				when = time.Now().UTC()
			}
			if normalizer == nil {
				buf.add(line, when)
			} else {
				for _, env := range normalizer.OnWireLine(line) {
					buf.add(env, when)
				}
			}
			stats.observe(line, ts)
		}
		if err != nil {
			return
		}
	}
}

type sidechainMeta struct {
	agentType   string
	description string
	toolUseID   string
}

func (s *AgentTranscriptService) importSidechains(
	buf *importBuffer,
	subagentsDir, commandID, sessionID string,
	agentType apigen.AgentType,
) []SessionStat {
	info, err := os.Stat(subagentsDir)
	if err != nil || !info.IsDir() {
		return nil
	}
	switch agentType {
	case apigen.AgentTypeClaude:
		return s.importClaudeSidechains(buf, subagentsDir, commandID, sessionID, agentType)
	case apigen.AgentTypeKimi:
		return s.importKimiSidechains(buf, subagentsDir, commandID, sessionID, agentType)
	default:
		return nil
	}
}

func (s *AgentTranscriptService) importClaudeSidechains(
	buf *importBuffer,
	subagentsDir, commandID, sessionID string,
	agentType apigen.AgentType,
) []SessionStat {
	entries, err := os.ReadDir(subagentsDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && claudeSidechainFileRegex.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = filepath.Join(subagentsDir, name)
	}
	fits := buf.newestThatFit(paths)
	var stats []SessionStat
	for i, filename := range names {
		agentID := strings.TrimSuffix(strings.TrimPrefix(filename, "agent-"), ".jsonl")
		sidechain := paths[i]
		buf.skipping = !fits[sidechain]
		meta := readSidechainMeta(subagentsDir, agentID)
		buf.add(agentMetaLine(agentID, meta), time.Now().UTC())
		col := &statCollector{agentType: agentType}
		s.importJSONL(buf, sidechain, col, nil)
		stats = append(stats, col.toStat(commandID, sessionID, agentID, meta))
	}
	return stats
}

func (s *AgentTranscriptService) importKimiSidechains(
	buf *importBuffer,
	subagentsDir, commandID, sessionID string,
	agentType apigen.AgentType,
) []SessionStat {
	entries, err := os.ReadDir(subagentsDir)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != "main" {
			if isRegularFile(filepath.Join(subagentsDir, e.Name(), "wire.jsonl")) {
				dirs = append(dirs, e.Name())
			}
		}
	}
	sort.Strings(dirs)
	paths := make([]string, len(dirs))
	for i, dir := range dirs {
		paths[i] = filepath.Join(subagentsDir, dir, "wire.jsonl")
	}
	fits := buf.newestThatFit(paths)
	var stats []SessionStat
	for i, agentID := range dirs {
		wire := paths[i]
		buf.skipping = !fits[wire]
		meta := sidechainMeta{}
		buf.add(agentMetaLine(agentID, meta), time.Now().UTC())
		col := &statCollector{agentType: agentType}
		s.importJSONL(buf, wire, col, newTranscriptNormalizer(agentType, sessionID, agentID))
		stats = append(stats, col.toStat(commandID, sessionID, agentID, meta))
	}
	return stats
}

func readSidechainMeta(subagentsDir, agentID string) sidechainMeta {
	path := filepath.Join(subagentsDir, "agent-"+agentID+".meta.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return sidechainMeta{}
	}
	var parsed struct {
		AgentType   string `json:"agentType"`
		Description string `json:"description"`
		ToolUseID   string `json:"toolUseId"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return sidechainMeta{}
	}
	return sidechainMeta{
		agentType:   truncateStr(parsed.AgentType, 255),
		description: truncateStr(parsed.Description, 1024),
		toolUseID:   parsed.ToolUseID,
	}
}

func truncateStr(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

func agentMetaLine(agentID string, meta sidechainMeta) string {
	obj := newOrderedObject().
		set("type", AgentMetaLineType).
		set("agentId", agentID)
	if meta.agentType != "" {
		obj.set("agentType", meta.agentType)
	}
	if meta.description != "" {
		obj.set("description", meta.description)
	}
	if meta.toolUseID != "" {
		obj.set("toolUseId", meta.toolUseID)
	}
	return obj.encode()
}

func ownTimestampString(rawLine string) time.Time {
	if !strings.Contains(rawLine, `"timestamp"`) && !strings.Contains(rawLine, `"created_at"`) {
		return time.Time{}
	}
	var obj struct {
		Timestamp string `json:"timestamp"`
		CreatedAt string `json:"created_at"`
	}
	if err := json.Unmarshal([]byte(rawLine), &obj); err != nil {
		return time.Time{}
	}
	raw := obj.Timestamp
	if raw == "" {
		raw = obj.CreatedAt
	}
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func isConversationTurn(rawLine string, agentType apigen.AgentType) bool {
	var node map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawLine), &node); err != nil || node == nil {
		return false
	}
	switch agentType {
	case apigen.AgentTypeClaude:
		return isEnvelopeConversationTurn(node)
	case apigen.AgentTypeKimi:
		return isKimiRawConversationTurn(node)
	case apigen.AgentTypeAgy:
		return isAgyConversationTurn(node)
	default:
		return false
	}
}

func isEnvelopeConversationTurn(node map[string]json.RawMessage) bool {
	typ := jsonString(node, "type")
	if typ != "user" && typ != "assistant" {
		return false
	}
	if jsonBool(node, "isMeta", false) {
		return false
	}
	msgRaw, ok := node["message"]
	if !ok {
		return false
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(msgRaw, &msg); err != nil || len(msg.Content) == 0 {
		return false
	}
	var asStr string
	if err := json.Unmarshal(msg.Content, &asStr); err == nil {
		return strings.TrimSpace(asStr) != ""
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(msg.Content, &blocks); err == nil {
		for _, b := range blocks {
			if b.Type == "text" {
				return true
			}
		}
	}
	return false
}

func isKimiRawConversationTurn(node map[string]json.RawMessage) bool {
	if _, has := node["metadata"]; has {
		return false
	}
	if _, has := node["config"]; has {
		return false
	}
	if _, has := node["session"]; has {
		return false
	}
	role := jsonString(node, "role")
	if role != "user" && role != "assistant" {
		return false
	}
	contentRaw, ok := node["content"]
	if !ok || len(contentRaw) == 0 {
		return false
	}
	var asStr string
	if err := json.Unmarshal(contentRaw, &asStr); err == nil {
		return strings.TrimSpace(asStr) != ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(contentRaw, &blocks); err == nil {
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				return true
			}
		}
	}
	return false
}

type statCollector struct {
	agentType      apigen.AgentType
	messageCount   int
	firstTimestamp time.Time
}

func (c *statCollector) observe(rawLine string, ts time.Time) {
	if c.firstTimestamp.IsZero() && !ts.IsZero() {
		c.firstTimestamp = ts
	}
	if isConversationTurn(rawLine, c.agentType) {
		c.messageCount++
	}
}

func (c *statCollector) toStat(commandID, sessionID, agentID string, meta sidechainMeta) SessionStat {
	return SessionStat{
		CommandID:      commandID,
		SessionID:      sessionID,
		AgentID:        agentID,
		AgentType:      meta.agentType,
		Description:    meta.description,
		MessageCount:   c.messageCount,
		FirstTimestamp: c.firstTimestamp,
	}
}

type importBuffer struct {
	commandID  string
	logService *commands.CommandLogService
	seq        int64
	pending    []commands.PendingLogLine
	room       int64 // bytes left for sidechains
	skipping   bool  // the lines added only take their sequence numbers
	skipped    int64
}

// newestThatFit takes the room of the most recently written of files, each whole or not at all.
func (b *importBuffer) newestThatFit(files []string) map[string]bool {
	type file struct {
		path    string
		size    int64
		written time.Time
	}
	var found []file
	for _, path := range files {
		if info, err := os.Stat(path); err == nil {
			found = append(found, file{path, info.Size() + sidechainMetaRoom, info.ModTime()})
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].written.After(found[j].written) })
	fits := make(map[string]bool)
	for _, f := range found {
		if f.size <= b.room {
			b.room -= f.size
			fits[f.path] = true
		}
	}
	return fits
}

func (b *importBuffer) add(content string, ts time.Time) {
	if b.skipping {
		b.seq++
		b.skipped++
		return
	}
	b.pending = append(b.pending, commands.PendingLogLine{
		CommandID: b.commandID,
		Sequence:  b.seq,
		Channel:   apigen.LogChannelTranscript,
		Content:   content,
		Timestamp: ts,
	})
	b.seq++
	if len(b.pending) >= importFlushSize {
		b.flush()
	}
}

func (b *importBuffer) flush() {
	if len(b.pending) == 0 {
		return
	}
	b.logService.ImportLines(b.pending)
	b.pending = b.pending[:0]
}

func countNonBlankLines(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return -1
	}
	defer func() { _ = f.Close() }()
	var count int64
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if strings.TrimSpace(line) != "" {
			count++
		}
		if err != nil {
			break
		}
	}
	return count
}

// --- AgentTranscriptTailService ---

// AgentTranscriptTailService polls running commands' main-session transcript JSONLs
// and appends complete lines to LogChannelTranscript so mid-run re-attaches serve
// the durable head of the conversation.
type AgentTranscriptTailService struct {
	transcriptService *AgentTranscriptService
	commandLogService *commands.CommandLogService
	pollInterval      time.Duration

	mu      sync.Mutex
	tails   map[string]*transcriptTail
	running bool
	stopCh  chan struct{}
}

// NewAgentTranscriptTailService creates an AgentTranscriptTailService.
// If pollInterval <= 0, DefaultTranscriptTailPoll (500ms) is used.
func NewAgentTranscriptTailService(
	transcriptService *AgentTranscriptService,
	commandLogService *commands.CommandLogService,
	pollInterval time.Duration,
) *AgentTranscriptTailService {
	if pollInterval <= 0 {
		pollInterval = DefaultTranscriptTailPoll
	}
	return &AgentTranscriptTailService{
		transcriptService: transcriptService,
		commandLogService: commandLogService,
		pollInterval:      pollInterval,
		tails:             make(map[string]*transcriptTail),
	}
}

// Start begins scheduling periodic polls. Idempotent.
func (s *AgentTranscriptTailService) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return
	}
	s.running = true
	s.stopCh = make(chan struct{})
	stopCh := s.stopCh
	for _, t := range s.tails {
		s.startTailLoopLocked(t, stopCh)
	}
}

// Close stops all tail goroutines and clears active tails. Idempotent.
func (s *AgentTranscriptTailService) Close() {
	s.mu.Lock()
	if !s.running {
		clear(s.tails)
		s.mu.Unlock()
		return
	}
	s.running = false
	close(s.stopCh)
	for _, t := range s.tails {
		close(t.done)
	}
	clear(s.tails)
	s.mu.Unlock()
}

// StartTail begins polling commandID's main-session transcript for agentType. Idempotent.
func (s *AgentTranscriptTailService) StartTail(commandID string, agentType apigen.AgentType) {
	s.StartTailInDir(commandID, s.transcriptService.configDir(agentType))
}

// StartTailInDir begins polling commandID's transcript under an explicit configDir.
func (s *AgentTranscriptTailService) StartTailInDir(commandID, configDir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tails[commandID]; exists {
		return
	}
	t := &transcriptTail{
		svc:       s,
		commandID: commandID,
		configDir: configDir,
		nextSeq:   TranscriptSeqBase,
		done:      make(chan struct{}),
	}
	s.tails[commandID] = t
	if s.running {
		s.startTailLoopLocked(t, s.stopCh)
	}
}

func (s *AgentTranscriptTailService) startTailLoopLocked(t *transcriptTail, stopCh <-chan struct{}) {
	go func() {
		ticker := time.NewTicker(s.pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-t.done:
				return
			case <-ticker.C:
				t.poll()
			}
		}
	}()
}

// StopAndDrain stops tailing commandID, runs one final synchronous drain, and
// returns the count of raw wire lines imported.
func (s *AgentTranscriptTailService) StopAndDrain(commandID string) int64 {
	s.mu.Lock()
	t, exists := s.tails[commandID]
	if exists {
		delete(s.tails, commandID)
		close(t.done)
	}
	s.mu.Unlock()
	if !exists {
		return 0
	}
	t.poll()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.importedLines
}

// Tailing reports whether commandID currently has an active tail.
func (s *AgentTranscriptTailService) Tailing(commandID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tails[commandID]
	return ok
}

// PollNow executes one synchronous poll for commandID.
func (s *AgentTranscriptTailService) PollNow(commandID string) {
	s.mu.Lock()
	t := s.tails[commandID]
	s.mu.Unlock()
	if t != nil {
		t.poll()
	}
}

type fileIdentity struct {
	dev uint64
	ino uint64
	ok  bool
}

func statIdentity(info os.FileInfo) fileIdentity {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fileIdentity{dev: uint64(st.Dev), ino: st.Ino, ok: true}
	}
	return fileIdentity{}
}

type transcriptTail struct {
	svc       *AgentTranscriptTailService
	commandID string
	configDir string

	done chan struct{}

	mu            sync.Mutex
	file          string
	fileGone      bool
	identity      fileIdentity
	bytePosition  int64
	nextSeq       int64
	importedLines int64
	partialLine   bytes.Buffer
	normalizer    transcriptNormalizer
}

func (t *transcriptTail) poll() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.file == "" && !t.locateLocked() {
		return
	}
	info, err := os.Stat(t.file)
	if err != nil {
		if os.IsNotExist(err) {
			t.file = ""
			t.fileGone = true
		}
		return
	}
	id := statIdentity(info)
	if !t.fileGone && !t.identity.ok && id.ok {
		t.identity = id
	} else if t.fileGone || (t.identity.ok && id.ok && t.identity != id) || info.Size() < t.bytePosition {
		// Truncated or replaced (including delete + recreate reusing the same inode): re-import from byte 0.
		t.svc.commandLogService.DeleteChannel(t.commandID, apigen.LogChannelTranscript)
		t.fileGone = false
		t.bytePosition = 0
		t.nextSeq = TranscriptSeqBase
		t.importedLines = 0
		t.partialLine.Reset()
		if t.normalizer != nil {
			t.normalizer.Reset()
		}
		t.identity = id
	}
	t.readNewBytesLocked()
}

func (t *transcriptTail) locateLocked() bool {
	if info, err := os.Stat(t.configDir); err != nil || !info.IsDir() {
		return false
	}
	session := t.svc.transcriptService.MainSession(t.commandID)
	if session == nil {
		return false
	}
	if t.normalizer == nil {
		t.normalizer = newTranscriptNormalizer(session.AgentType, session.SessionID, "")
	}
	agent, err := NewCodingAgent(session.AgentType)
	if err != nil {
		return false
	}
	t.file = t.svc.transcriptService.ResolveTranscript(t.configDir, agent, *session)
	return t.file != ""
}

func (t *transcriptTail) readNewBytesLocked() {
	f, err := os.Open(t.file)
	if err != nil {
		if os.IsNotExist(err) {
			t.file = ""
			t.fileGone = true
		}
		return
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Seek(t.bytePosition, io.SeekStart); err != nil {
		return
	}
	var batch []commands.PendingLogLine
	buf := make([]byte, 8192)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			for i := 0; i < n; i++ {
				b := buf[i]
				t.bytePosition++
				if b == '\n' {
					t.completeLineLocked(&batch)
				} else {
					t.partialLine.WriteByte(b)
				}
			}
			// At once: a file read from its start can be far larger than what the log keeps.
			t.svc.commandLogService.ImportLines(batch)
			batch = batch[:0]
		}
		if err != nil {
			break
		}
	}
}

func (t *transcriptTail) completeLineLocked(batch *[]commands.PendingLogLine) {
	line := t.partialLine.String()
	t.partialLine.Reset()
	line = strings.TrimSuffix(line, "\r")
	if strings.TrimSpace(line) == "" {
		return
	}
	t.importedLines++
	when := ownTimestampString(line)
	if when.IsZero() {
		when = time.Now().UTC()
	}
	if t.normalizer == nil {
		*batch = append(*batch, commands.PendingLogLine{
			CommandID: t.commandID,
			Sequence:  t.nextSeq,
			Channel:   apigen.LogChannelTranscript,
			Content:   line,
			Timestamp: when,
		})
		t.nextSeq++
		return
	}
	for _, env := range t.normalizer.OnWireLine(line) {
		*batch = append(*batch, commands.PendingLogLine{
			CommandID: t.commandID,
			Sequence:  t.nextSeq,
			Channel:   apigen.LogChannelTranscript,
			Content:   env,
			Timestamp: when,
		})
		t.nextSeq++
	}
}
