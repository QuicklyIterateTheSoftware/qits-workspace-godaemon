// Package workspacemode implements the standalone core building blocks of the
// workspace-mode daemon (protocol codec, environment config, checkout config
// parser/holder, guarded git execution, commit guard, repository provisioner,
// cgroup v2 memory inspection, per-agent config checkout, and MCP server specs).
package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// CapabilityVersion is the capability announced in Hello frames (DaemonProtocol.CAPABILITY_VERSION).
//
// 15: several workers can share the workspace (qits-5553). qits-workspaces puts no second one beside an older daemon.
const CapabilityVersion = 15

// TunnelCapabilityVersion is the first capability whose daemon serves a reverse-tunnel stream.
const TunnelCapabilityVersion = 4

// ProvisionCorrelationID tags CommandChunk frames emitted during self-provisioning.
const ProvisionCorrelationID = "provision"

// Control-socket frame "type" values (DaemonProtocol.Type).
const (
	// daemon -> service
	TypeHello            = "hello"
	TypeHeartbeat        = "heartbeat"
	TypeClientLog        = "clientLog"
	TypeCommandChunk     = "commandChunk"
	TypeCommandExit      = "commandExit"
	TypeWorkspaceInfo    = "workspaceInfo"
	TypeProvisioned      = "provisioned"
	TypeProvisionFailed  = "provisionFailed"
	TypeConfigView       = "configView"
	TypeGitStatus        = "gitStatus"
	TypeAgentActivity    = "agentActivity"
	TypeWorkspaceChanged = "workspaceChanged"
	TypeAgentBranch      = "agentBranchPushed"
	TypeAgentPushRefused = "agentPushRefused" // not of the Java protocol (qits-5113)
	TypeAgentHarnessExit = "agentHarnessExit"
	TypeTranscriptChunk  = "transcriptChunk"
	// service -> daemon
	TypeAck              = "ack"
	TypeRunCommand       = "runCommand"
	TypeDescribe         = "describe"
	TypeDescribeConfig   = "describeConfig"
	TypePullBranch       = "pullBranch"
	TypeOpenStream       = "openStream"
	TypeTranscriptResync = "transcriptResync"
	TypeAgentUsageLimit  = "agentUsageLimit" // not of the Java protocol (qits-5705)
)

// Agent states carried by AgentActivity (DaemonProtocol.AgentState).
const (
	StateIdle    = "IDLE"
	StateBusy    = "BUSY"
	StateWaiting = "WAITING"
	StateEnded   = "ENDED"
)

// Hook events synthesized by the daemon without a harness hook (DaemonProtocol.AgentEvent).
const (
	EventOomKilled = "OomKilled"
	EventKilled    = "Killed"
)

// AgentHarnessExit stoppedBy values and remoteArchive no-archive marker.
const (
	StoppedByDaemonRemove = "DAEMON_REMOVE"
	StoppedByDaemonYield  = "DAEMON_YIELD"
	StoppedByKilled       = "KILLED"
	StoppedBySelf         = "SELF"
	NoArchive             = "NONE"
)

// Output stream names for CommandChunk (Stream enum).
const (
	StreamStdout = "STDOUT"
	StreamStderr = "STDERR"
)

// TargetAPI is the default OpenStream target and is omitted on the wire.
const TargetAPI = "API"

// Transcript file identifiers (TranscriptFiles).
const (
	TranscriptMain      = "main"
	TranscriptSubagents = "subagents"
)

// Message is a single control-socket frame.
type Message interface {
	Type() string
}

// Hello is the daemon's handshake frame.
type Hello struct {
	WorkspaceID, RepoID, Branch, Parent *string
	CapabilityVersion                   int
	DaemonVersion, DaemonBuildTime      *string
}

// Heartbeat is the daemon's liveness ping.
type Heartbeat struct{ WorkspaceID *string }

// DaemonLog is a line of the daemon's own log (type clientLog).
type DaemonLog struct{ Level, Message *string }

// CommandChunk carries stdout or stderr from a RunCommand or self-provisioning.
type CommandChunk struct {
	CorrelationID *string
	Stream        string
	Text          *string
}

