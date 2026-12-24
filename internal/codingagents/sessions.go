package codingagents

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// DefaultMaxAgentSessions is the heap backstop for AgentSessionStore.
const DefaultMaxAgentSessions = 500

// SessionStat is one aggregate row for a session (AgentID == "") or subagent sidechain.
type SessionStat struct {
	CommandID      string
	SessionID      string
	AgentID        string
	AgentType      string
	Description    string
	MessageCount   int
	FirstTimestamp time.Time
}

// AgentSessionStore holds per-session transcript aggregates in memory.
type AgentSessionStore struct {
	mu          sync.Mutex
	maxSessions int
	order       []string // insertion order for FIFO eviction
	bySession   map[string][]SessionStat
}

// NewAgentSessionStore creates an AgentSessionStore with the given bound (defaults to 500).
func NewAgentSessionStore(maxSessions int) *AgentSessionStore {
	if maxSessions <= 0 {
		maxSessions = DefaultMaxAgentSessions
	}
	return &AgentSessionStore{
		maxSessions: maxSessions,
		bySession:   make(map[string][]SessionStat),
	}
}

// Replace replaces every row belonging to sessionIDs with stats.
func (s *AgentSessionStore) Replace(sessionIDs []string, stats []SessionStat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sid := range sessionIDs {
		if _, exists := s.bySession[sid]; exists {
			delete(s.bySession, sid)
			s.removeOrderLocked(sid)
		}
	}
	for _, stat := range stats {
		if _, exists := s.bySession[stat.SessionID]; !exists {
			s.order = append(s.order, stat.SessionID)
		}
		s.bySession[stat.SessionID] = append(s.bySession[stat.SessionID], stat)
	}
	s.evictOldestLocked()
}

// FindBySessionIDs returns all rows for the given session ids.
func (s *AgentSessionStore) FindBySessionIDs(sessionIDs []string) []SessionStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SessionStat
	for _, sid := range sessionIDs {
		out = append(out, s.bySession[sid]...)
	}
	return out
}

// SessionCount returns the number of distinct sessions holding stats.
func (s *AgentSessionStore) SessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bySession)
}

