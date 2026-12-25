package codingagents

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// An Antigravity subagent is a conversation of its own: brain/<child>/ beside brain/<parent>/,
// with the same transcript file. The parent lists the ones it spawned, one file each:
// brain/<parent>/.system_generated/subagents/<child>.json (seen with agy 1.6.4).

var agyConversationID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

const agySubagentFileMax = 1 << 20

// AgySubagent is one conversation a session spawned, directly or through another subagent.
type AgySubagent struct {
	ID         string
	Parent     string
	Type, Role string
	SpawnStep  int
	Transcript string
}

// agyTranscriptFiles are the names agy writes one conversation under: its hooks report the full one,
// and transcript.jsonl has long contents cut.
var agyTranscriptFiles = []string{"transcript.jsonl", "transcript_full.jsonl"}

func agyBrainTranscript(brain, conversation, file string) string {
	return filepath.Join(brain, conversation, ".system_generated", "logs", file)
}

// AgySubagentsOf lists the subagents of the session whose transcript is at transcript, by id. It
// is none for a path that is not an Antigravity transcript. Their transcripts are the files of the
// same name.
func AgySubagentsOf(transcript string) []AgySubagent {
	dir := filepath.Dir(filepath.Dir(filepath.Dir(transcript)))
	brain, session := filepath.Dir(dir), filepath.Base(dir)
	file := filepath.Base(transcript)
	if filepath.Base(brain) != "brain" || !slices.Contains(agyTranscriptFiles, file) ||
		transcript != agyBrainTranscript(brain, session, file) {
		return nil
	}
	seen := map[string]bool{session: true}
	var found []AgySubagent
	for parents := []string{session}; len(parents) > 0; parents = parents[1:] {
		index := filepath.Join(brain, parents[0], ".system_generated", "subagents")
		entries, err := os.ReadDir(index)
		if err != nil {
			continue
		}
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || !e.Type().IsRegular() || !agyConversationID.MatchString(id) || seen[id] {
				continue
			}
			seen[id] = true
			child := AgySubagent{ID: id, Parent: parents[0], SpawnStep: -1, Transcript: agyBrainTranscript(brain, id, file)}
			child.describe(filepath.Join(index, e.Name()))
			found = append(found, child)
			parents = append(parents, id)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found
}

func (s *AgySubagent) describe(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	var index struct {
		Descriptor struct {
			TypeName string `json:"typeName"`
			Role     string `json:"role"`
		} `json:"subagentDescriptor"`
		SpawnStep *int `json:"spawnStepIndex"`
	}
	if json.NewDecoder(io.LimitReader(f, agySubagentFileMax)).Decode(&index) != nil {
		return
	}
	s.Type, s.Role = index.Descriptor.TypeName, index.Descriptor.Role
	if index.SpawnStep != nil {
		s.SpawnStep = *index.SpawnStep
	}
}

// agyCallsByStep names the call each result step of a transcript answers, as the normalizer does.
func agyCallsByStep(transcript string, normalizer *AgyTranscriptNormalizer) map[int]string {
	calls := map[int]string{}
	f, err := os.Open(transcript)
	if err != nil {
		return calls
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		var entry agyTranscriptEntry
		if json.Unmarshal([]byte(line), &entry) == nil {
			if entry.Type == "GENERIC" && len(normalizer.pendingToolCalls) > 0 {
				calls[entry.StepIndex] = normalizer.pendingToolCalls[0]
			}
			normalizer.OnWireLine(line)
		}
		if err != nil {
			return calls
		}
	}
}

func (s *AgentTranscriptService) importAgySidechains(buf *importBuffer, transcript, commandID, sessionID string) []SessionStat {
	children := AgySubagentsOf(transcript)
	calls := map[string]map[int]string{}
	paths := make([]string, len(children))
	for i, child := range children {
		paths[i] = child.Transcript
	}
	fits := buf.newestThatFit(paths)
	var stats []SessionStat
	for _, child := range children {
		if !isRegularFile(child.Transcript) {
			continue
		}
		spawned, ok := calls[child.Parent]
		if !ok {
			parent, normalizer := transcript, NewAgyTranscriptNormalizer(sessionID)
			if child.Parent != sessionID {
				parent = agyBrainTranscript(filepath.Join(filepath.Dir(transcript), "..", "..", ".."), child.Parent, filepath.Base(transcript))
				normalizer.AsSidechain(child.Parent)
			}
			spawned = agyCallsByStep(parent, normalizer)
			calls[child.Parent] = spawned
		}
		meta := sidechainMeta{agentType: truncateStr(child.Type, 255), description: truncateStr(child.Role, 1024),
			toolUseID: spawned[child.SpawnStep]}
		buf.skipping = !fits[child.Transcript]
		buf.add(agentMetaLine(child.ID, meta), time.Now().UTC())
		col := &statCollector{agentType: apigen.AgentTypeAgy}
		s.importJSONL(buf, child.Transcript, col, newTranscriptNormalizer(apigen.AgentTypeAgy, sessionID, child.ID))
		stats = append(stats, col.toStat(commandID, sessionID, child.ID, meta))
	}
	return stats
}