// CommandExit terminates a RunCommand.
type CommandExit struct {
	CorrelationID *string
	ExitCode      int
}

// WorkspaceInfo answers a Describe.
type WorkspaceInfo struct {
	WorkspaceID, RepoID, Branch, Parent, Head *string
	Dirty                                     bool
}

// Provisioned reports successful self-provisioning of the base clone.
type Provisioned struct{ WorkspaceID, Head *string }

// ProvisionFailed reports failed self-provisioning of the base clone.
type ProvisionFailed struct{ WorkspaceID, Message *string }

// ConfigView answers a DescribeConfig.
type ConfigView struct {
	WorkspaceID, CorrelationID, ConfigJSON, Warning *string
}

// GitStatus is the legacy pre-capability-10 status frame.
type GitStatus struct {
	WorkspaceID *string
	Clean       bool
	Head        *string
}

// UsageLimit is a stop at a usage limit. The times are epoch milliseconds. ResetsAt and Window, FIVE_HOUR or WEEKLY,
// are nil when the harness does not say them.
type UsageLimit struct {
	Since    int64
	ResetsAt *int64
	Window   *string
}

// AgentActivity carries a coding agent's hook or daemon-synthesized kill event.
type AgentActivity struct {
	CommandID, SessionID, State, HookEvent, Source, TranscriptPath *string
	At                                                             int64
	ExitCode                                                       *int
	Message                                                        *string
	AwaitingInput                                                  *bool
	AgentID                                                        *string
	BackgroundWork                                                 *bool
	// DialogSince is since when, in epoch milliseconds, the harness shows a dialog that only a person can
	// answer (qits-5596). Nil when none is open. The same dialog keeps its value.
	DialogSince *int64
	// UsageLimit is there while the harness waits for the reset of a usage limit at which it stopped (qits-5718).
	UsageLimit *UsageLimit
	// StoppedOnError: the turn ended with an error that names no quota. qits-workspaces knows whether a limit is used up.
	StoppedOnError bool

	// Not sent. Seq numbers the hooks, and a replayed frame keeps its number; Prompt is a
	// UserPromptSubmit's text, and PromptID the turn that a hook belongs to. Notification is that hook's type.
	Seq          uint64
	Prompt       string
	PromptID     string
	Notification string
	// Synthetic: no hook of the harness, only what is shown of it (HookWebhook.SyntheticSessionStart).
	Synthetic bool
}

// AgentBranchPushed reports a branch pushed for an agent.
// ProjectSlug is the project of the repository, nil when it is not known: two projects can have
// repositories of one name.
type AgentBranchPushed struct{ AgentID, Repository, Branch, SHA, ProjectSlug *string }

// The AgentPushRefused kinds.
const (
	// PushRefused: the git host refused the push by one of its rules.
	PushRefused = "REFUSED"
	// PushDiverged: the branch at the git host has commits that this one lacks.
	PushDiverged = "DIVERGED"
)

// AgentPushRefused reports, once per head, a branch whose push was refused for good. Reason is what
// the git host and git wrote, without a credential. ProjectSlug is as in AgentBranchPushed.
type AgentPushRefused struct{ AgentID, Repository, Branch, SHA, Kind, Reason, ProjectSlug *string }

// AgentHarnessExit reports a settled agent harness command.
type AgentHarnessExit struct {
	AgentID, CommandID, AgentType, Status *string
	ExitCode                              *int
	StoppedBy                             *string
	At                                    *time.Time
	RemoteSession, RemoteArchive          *string
}

// TranscriptChunk carries bytes appended to a session's transcript file.
type TranscriptChunk struct {
	AgentID, CommandID, SessionID, File *string
	Offset                              int64
	Data                                string
}

// WorkspaceChanged notifies the service that a workspace view changed.
type WorkspaceChanged struct{ WorkspaceID, Topic *string }

// Ack acknowledges a Hello.
type Ack struct{}

// EnvVar is a single ordered RunCommand environment entry.
type EnvVar struct {
	Name  string
	Value *string
}