func (s *AgentSessionStore) removeOrderLocked(sid string) {
	for i, existing := range s.order {
		if existing == sid {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

func (s *AgentSessionStore) evictOldestLocked() {
	for len(s.bySession) > s.maxSessions && len(s.order) > 0 {
		eldest := s.order[0]
		s.order = s.order[1:]
		delete(s.bySession, eldest)
	}
}

// AgentSessionQueryService assembles this container's agent session tree.
type AgentSessionQueryService struct {
	store        *commands.CommandStore
	sessionStore *AgentSessionStore
}

// NewAgentSessionQueryService constructs an AgentSessionQueryService.
func NewAgentSessionQueryService(store *commands.CommandStore, sessionStore *AgentSessionStore) *AgentSessionQueryService {
	return &AgentSessionQueryService{
		store:        store,
		sessionStore: sessionStore,
	}
}

type sessionNode struct {
	sessionID           string
	newestCommandID     string
	firstRecordedAt     time.Time
	forkedFromSessionID string
	messageCount        *int64
	subagents           []AgentSubagentDTO
	children            []*sessionNode
}

func (n *sessionNode) toDTO() AgentSessionNodeDTO {
	subs := slices.Clone(n.subagents)
	if subs == nil {
		subs = []AgentSubagentDTO{}
	}
	sort.Slice(subs, func(i, j int) bool {
		ti, tj := subs[i].FirstTimestamp, subs[j].FirstTimestamp
		if !bytes.Equal(ti, tj) {
			if ti == nil {
				return false
			}
			if tj == nil {
				return true
			}
			return bytes.Compare(ti, tj) < 0
		}
		return subs[i].AgentID < subs[j].AgentID
	})
	children := make([]*sessionNode, len(n.children))
	copy(children, n.children)
	sort.Slice(children, func(i, j int) bool {
		return children[i].firstRecordedAt.Before(children[j].firstRecordedAt)
	})
	childDTOs := make([]AgentSessionNodeDTO, len(children))
	for i, c := range children {
		childDTOs[i] = c.toDTO()
	}
	first := ""
	if !n.firstRecordedAt.IsZero() {
		first = n.firstRecordedAt.UTC().Format(time.RFC3339Nano)
	}
	return AgentSessionNodeDTO{
		SessionID:           n.sessionID,
		FirstRecordedAt:     enum.JSON(first),
		ForkedFromSessionID: n.forkedFromSessionID,
		MessageCount:        n.messageCount,
		NewestCommandID:     n.newestCommandID,
		Subagents:           subs,
		Children:            childDTOs,
	}
}

// SessionTree returns the container's session tree: roots newest-first, fork children chronological.
func (s *AgentSessionQueryService) SessionTree() []AgentSessionNodeDTO {
	cmds := s.store.ListByLaunchedAtDesc()
	nodes := make(map[string]*sessionNode)
	var nodeOrder []string
	for _, cmd := range cmds {
		for _, ref := range cmd.AgentSessions {
			n, exists := nodes[ref.SessionID]
			if !exists {
				n = &sessionNode{sessionID: ref.SessionID}
				nodes[ref.SessionID] = n
				nodeOrder = append(nodeOrder, ref.SessionID)
			}
			if n.newestCommandID == "" {
				n.newestCommandID = cmd.ID
			}
			if n.firstRecordedAt.IsZero() || ref.RecordedAt.Before(n.firstRecordedAt) {
				n.firstRecordedAt = ref.RecordedAt
			}
			if n.forkedFromSessionID == "" {
				n.forkedFromSessionID = ref.ForkedFromSessionID
			}
		}
	}

	if s.sessionStore != nil && len(nodeOrder) > 0 {
		for _, stat := range s.sessionStore.FindBySessionIDs(nodeOrder) {
			n := nodes[stat.SessionID]
			if n == nil {
				continue
			}
			if stat.AgentID == "" {
				mc := int64(stat.MessageCount)
				n.messageCount = &mc
			} else {
				first := ""
				if !stat.FirstTimestamp.IsZero() {
					first = stat.FirstTimestamp.UTC().Format(time.RFC3339Nano)
				}
				n.subagents = append(n.subagents, AgentSubagentDTO{
					AgentID:        stat.AgentID,
					AgentType:      stat.AgentType,
					Description:    stat.Description,
					MessageCount:   int64(stat.MessageCount),
					FirstTimestamp: enum.Text(first),
				})
			}
		}
	}

	var roots []*sessionNode
	for _, sid := range nodeOrder {
		n := nodes[sid]
		parent := nodes[n.forkedFromSessionID]
		if parent != nil && parent != n {
			parent.children = append(parent.children, n)
		} else {
			roots = append(roots, n)
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		return roots[i].firstRecordedAt.After(roots[j].firstRecordedAt)
	})
	out := make([]AgentSessionNodeDTO, len(roots))
	for i, r := range roots {
		out[i] = r.toDTO()
	}
	return out
}

// --- AgentTranscripts ---

// TranscriptConfigDir returns <claudeMount>/.claude or <claudeMount>/.kimi-code.
func TranscriptConfigDir(claudeMount string, agentType AgentType) string {
	return configDirFor(claudeMount, agentType)
}

// TranscriptExists reports whether sessionID's transcript exists on the shared volume.
func TranscriptExists(claudeMount string, agentType AgentType, sessionID string) bool {
	if strings.TrimSpace(claudeMount) == "" || sessionID == "" || agentType == "" {
		return false
	}
	kimi := agentType == AgentTypeKimi
	sub := "projects"
	name := sessionID + ".jsonl"
	if kimi {
		sub = "sessions"
		name = sessionID
	}
	root := filepath.Join(configDirFor(claudeMount, agentType), sub)
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return false
	}
	found := false
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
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
		if filepath.Base(path) == name {
			if kimi && d.IsDir() {
				found = true
				return filepath.SkipAll
			}
			if !kimi && !d.IsDir() {
				found = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found
}

// TranscriptExistsForCommand checks the command's hook-reported transcript path
// first (must stay under the harness config dir), then falls back to TranscriptExists.
func TranscriptExistsForCommand(claudeMount string, command *commands.Command, sessionID string) bool {
	if strings.TrimSpace(claudeMount) == "" || sessionID == "" {
		return false
	}
	agentType := AgentTypeClaude
	if command != nil {
		if parsed, ok := ParseAgentType(command.AgentType); ok {
			agentType = parsed
		}
		cfgDir := configDirFor(claudeMount, agentType)
		for _, ref := range command.AgentSessions {
			if ref.SessionID == sessionID && strings.TrimSpace(ref.TranscriptPath) != "" {
				reported := filepath.Clean(ref.TranscriptPath)
				if isUnderDir(reported, cfgDir) && isRegularFile(reported) {
					return true
				}
			}
		}
	}
	return TranscriptExists(claudeMount, agentType, sessionID)
}

func isUnderDir(path, dir string) bool {
	cleanPath := filepath.Clean(path)
	cleanDir := filepath.Clean(dir)
	if cleanPath == cleanDir {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanDir+string(filepath.Separator))
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
