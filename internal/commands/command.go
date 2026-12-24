package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
)

// ParseCommandStatus parses a status string case-insensitively.
func ParseCommandStatus(raw string) (apigen.CommandStatus, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case apigen.CommandStatusRunning.String():
		return apigen.CommandStatusRunning, nil
	case apigen.CommandStatusExited.String():
		return apigen.CommandStatusExited, nil
	case apigen.CommandStatusTerminated.String():
		return apigen.CommandStatusTerminated, nil
	case apigen.CommandStatusInterrupted.String():
		return apigen.CommandStatusInterrupted, nil
	default:
		return apigen.CommandStatus{}, NewInvalidCommandRequestError("Invalid status: " + raw)
	}
}

// ParseLogChannel parses a channel string case-insensitively.
func ParseLogChannel(raw string) (apigen.LogChannel, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case apigen.LogChannelStdin.String():
		return apigen.LogChannelStdin, nil
	case apigen.LogChannelOutput.String():
		return apigen.LogChannelOutput, nil
	case apigen.LogChannelStderr.String():
		return apigen.LogChannelStderr, nil
	case apigen.LogChannelTranscript.String():
		return apigen.LogChannelTranscript, nil
	default:
		return apigen.LogChannel{}, NewInvalidCommandRequestError("Invalid channel: " + raw)
	}
}

// ParseLogSeverity parses a severity string case-insensitively.
func ParseLogSeverity(raw string) (apigen.LogSeverity, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case apigen.LogSeverityInfo.String():
		return apigen.LogSeverityInfo, nil
	case apigen.LogSeverityWarning.String():
		return apigen.LogSeverityWarning, nil
	case apigen.LogSeverityError.String():
		return apigen.LogSeverityError, nil
	default:
		return apigen.LogSeverity{}, NewInvalidCommandRequestError("Invalid severity: " + raw)
	}
}

// AgentSessionRef is one coding-agent session a command drove, in order.
type AgentSessionRef struct {
	SessionID           string                    `json:"sessionId"`
	Source              apigen.AgentSessionSource `json:"source"`
	ForkedFromSessionID string                    `json:"forkedFromSessionId,omitempty"`
	TranscriptPath      string                    `json:"transcriptPath,omitempty"`
	RecordedAt          time.Time                 `json:"recordedAt"`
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
	Kind              apigen.CommandKind
	Branch            string
	CommitHash        string
	ActionID          string
	ActionName        string
	ExecuteScript     string
	Status            apigen.CommandStatus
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
	kind apigen.CommandKind,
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
		Status:            apigen.CommandStatusRunning,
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
func (c Command) Finished(endState apigen.CommandStatus, code int, at time.Time) Command {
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
	return c.Status == apigen.CommandStatusRunning
}

// CommandLogLine is one captured line of a command's log.
type CommandLogLine struct {
	Sequence  int64
	Channel   apigen.LogChannel
	Content   string
	Severity  apigen.LogSeverity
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
	Append(commandID string, sequence int64, channel apigen.LogChannel, content string, timestamp time.Time)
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
type LogLineClassifier func(rawLine string) (apigen.LogSeverity, bool)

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

// The shapes of the API, as docs/openapi.yml has them.
type (
	CommandJSON          = apigen.Command
	AgentSessionRefJSON  = apigen.AgentSessionRef
	CommandEnvelope      = apigen.CommandEnvelope
	ListCommandsResponse = apigen.CommandList
	CommandLogLineJSON   = apigen.CommandLogLine
	CommandLogResponse   = apigen.CommandLog
)

// ShortCommitHash returns the first 7 chars of commitHash (or the full string if shorter).
func ShortCommitHash(commitHash string) string {
	if len(commitHash) >= 7 {
		return commitHash[:7]
	}
	return commitHash
}

// formatISO formats t in UTC RFC3339Nano matching Java's Instant.toString().
// ToJSON converts a Command into the exact CommandDto wire representation,
// with the workspace's id beside the command's own fields.
func (c Command) ToJSON(workspaceID string) CommandJSON {
	sessions := make([]AgentSessionRefJSON, len(c.AgentSessions))
	for i, s := range c.AgentSessions {
		sessions[i] = AgentSessionRefJSON{
			SessionID:           s.SessionID,
			Source:              s.Source,
			RecordedAt:          s.RecordedAt.UTC(),
			ForkedFromSessionID: s.ForkedFromSessionID,
			TranscriptPath:      s.TranscriptPath,
		}
	}
	out := CommandJSON{
		ID:              c.ID,
		WorkspaceID:     workspaceID,
		Branch:          c.Branch,
		ActionName:      c.ActionName,
		Status:          c.Status,
		Interactive:     c.Interactive,
		Kind:            c.Kind,
		LaunchedAt:      c.LaunchedAt.UTC(),
		AgentSessions:   sessions,
		CommitHash:      c.CommitHash,
		ShortCommitHash: ShortCommitHash(c.CommitHash),
		ActionID:        c.ActionID,
		AgentSurface:    enum.Of(apigen.ParseAgentSurface, c.AgentSurface),
		ExitCode:        Int64Of(c.ExitCode),
	}
	if c.FinishedAt != nil {
		at := c.FinishedAt.UTC()
		out.FinishedAt = &at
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
func ToListCommandsResponse(cmds []Command, workspaceID string) ListCommandsResponse {
	entries := make([]CommandEnvelope, len(cmds))
	for i, c := range cmds {
		entries[i] = CommandEnvelope{Command: c.ToJSON(workspaceID)}
	}
	return ListCommandsResponse{Entries: entries}
}

// ToCommandResponse wraps a single command in {"command": ...}.
func ToCommandResponse(c Command, workspaceID string) CommandEnvelope {
	return CommandEnvelope{Command: c.ToJSON(workspaceID)}
}

// ToCommandLogResponse converts captured lines into {"lines": [...]}.
func ToCommandLogResponse(lines []CommandLogLine) CommandLogResponse {
	out := make([]CommandLogLineJSON, len(lines))
	for i, l := range lines {
		out[i] = CommandLogLineJSON{
			Sequence:  l.Sequence,
			Channel:   l.Channel,
			Content:   l.Content,
			Timestamp: l.Timestamp.UTC(),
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
// String implements fmt.Stringer for CommandKind.
// String implements fmt.Stringer for LogChannel.
// String implements fmt.Stringer for LogSeverity.
// String implements fmt.Stringer for AgentSessionSource.
var _ = fmt.Sprintf

// Int64Of is n as an answer has it.
func Int64Of(n *int) *int64 {
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}
