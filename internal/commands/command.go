package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CommandKind indicates how a command's process is driven and rendered.
// Exact wire values match Java's CommandKind enum.
type CommandKind string

const (
	CommandKindTerminal CommandKind = "TERMINAL"
	CommandKindChat     CommandKind = "CHAT"
)

// CommandStatus is the lifecycle state of a launched command.
// Exact wire values match Java's CommandStatus enum.
type CommandStatus string

const (
	// CommandStatusRunning indicates the process is alive in the registry.
	CommandStatusRunning CommandStatus = "RUNNING"
	// CommandStatusExited indicates the process exited on its own.
	CommandStatusExited CommandStatus = "EXITED"
	// CommandStatusTerminated indicates the process was explicitly terminated via the registry.
	CommandStatusTerminated CommandStatus = "TERMINATED"
	// CommandStatusInterrupted is reserved for a command lost to a restart (wire compatibility).
	CommandStatusInterrupted CommandStatus = "INTERRUPTED"
)

// ParseCommandStatus parses a status string case-insensitively.
func ParseCommandStatus(raw string) (CommandStatus, error) {
	switch CommandStatus(strings.ToUpper(strings.TrimSpace(raw))) {
	case CommandStatusRunning:
		return CommandStatusRunning, nil
	case CommandStatusExited:
		return CommandStatusExited, nil
	case CommandStatusTerminated:
		return CommandStatusTerminated, nil
	case CommandStatusInterrupted:
		return CommandStatusInterrupted, nil
	default:
		return "", NewInvalidCommandRequestError("Invalid status: " + raw)
	}
}

// LogChannel identifies which stream a captured log line came from.
// Exact wire values match Java's LogChannel enum.
type LogChannel string

const (
	LogChannelStdin      LogChannel = "STDIN"
	LogChannelOutput     LogChannel = "OUTPUT"
	LogChannelStderr     LogChannel = "STDERR"
	LogChannelTranscript LogChannel = "TRANSCRIPT"
)

// ParseLogChannel parses a channel string case-insensitively.
func ParseLogChannel(raw string) (LogChannel, error) {
	switch LogChannel(strings.ToUpper(strings.TrimSpace(raw))) {
	case LogChannelStdin:
		return LogChannelStdin, nil
	case LogChannelOutput:
		return LogChannelOutput, nil
	case LogChannelStderr:
		return LogChannelStderr, nil
	case LogChannelTranscript:
		return LogChannelTranscript, nil
	default:
		return "", NewInvalidCommandRequestError("Invalid channel: " + raw)
	}
}

// LogSeverity is the per-line severity stamped on captured OUTPUT log lines.
// Exact wire values match Java's LogSeverity enum.
type LogSeverity string

const (
	LogSeverityInfo    LogSeverity = "INFO"
	LogSeverityWarning LogSeverity = "WARNING"
	LogSeverityError   LogSeverity = "ERROR"
)

// ParseLogSeverity parses a severity string case-insensitively.
func ParseLogSeverity(raw string) (LogSeverity, error) {
	switch LogSeverity(strings.ToUpper(strings.TrimSpace(raw))) {
	case LogSeverityInfo:
		return LogSeverityInfo, nil
	case LogSeverityWarning:
		return LogSeverityWarning, nil
	case LogSeverityError:
		return LogSeverityError, nil
	default:
		return "", NewInvalidCommandRequestError("Invalid severity: " + raw)
	}
}

// AgentSessionSource records how a session entered a command's agent session list.
// Exact wire values match Java's AgentSessionSource enum.
type AgentSessionSource string

const (
	AgentSessionSourcePinned   AgentSessionSource = "PINNED"
	AgentSessionSourceResumed  AgentSessionSource = "RESUMED"
	AgentSessionSourceForked   AgentSessionSource = "FORKED"
	AgentSessionSourceSwitched AgentSessionSource = "SWITCHED"
	AgentSessionSourceReported AgentSessionSource = "REPORTED"
)

// AgentSessionRef is one coding-agent session a command drove, in order.
type AgentSessionRef struct {
	SessionID           string             `json:"sessionId"`
	Source              AgentSessionSource `json:"source"`
	ForkedFromSessionID string             `json:"forkedFromSessionId,omitempty"`
	TranscriptPath      string             `json:"transcriptPath,omitempty"`
	RecordedAt          time.Time          `json:"recordedAt"`
}

// RedactedPlaceholder replaces secret substrings in stored command scripts.
const RedactedPlaceholder = "<redacted>"

// AgentLaunchMetadata carries what a launch records about itself beyond its script.
type AgentLaunchMetadata struct {
	AgentType    string
	AgentSurface string
	LaunchRecord string
	Redactions   []string
}