// RunCommand requests command execution inside the container.
type RunCommand struct {
	CorrelationID *string
	Argv          []string
	Cwd           *string
	Env           []EnvVar
}

// Describe requests a WorkspaceInfo frame.
type Describe struct{ CorrelationID *string }

// DescribeConfig requests a ConfigView frame.
type DescribeConfig struct{ CorrelationID *string }

// PullBranch hints that a ref moved on the git host.
type PullBranch struct{ CorrelationID, Branch *string }

// OpenStream requests a reverse-tunnel stream back to Path targeting Target.
type OpenStream struct {
	Nonce, Path *string
	Target      string
}

// TranscriptResync tells the daemon where the host's archived transcript ends.
type TranscriptResync struct {
	SessionID, File *string
	Size            int64
}

// AgentUsageLimit tells the daemon that the harness of a command waits for the reset of a usage limit, although its
// frame said StoppedOnError alone. Since is that frame's At. A daemon from before drops it.
type AgentUsageLimit struct {
	CommandID  *string
	UsageLimit UsageLimit
}

func (Hello) Type() string             { return TypeHello }
func (Heartbeat) Type() string         { return TypeHeartbeat }
func (DaemonLog) Type() string         { return TypeClientLog }
func (CommandChunk) Type() string      { return TypeCommandChunk }
func (CommandExit) Type() string       { return TypeCommandExit }
func (WorkspaceInfo) Type() string     { return TypeWorkspaceInfo }
func (Provisioned) Type() string       { return TypeProvisioned }
func (ProvisionFailed) Type() string   { return TypeProvisionFailed }
func (ConfigView) Type() string        { return TypeConfigView }
func (GitStatus) Type() string         { return TypeGitStatus }
func (AgentActivity) Type() string     { return TypeAgentActivity }
func (AgentBranchPushed) Type() string { return TypeAgentBranch }
func (AgentPushRefused) Type() string  { return TypeAgentPushRefused }
func (AgentHarnessExit) Type() string  { return TypeAgentHarnessExit }
func (TranscriptChunk) Type() string   { return TypeTranscriptChunk }
func (WorkspaceChanged) Type() string  { return TypeWorkspaceChanged }
func (Ack) Type() string               { return TypeAck }
func (RunCommand) Type() string        { return TypeRunCommand }
func (Describe) Type() string          { return TypeDescribe }
func (DescribeConfig) Type() string    { return TypeDescribeConfig }
func (PullBranch) Type() string        { return TypePullBranch }
func (OpenStream) Type() string        { return TypeOpenStream }
func (TranscriptResync) Type() string  { return TypeTranscriptResync }
func (AgentUsageLimit) Type() string   { return TypeAgentUsageLimit }

// S returns a pointer to s for nullable protocol string fields.
func S(s string) *string { return &s }