// Redact returns script with every non-blank redaction substring replaced by
// RedactedPlaceholder. The process runs the real script; the store keeps this.
func (m AgentLaunchMetadata) Redact(script string) string {
	if script == "" || len(m.Redactions) == 0 {
		return script
	}
	redacted := script
	for _, secret := range m.Redactions {
		if strings.TrimSpace(secret) != "" {
			redacted = strings.ReplaceAll(redacted, secret, RedactedPlaceholder)
		}
	}
	return redacted
}

// Command represents one process launched into this container.
// Treat returned values as immutable; use Finished / WithSession /
// ReplaceCurrentSession to derive updated copies.
type Command struct {
	ID                string
	Kind              CommandKind
	Branch            string
	CommitHash        string
	ActionID          string
	ActionName        string
	ExecuteScript     string
	Status            CommandStatus
	ExitCode          *int
	Interactive       bool
	AgentType         string
	AgentSurface      string
	AgentLaunchRecord string
	LaunchedAt        time.Time
	FinishedAt        *time.Time
	AgentSessions     []AgentSessionRef
}

// NewRunningCommand creates a freshly spawned Command in the RUNNING state.
func NewRunningCommand(
	id string,
	kind CommandKind,
	branch, commitHash, actionID, actionName, executeScript string,
	interactive bool,
	agentType, agentSurface, agentLaunchRecord string,
	launchedAt time.Time,
) Command {
	return Command{
		ID:                id,
		Kind:              kind,
		Branch:            branch,
		CommitHash:        commitHash,
		ActionID:          actionID,
		ActionName:        actionName,
		ExecuteScript:     executeScript,
		Status:            CommandStatusRunning,
		Interactive:       interactive,
		AgentType:         agentType,
		AgentSurface:      agentSurface,
		AgentLaunchRecord: agentLaunchRecord,
		LaunchedAt:        launchedAt,
		AgentSessions:     []AgentSessionRef{},
	}
}

// cloneSessions returns a detached copy of s (never nil).
func cloneSessions(s []AgentSessionRef) []AgentSessionRef {
	if len(s) == 0 {
		return []AgentSessionRef{}
	}
	out := make([]AgentSessionRef, len(s))
	copy(out, s)
	return out
}

// Finished returns a copy of c transitioned to endState with code and timestamp at.
func (c Command) Finished(endState CommandStatus, code int, at time.Time) Command {
	out := c
	out.Status = endState
	exitCode := code
	out.ExitCode = &exitCode
	finishedAt := at
	out.FinishedAt = &finishedAt
	out.AgentSessions = cloneSessions(c.AgentSessions)
	return out
}

// WithSession returns a copy of c with session appended. Appending the session
// that is already last is a no-op (matching Java's Command.withSession).
func (c Command) WithSession(session AgentSessionRef) Command {
	if n := len(c.AgentSessions); n > 0 && c.AgentSessions[n-1].SessionID == session.SessionID {
		out := c
		out.AgentSessions = cloneSessions(c.AgentSessions)
		return out
	}
	out := c
	grown := make([]AgentSessionRef, len(c.AgentSessions)+1)
	copy(grown, c.AgentSessions)
	grown[len(c.AgentSessions)] = session
	out.AgentSessions = grown
	return out
}

// ReplaceCurrentSession returns a copy of c with its last session entry replaced.
func (c Command) ReplaceCurrentSession(replacement AgentSessionRef) Command {
	out := c
	sessions := cloneSessions(c.AgentSessions)
	if len(sessions) == 0 {
		sessions = []AgentSessionRef{replacement}
	} else {
		sessions[len(sessions)-1] = replacement
	}
	out.AgentSessions = sessions
	return out
}

// CurrentSession returns the last agent session entry, or nil if none exists.
func (c Command) CurrentSession() *AgentSessionRef {
	if len(c.AgentSessions) == 0 {
		return nil
	}
	ref := c.AgentSessions[len(c.AgentSessions)-1]
	return &ref
}

// IsRunning reports whether c is currently in the RUNNING state.
func (c Command) IsRunning() bool {
	return c.Status == CommandStatusRunning
}

// CommandLogLine is one captured line of a command's log.
type CommandLogLine struct {
	Sequence  int64
	Channel   LogChannel
	Content   string
	Severity  LogSeverity
	Timestamp time.Time
}

// ResolvedAction is a declared action ready to launch.
type ResolvedAction struct {
	ID            string
	Name          string
	ExecuteScript string
	Interactive   bool
	Environment   map[string]string
}

// ActionResolver resolves declared actions from .qits-config.yml.
type ActionResolver interface {
	Resolve(actionID string) (ResolvedAction, bool)
	Actions() []ResolvedAction
}