// V dereferences s, returning "" when s is nil.
func V(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

var (
	sidechainFilePattern = regexp.MustCompile(`^subagents/agent-[A-Za-z0-9_-]+\.jsonl$`)
	sessionIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidTranscriptFile reports whether file is "main" or a valid subagent sidechain path.
func ValidTranscriptFile(file string) bool {
	return file == TranscriptMain || sidechainFilePattern.MatchString(file)
}

// ValidSessionID reports whether id is safe to build a transcript path from.
func ValidSessionID(id string) bool {
	return sessionIDPattern.MatchString(id) && !strings.Contains(id, "..")
}

// Encode serializes m byte-for-byte identically to Java's DaemonCodec and Jackson.
func Encode(m Message) ([]byte, error) {
	w := &jsonWriter{}
	w.b = append(w.b, '{')
	w.str("type", S(m.Type()))
	switch m := m.(type) {
	case Hello:
		w.str("workspaceId", m.WorkspaceID)
		w.str("repoId", m.RepoID)
		w.str("branch", m.Branch)
		w.str("parent", m.Parent)
		w.num("capabilityVersion", int64(m.CapabilityVersion))
		w.str("daemonVersion", m.DaemonVersion)
		w.str("daemonBuildTime", m.DaemonBuildTime)
	case Heartbeat:
		w.str("workspaceId", m.WorkspaceID)
	case DaemonLog:
		w.str("level", m.Level)
		w.str("message", m.Message)
	case CommandChunk:
		if m.Stream != StreamStdout && m.Stream != StreamStderr {
			return nil, fmt.Errorf("workspacemode: command chunk stream %q", m.Stream)
		}
		w.str("correlationId", m.CorrelationID)
		w.str("stream", S(m.Stream))
		w.str("text", m.Text)
	case CommandExit:
		w.str("correlationId", m.CorrelationID)
		w.num("exitCode", int64(m.ExitCode))
	case WorkspaceInfo:
		w.str("workspaceId", m.WorkspaceID)
		w.str("repoId", m.RepoID)
		w.str("branch", m.Branch)
		w.str("parent", m.Parent)
		w.str("head", m.Head)
		w.boolean("dirty", m.Dirty)
	case Provisioned:
		w.str("workspaceId", m.WorkspaceID)
		w.str("head", m.Head)
	case ProvisionFailed:
		w.str("workspaceId", m.WorkspaceID)
		w.str("message", m.Message)
	case ConfigView:
		w.str("workspaceId", m.WorkspaceID)
		w.str("correlationId", m.CorrelationID)
		w.str("configJson", m.ConfigJSON)
		w.str("warning", m.Warning)
	case WorkspaceChanged:
		w.str("workspaceId", m.WorkspaceID)
		w.str("topic", m.Topic)
	case GitStatus:
		w.str("workspaceId", m.WorkspaceID)
		w.boolean("clean", m.Clean)
		w.str("head", m.Head)
	case AgentActivity:
		w.str("commandId", m.CommandID)
		w.str("sessionId", m.SessionID)
		w.str("state", m.State)
		w.str("hookEvent", m.HookEvent)
		w.str("source", m.Source)
		w.str("transcriptPath", m.TranscriptPath)
		w.num("at", m.At)
		if m.ExitCode != nil {
			w.num("exitCode", int64(*m.ExitCode))
		}
		if m.Message != nil {
			w.str("message", m.Message)
		}
		if m.AwaitingInput != nil {
			w.boolean("awaitingInput", *m.AwaitingInput)
		}
		if m.AgentID != nil {
			w.str("agentId", m.AgentID)
		}
		if m.BackgroundWork != nil {
			w.boolean("backgroundWork", *m.BackgroundWork)
		}
		if m.DialogSince != nil {
			w.num("dialogSince", *m.DialogSince)
		}
		if m.UsageLimit != nil {
			w.usageLimit(*m.UsageLimit)
		}
		if m.StoppedOnError {
			w.boolean("stoppedOnError", true)
		}
	case AgentBranchPushed:
		w.str("agentId", m.AgentID)
		w.str("repository", m.Repository)
		w.str("branch", m.Branch)
		w.str("sha", m.SHA)
		if m.ProjectSlug != nil {
			w.str("projectSlug", m.ProjectSlug)
		}
	case AgentPushRefused:
		w.str("agentId", m.AgentID)
		w.str("repository", m.Repository)
		w.str("branch", m.Branch)
		w.str("sha", m.SHA)
		w.str("kind", m.Kind)
		w.str("reason", m.Reason)
		if m.ProjectSlug != nil {
			w.str("projectSlug", m.ProjectSlug)
		}
	case AgentHarnessExit:
		w.str("agentId", m.AgentID)
		w.str("commandId", m.CommandID)
		w.str("agentType", m.AgentType)
		w.str("status", m.Status)
		w.optNum("exitCode", m.ExitCode)
		w.str("stoppedBy", m.StoppedBy)
		if m.At == nil {
			w.null("at")
		} else {
			w.num("at", m.At.UnixMilli())
		}
		if m.RemoteSession != nil {
			w.str("remoteSession", m.RemoteSession)
		}
		if m.RemoteArchive != nil {
			w.str("remoteArchive", m.RemoteArchive)
		}
	case TranscriptChunk:
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if m.Offset < 0 {
			return nil, errors.New("workspacemode: transcript chunk offset is negative")
		}
		if m.AgentID != nil {
			w.str("agentId", m.AgentID)
		}
		w.str("commandId", m.CommandID)
		w.str("sessionId", m.SessionID)
		w.str("file", m.File)
		w.num("offset", m.Offset)
		w.str("data", &m.Data)
	case Ack:
	case RunCommand:
		w.str("correlationId", m.CorrelationID)
		w.key("argv")
		w.b = append(w.b, '[')
		for i, a := range m.Argv {
			if i > 0 {
				w.b = append(w.b, ',')
			}
			w.b = appendJSONString(w.b, a)
		}
		w.b = append(w.b, ']')
		w.str("cwd", m.Cwd)
		w.key("env")
		w.b = append(w.b, '{')
		for i, e := range m.Env {
			if i > 0 {
				w.b = append(w.b, ',')
			}
			w.b = appendJSONString(w.b, e.Name)
			w.b = append(w.b, ':')
			w.b = appendNullableJSONString(w.b, e.Value)
		}
		w.b = append(w.b, '}')
	case Describe:
		w.str("correlationId", m.CorrelationID)
	case DescribeConfig:
		w.str("correlationId", m.CorrelationID)
	case PullBranch:
		w.str("correlationId", m.CorrelationID)
		w.str("branch", m.Branch)
	case OpenStream:
		if m.Target != "" && m.Target != TargetAPI {
			return nil, fmt.Errorf("workspacemode: unknown stream target %q", m.Target)
		}
		w.str("nonce", m.Nonce)
		w.str("path", m.Path)
	case TranscriptResync:
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if m.Size < 0 {
			return nil, errors.New("workspacemode: transcript resync size is negative")
		}
		w.str("sessionId", m.SessionID)
		w.str("file", m.File)
		w.num("size", m.Size)
	case AgentUsageLimit:
		w.str("commandId", m.CommandID)
		w.usageLimit(m.UsageLimit)
	default:
		return nil, fmt.Errorf("workspacemode: cannot encode %T", m)
	}
	w.b = append(w.b, '}')
	return w.b, nil
}

// Decode parses a JSON control-socket frame identically to Java's DaemonCodec.decode.
func Decode(data []byte) (Message, error) {
	var f jsonFields
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("workspacemode: not a JSON object: %w", err)
	}
	if f == nil {
		return nil, errors.New("workspacemode: not a JSON object")
	}
	typ := f.str("type")
	if typ == nil {
		return nil, errors.New("workspacemode: the frame has no 'type' field")
	}
	switch *typ {
	case TypeHello:
		return Hello{
			WorkspaceID:       f.str("workspaceId"),
			RepoID:            f.str("repoId"),
			Branch:            f.str("branch"),
			Parent:            f.str("parent"),
			CapabilityVersion: f.intVal("capabilityVersion"),
			DaemonVersion:     f.str("daemonVersion"),
			DaemonBuildTime:   f.str("daemonBuildTime"),
		}, nil
	case TypeHeartbeat:
		return Heartbeat{WorkspaceID: f.str("workspaceId")}, nil
	case TypeClientLog:
		return DaemonLog{Level: f.str("level"), Message: f.str("message")}, nil
	case TypeCommandChunk:
		stream := f.str("stream")
		if stream == nil || (*stream != StreamStdout && *stream != StreamStderr) {
			return nil, fmt.Errorf("workspacemode: command chunk stream %v", stream)
		}
		return CommandChunk{
			CorrelationID: f.str("correlationId"),
			Stream:        *stream,
			Text:          f.str("text"),
		}, nil
	case TypeCommandExit:
		return CommandExit{
			CorrelationID: f.str("correlationId"),
			ExitCode:      f.intVal("exitCode"),
		}, nil
	case TypeWorkspaceInfo:
		return WorkspaceInfo{
			WorkspaceID: f.str("workspaceId"),
			RepoID:      f.str("repoId"),
			Branch:      f.str("branch"),
			Parent:      f.str("parent"),
			Head:        f.str("head"),
			Dirty:       f.boolVal("dirty"),
		}, nil
	case TypeProvisioned:
		return Provisioned{WorkspaceID: f.str("workspaceId"), Head: f.str("head")}, nil
	case TypeProvisionFailed:
		return ProvisionFailed{WorkspaceID: f.str("workspaceId"), Message: f.str("message")}, nil
	case TypeConfigView:
		return ConfigView{
			WorkspaceID:   f.str("workspaceId"),
			CorrelationID: f.str("correlationId"),
			ConfigJSON:    f.str("configJson"),
			Warning:       f.str("warning"),
		}, nil
	case TypeWorkspaceChanged:
		return WorkspaceChanged{WorkspaceID: f.str("workspaceId"), Topic: f.str("topic")}, nil
	case TypeGitStatus:
		return GitStatus{
			WorkspaceID: f.str("workspaceId"),
			Clean:       f.boolVal("clean"),
			Head:        f.str("head"),
		}, nil
	case TypeAgentActivity:
		return AgentActivity{
			CommandID:      f.str("commandId"),
			SessionID:      f.str("sessionId"),
			State:          f.str("state"),
			HookEvent:      f.str("hookEvent"),
			Source:         f.str("source"),
			TranscriptPath: f.str("transcriptPath"),
			At:             f.longVal("at"),
			ExitCode:       f.intObj("exitCode"),
			Message:        f.str("message"),
			AwaitingInput:  f.boolObj("awaitingInput"),
			AgentID:        f.str("agentId"),
			BackgroundWork: f.boolObj("backgroundWork"),
			DialogSince:    f.longObj("dialogSince"),
			UsageLimit:     f.usageLimit("usageLimit"),
			StoppedOnError: f.boolVal("stoppedOnError"),
		}, nil
	case TypeAgentBranch:
		return AgentBranchPushed{
			AgentID:     f.str("agentId"),
			Repository:  f.str("repository"),
			Branch:      f.str("branch"),
			SHA:         f.str("sha"),
			ProjectSlug: f.str("projectSlug"),
		}, nil
	case TypeAgentPushRefused:
		return AgentPushRefused{
			AgentID:     f.str("agentId"),
			Repository:  f.str("repository"),
			Branch:      f.str("branch"),
			SHA:         f.str("sha"),
			Kind:        f.str("kind"),
			Reason:      f.str("reason"),
			ProjectSlug: f.str("projectSlug"),
		}, nil
	case TypeAgentHarnessExit:
		m := AgentHarnessExit{
			AgentID:       f.str("agentId"),
			CommandID:     f.str("commandId"),
			AgentType:     f.str("agentType"),
			Status:        f.str("status"),
			ExitCode:      f.intObj("exitCode"),
			StoppedBy:     f.str("stoppedBy"),
			RemoteSession: f.str("remoteSession"),
			RemoteArchive: f.str("remoteArchive"),
		}
		if n, ok := f.number("at"); ok {
			t := time.UnixMilli(longOf(n))
			m.At = &t
		}
		return m, nil
	case TypeTranscriptChunk:
		offset, err := f.requiredLong("offset")
		if err != nil {
			return nil, err
		}
		m := TranscriptChunk{
			AgentID:   f.str("agentId"),
			CommandID: f.str("commandId"),
			SessionID: f.str("sessionId"),
			File:      f.str("file"),
			Offset:    offset,
		}
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if offset < 0 {
			return nil, errors.New("workspacemode: transcript chunk offset is negative")
		}
		data := f.str("data")
		if data == nil {
			return nil, errors.New("workspacemode: transcript chunk has no data")
		}
		m.Data = *data
		return m, nil
	case TypeAck:
		return Ack{}, nil
	case TypeRunCommand:
		env, err := f.strMap("env")
		if err != nil {
			return nil, err
		}
		return RunCommand{
			CorrelationID: f.str("correlationId"),
			Argv:          f.strList("argv"),
			Cwd:           f.str("cwd"),
			Env:           env,
		}, nil
	case TypeDescribe:
		return Describe{CorrelationID: f.str("correlationId")}, nil
	case TypeDescribeConfig:
		return DescribeConfig{CorrelationID: f.str("correlationId")}, nil
	case TypePullBranch:
		return PullBranch{CorrelationID: f.str("correlationId"), Branch: f.str("branch")}, nil
	case TypeOpenStream:
		target := TargetAPI
		if t := f.str("target"); t != nil && !isJavaBlank(*t) {
			if *t != TargetAPI {
				return nil, fmt.Errorf("workspacemode: unknown stream target %q", *t)
			}
		}
		return OpenStream{Nonce: f.str("nonce"), Path: f.str("path"), Target: target}, nil
	case TypeTranscriptResync:
		size, err := f.requiredLong("size")
		if err != nil {
			return nil, err
		}
		m := TranscriptResync{SessionID: f.str("sessionId"), File: f.str("file"), Size: size}
		if err := transcriptAddress(m.SessionID, m.File); err != nil {
			return nil, err
		}
		if size < 0 {
			return nil, errors.New("workspacemode: transcript resync size is negative")
		}
		return m, nil
	case TypeAgentUsageLimit:
		limit := f.usageLimit("usageLimit")
		if limit == nil {
			return nil, errors.New("workspacemode: the frame has no usage limit")
		}
		return AgentUsageLimit{CommandID: f.str("commandId"), UsageLimit: *limit}, nil
	}
	return nil, fmt.Errorf("workspacemode: unknown message type %q", *typ)
}

func transcriptAddress(session, file *string) error {
	if session == nil || !ValidSessionID(*session) {
		return fmt.Errorf("workspacemode: not a transcript session id: %q", V(session))
	}
	if file == nil || !ValidTranscriptFile(*file) {
		return fmt.Errorf("workspacemode: not a transcript file: %q", V(file))
	}
	return nil
}

// isJavaBlank matches Java's String.isBlank.
func isJavaBlank(s string) bool {
	for _, r := range s {
		if !isJavaWhitespace(r) {
			return false
		}
	}
	return true
}

func isJavaWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f:
		return true
	case 0x1680, 0x2028, 0x2029, 0x205f, 0x3000:
		return true
	}
	return (r >= 0x2000 && r <= 0x2006) || (r >= 0x2008 && r <= 0x200a)
}

type jsonFields map[string]json.RawMessage

func (f jsonFields) raw(key string) (json.RawMessage, bool) {
	r, ok := f[key]
	if !ok || bytes.Equal(r, []byte("null")) {
		return nil, false
	}
	return r, true
}

func (f jsonFields) str(key string) *string {
	r, ok := f.raw(key)
	if !ok {
		return nil
	}
	if r[0] == '"' {
		var s string
		_ = json.Unmarshal(r, &s)
		return &s
	}
	s := string(r)
	return &s
}

func (f jsonFields) number(key string) (json.Number, bool) {
	r, ok := f.raw(key)
	if !ok || (r[0] != '-' && (r[0] < '0' || r[0] > '9')) {
		return "", false
	}
	return json.Number(r), true
}

func (f jsonFields) intVal(key string) int {
	n, ok := f.number(key)
	if !ok {
		return 0
	}
	return intOf(n)
}

func (f jsonFields) intObj(key string) *int {
	n, ok := f.number(key)
	if !ok {
		return nil
	}
	v := intOf(n)
	return &v
}

func (f jsonFields) longVal(key string) int64 {
	n, ok := f.number(key)
	if !ok {
		return 0
	}
	return longOf(n)
}

func (f jsonFields) longObj(key string) *int64 {
	n, ok := f.number(key)
	if !ok {
		return nil
	}
	v := longOf(n)
	return &v
}