// CheckoutContext supplies the branch and commit hash checked out at launch.
type CheckoutContext interface {
	Branch() string
	CommitHash() string
}

// CommandOutputSink is a destination for a command's terminal or chat output.
// Implementations must be safe to call under the session lock (i.e. non-blocking).
type CommandOutputSink interface {
	Write(data string)
	IsOpen() bool
}

// CommandExitListener is notified once when a registry process ends.
type CommandExitListener func(commandID string, exitCode int, terminatedManually bool)

// CommandChangeListener is notified whenever the command list changes.
// Must not block — it runs on capture and reader threads.
type CommandChangeListener func()

// CommandLogWriter is the write sink for captured command log lines.
type CommandLogWriter interface {
	Append(commandID string, sequence int64, channel LogChannel, content string, timestamp time.Time)
}

// TimedLine is one recorded log line returned by CommandLogReader.
type TimedLine struct {
	Seq       int64
	Content   string
	Timestamp time.Time
}

// CommandLogReader is the read side of the command log used by ChatSession.Attach.
type CommandLogReader interface {
	TranscriptLines(commandID string) []TimedLine
	OutputLinesBefore(commandID string, sequenceExclusive int64) []TimedLine
}

// LogLineClassifier classifies a raw captured OUTPUT line into a LogSeverity.
// Return ("", false) for routine unclassified output.
type LogLineClassifier func(rawLine string) (LogSeverity, bool)

// Sentinel errors returned by CommandRegistry and CommandService.
var (
	ErrCommandNotFound       = errors.New("command not found")
	ErrCheckoutUnavailable   = errors.New("checkout unavailable")
	ErrInvalidCommandRequest = errors.New("invalid command request")
)

type domainError struct {
	sentinel error
	message  string
}

func (e *domainError) Error() string { return e.message }
func (e *domainError) Unwrap() error { return e.sentinel }

// NewCommandNotFoundError creates an error matching ErrCommandNotFound.
func NewCommandNotFoundError(msg string) error {
	return &domainError{sentinel: ErrCommandNotFound, message: msg}
}

// NewCheckoutUnavailableError creates an error matching ErrCheckoutUnavailable.
func NewCheckoutUnavailableError(msg string) error {
	return &domainError{sentinel: ErrCheckoutUnavailable, message: msg}
}

// NewInvalidCommandRequestError creates an error matching ErrInvalidCommandRequest.
func NewInvalidCommandRequestError(msg string) error {
	return &domainError{sentinel: ErrInvalidCommandRequest, message: msg}
}

// --- JSON wire format matching Java's CommandJson verbatim ---------------------

// CommandJSON matches Java's CommandJson.command(...) / host CommandDto wire shape.
type CommandJSON struct {
	ID                string                `json:"id"`
	RepoID            string                `json:"repoId"`
	WorkspaceID       string                `json:"workspaceId"`
	Branch            string                `json:"branch"`
	ActionName        string                `json:"actionName"`
	Status            CommandStatus         `json:"status"`
	Interactive       bool                  `json:"interactive"`
	Kind              CommandKind           `json:"kind"`
	LaunchedAt        string                `json:"launchedAt"`
	AgentSessions     []AgentSessionRefJSON `json:"agentSessions"`
	CommitHash        string                `json:"commitHash,omitempty"`
	ShortCommitHash   string                `json:"shortCommitHash,omitempty"`
	ActionID          string                `json:"actionId,omitempty"`
	AgentSurface      string                `json:"agentSurface,omitempty"`
	AgentLaunchRecord json.RawMessage       `json:"agentLaunchRecord,omitempty"`
	ExitCode          *int                  `json:"exitCode,omitempty"`
	FinishedAt        string                `json:"finishedAt,omitempty"`
}

// AgentSessionRefJSON matches Java's CommandJson.agentSession(...) wire shape.
type AgentSessionRefJSON struct {
	SessionID           string             `json:"sessionId"`
	Source              AgentSessionSource `json:"source"`
	RecordedAt          string             `json:"recordedAt"`
	ForkedFromSessionID string             `json:"forkedFromSessionId,omitempty"`
	TranscriptPath      string             `json:"transcriptPath,omitempty"`
}

// CommandEnvelope is the {"command": ...} wrapper used by POST responses and list entries.
type CommandEnvelope struct {
	Command CommandJSON `json:"command"`
}

// ListCommandsResponse matches GET /commands: {"entries": [{"command": ...}]}.
type ListCommandsResponse struct {
	Entries []CommandEnvelope `json:"entries"`
}