func (w *jsonWriter) usageLimit(l UsageLimit) {
	in := &jsonWriter{b: []byte{'{'}}
	in.num("since", l.Since)
	if l.ResetsAt != nil {
		in.num("resetsAt", *l.ResetsAt)
	}
	if l.Window != nil {
		in.str("window", l.Window)
	}
	w.key("usageLimit")
	w.b = append(append(w.b, in.b...), '}')
}

// usageLimit is nil for anything but an object that says since when.
func (f jsonFields) usageLimit(key string) *UsageLimit {
	raw, ok := f.raw(key)
	if !ok {
		return nil
	}
	var in jsonFields
	if json.Unmarshal(raw, &in) != nil || in.longVal("since") <= 0 {
		return nil
	}
	return &UsageLimit{Since: in.longVal("since"), ResetsAt: in.longObj("resetsAt"), Window: in.str("window")}
}

func (f jsonFields) requiredLong(key string) (int64, error) {
	n, ok := f.number(key)
	if !ok {
		return 0, fmt.Errorf("workspacemode: the frame has no numeric '%s'", key)
	}
	return longOf(n), nil
}

func (f jsonFields) boolVal(key string) bool {
	b := f.boolObj(key)
	return b != nil && *b
}

func (f jsonFields) boolObj(key string) *bool {
	r, ok := f.raw(key)
	if !ok {
		return nil
	}
	switch string(r) {
	case "true":
		t := true
		return &t
	case "false":
		v := false
		return &v
	}
	return nil
}

func (f jsonFields) strList(key string) []string {
	r, ok := f.raw(key)
	if !ok || r[0] != '[' {
		return []string{}
	}
	var elems []json.RawMessage
	if json.Unmarshal(r, &elems) != nil {
		return []string{}
	}
	out := make([]string, 0, len(elems))
	for _, e := range elems {
		out = append(out, V(jsonFields{"v": e}.str("v")))
	}
	return out
}

func (f jsonFields) strMap(key string) ([]EnvVar, error) {
	r, ok := f.raw(key)
	if !ok || r[0] != '{' {
		return []EnvVar{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(r))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	out := []EnvVar{}
	index := map[string]int{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		e := EnvVar{Name: name, Value: jsonFields{"v": v}.str("v")}
		if i, seen := index[name]; seen {
			out[i] = e
			continue
		}
		index[name] = len(out)
		out = append(out, e)
	}
	return out, nil
}

func intOf(n json.Number) int {
	if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
		return int(int32(i))
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) {
		return 0
	}
	switch {
	case f >= math.MaxInt32:
		return math.MaxInt32
	case f <= math.MinInt32:
		return math.MinInt32
	}
	return int(int32(f))
}

func longOf(n json.Number) int64 {
	if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
		return i
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) {
		return 0
	}
	switch {
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	}
	return int64(f)
}