// CommandLogLineJSON matches Java's CommandJson.log(...) entry shape.
type CommandLogLineJSON struct {
	Sequence  int64       `json:"sequence"`
	Channel   LogChannel  `json:"channel"`
	Content   string      `json:"content"`
	Timestamp string      `json:"timestamp"`
	Severity  LogSeverity `json:"severity,omitempty"`
}

// CommandLogResponse matches GET /commands/{id}/log: {"lines": [...]}.
type CommandLogResponse struct {
	Lines []CommandLogLineJSON `json:"lines"`
}

// ShortCommitHash returns the first 7 chars of commitHash (or the full string if shorter).
func ShortCommitHash(commitHash string) string {
	if len(commitHash) >= 7 {
		return commitHash[:7]
	}
	return commitHash
}

// formatISO formats t in UTC RFC3339Nano matching Java's Instant.toString().
func formatISO(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// ToJSON converts a Command into the exact CommandDto wire representation,
// injecting repoID and workspaceID as Java's CommandJson does.
func (c Command) ToJSON(repoID, workspaceID string) CommandJSON {
	sessions := make([]AgentSessionRefJSON, len(c.AgentSessions))
	for i, s := range c.AgentSessions {
		sessions[i] = AgentSessionRefJSON{
			SessionID:           s.SessionID,
			Source:              s.Source,
			RecordedAt:          formatISO(s.RecordedAt),
			ForkedFromSessionID: s.ForkedFromSessionID,
			TranscriptPath:      s.TranscriptPath,
		}
	}
	out := CommandJSON{
		ID:              c.ID,
		RepoID:          repoID,
		WorkspaceID:     workspaceID,
		Branch:          c.Branch,
		ActionName:      c.ActionName,
		Status:          c.Status,
		Interactive:     c.Interactive,
		Kind:            c.Kind,
		LaunchedAt:      formatISO(c.LaunchedAt),
		AgentSessions:   sessions,
		CommitHash:      c.CommitHash,
		ShortCommitHash: ShortCommitHash(c.CommitHash),
		ActionID:        c.ActionID,
		AgentSurface:    c.AgentSurface,
		ExitCode:        c.ExitCode,
	}
	if c.FinishedAt != nil {
		out.FinishedAt = formatISO(*c.FinishedAt)
	}
	if rec := strings.TrimSpace(c.AgentLaunchRecord); rec != "" {
		// Only emit if it decodes as a JSON object (matching CommandJson.putLaunchRecord).
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(rec), &obj) == nil && obj != nil {
			out.AgentLaunchRecord = json.RawMessage(rec)
		}
	}
	return out
}

// ToListCommandsResponse wraps commands in {"entries": [{"command": ...}]}.
func ToListCommandsResponse(cmds []Command, repoID, workspaceID string) ListCommandsResponse {
	entries := make([]CommandEnvelope, len(cmds))
	for i, c := range cmds {
		entries[i] = CommandEnvelope{Command: c.ToJSON(repoID, workspaceID)}
	}
	return ListCommandsResponse{Entries: entries}
}

// ToCommandResponse wraps a single command in {"command": ...}.
func ToCommandResponse(c Command, repoID, workspaceID string) CommandEnvelope {
	return CommandEnvelope{Command: c.ToJSON(repoID, workspaceID)}
}

// ToCommandLogResponse converts captured lines into {"lines": [...]}.
func ToCommandLogResponse(lines []CommandLogLine) CommandLogResponse {
	out := make([]CommandLogLineJSON, len(lines))
	for i, l := range lines {
		out[i] = CommandLogLineJSON{
			Sequence:  l.Sequence,
			Channel:   l.Channel,
			Content:   l.Content,
			Timestamp: formatISO(l.Timestamp),
			Severity:  l.Severity,
		}
	}
	return CommandLogResponse{Lines: out}
}

// IsErrorResultLine mirrors Java's ErrorResultLines.isErrorResult:
// true when line is a JSON object with type=="result" and (is_error==true or subtype=="error").
func IsErrorResultLine(line string) bool {
	if !strings.Contains(line, `"type":"result"`) {
		return false
	}
	var node struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal([]byte(line), &node); err != nil {
		return false
	}
	return node.Type == "result" && (node.IsError || node.Subtype == "error")
}

// String implements fmt.Stringer for CommandStatus.
func (s CommandStatus) String() string { return string(s) }

// String implements fmt.Stringer for CommandKind.
func (k CommandKind) String() string { return string(k) }

// String implements fmt.Stringer for LogChannel.
func (c LogChannel) String() string { return string(c) }

// String implements fmt.Stringer for LogSeverity.
func (s LogSeverity) String() string { return string(s) }

// String implements fmt.Stringer for AgentSessionSource.
func (s AgentSessionSource) String() string { return string(s) }

var _ = fmt.Sprintf