type jsonWriter struct {
	b    []byte
	more bool
}

func (w *jsonWriter) key(k string) {
	if w.more {
		w.b = append(w.b, ',')
	}
	w.more = true
	w.b = appendJSONString(w.b, k)
	w.b = append(w.b, ':')
}

func (w *jsonWriter) str(k string, v *string) {
	w.key(k)
	w.b = appendNullableJSONString(w.b, v)
}

func (w *jsonWriter) null(k string) {
	w.key(k)
	w.b = append(w.b, "null"...)
}

func (w *jsonWriter) num(k string, v int64) {
	w.key(k)
	w.b = strconv.AppendInt(w.b, v, 10)
}

func (w *jsonWriter) optNum(k string, v *int) {
	if v == nil {
		w.null(k)
		return
	}
	w.num(k, int64(*v))
}

func (w *jsonWriter) boolean(k string, v bool) {
	w.key(k)
	w.b = strconv.AppendBool(w.b, v)
}

func appendNullableJSONString(b []byte, v *string) []byte {
	if v == nil {
		return append(b, "null"...)
	}
	return appendJSONString(b, *v)
}

const hexDigits = "0123456789ABCDEF"

func appendJSONString(b []byte, s string) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				b = append(b, "\uFFFD"...)
			} else {
				b = append(b, s[i:i+size]...)
			}
			i += size
			continue
		}
		switch c {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\b':
			b = append(b, '\\', 'b')
		case '\t':
			b = append(b, '\\', 't')
		case '\n':
			b = append(b, '\\', 'n')
		case '\f':
			b = append(b, '\\', 'f')
		case '\r':
			b = append(b, '\\', 'r')
		default:
			if c < 0x20 {
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			} else {
				b = append(b, c)
			}
		}
		i++
	}
	return append(b, '"')
}
