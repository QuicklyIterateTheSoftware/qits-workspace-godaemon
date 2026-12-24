// Package projectmode implements the standalone, non-agent-harness core of
// qits-projects-daemon ported to qits-workspace-godaemon: the control-plane
// wire codec, environment configuration, repository self-provisioner,
// checkout-daemon supervisor, Claude OAuth token preflight, and platform MCP
// server descriptor.
package projectmode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Capability and protocol path constants (qits-projects-daemon DaemonProtocol).
const (
	// TunnelCapability serves OpenStream: the reverse tunnel.
	TunnelCapability = 1
	// SessionCredentialsCapability understands the sessionCredentials frame.
	SessionCredentialsCapability = 2
	// SessionsCapability understands the sessions frame and sends sessionReport.
	SessionsCapability = 3
	// NamedAgentsCapability hosts named agents (agent:<name>).
	NamedAgentsCapability = 4

	// CapabilityVersion is the capability version announced in Hello.
	CapabilityVersion = 4

	// ProvisionCorrelationID tags autonomous boot self-provision CommandChunk output.
	ProvisionCorrelationID = "provision"

	// ControlSocketPathPrefix is the append-only control socket prefix served by qits-projects.
	ControlSocketPathPrefix = "/projects/daemon/"
	// ContainerProxyPathPrefix is the append-only container proxy prefix served by qits-projects.
	ContainerProxyPathPrefix = "/projects/container/"
)

// Frame "type" discriminators.
const (
	// Daemon -> qits
	TypeHello           = "hello"
	TypeHeartbeat       = "heartbeat"
	TypeClientLog       = "clientLog"
	TypeCommandChunk    = "commandChunk"
	TypeCommandExit     = "commandExit"
	TypeProjectInfo     = "projectInfo"
	TypeProvisioned     = "provisioned"
	TypeProvisionFailed = "provisionFailed"
	TypeAgentActivity   = "agentActivity"
	TypeProjectChanged  = "projectChanged"
	TypeSessionReport   = "sessionReport"

	// qits -> daemon
	TypeAck                = "ack"
	TypeRunCommand         = "runCommand"
	TypeDescribe           = "describe"
	TypeOpenStream         = "openStream"
	TypeSessionCredentials = "sessionCredentials"
	TypeSessions           = "sessions"
)

// AgentActivity state values.
const (
	AgentStateIdle    = "IDLE"
	AgentStateBusy    = "BUSY"
	AgentStateWaiting = "WAITING"
	AgentStateEnded   = "ENDED"
)

// Sessions desired state values.
const (
	DesiredRunning = "RUNNING"
	DesiredStopped = "STOPPED"
)

// SessionReport reported state values.
const (
	ReportedStarting = "STARTING"
	ReportedRunning  = "RUNNING"
	ReportedStopped  = "STOPPED"
	ReportedFailed   = "FAILED"
)

// Session and credential key constants.
const (
	FrontDeskKey        = "front-desk"
	DeskAgentsKey       = "desk-agents"
	NamedAgentKeyPrefix = "agent:"
)

// Stream names which output stream a CommandChunk carries.
type Stream string

const (
	StreamStdout Stream = "STDOUT"
	StreamStderr Stream = "STDERR"
)

func (s Stream) valid() bool {
	return s == StreamStdout || s == StreamStderr
}

var namedAgentNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// ValidNamedAgentName reports whether name matches ^[a-z][a-z0-9-]{0,31}$.
func ValidNamedAgentName(name string) bool {
	return namedAgentNameRE.MatchString(name)
}

// NamedAgentKey returns "agent:<name>" for a valid named agent name.
func NamedAgentKey(name string) (string, error) {
	if !ValidNamedAgentName(name) {
		return "", fmt.Errorf("projectmode: not a named agent's name: %q", name)
	}
	return NamedAgentKeyPrefix + name, nil
}

// NamedAgentName extracts the agent name from an "agent:<name>" session key.
func NamedAgentName(key string) (string, bool) {
	name, ok := strings.CutPrefix(key, NamedAgentKeyPrefix)
	if !ok || !ValidNamedAgentName(name) {
		return "", false
	}
	return name, true
}

// IsNamedAgentKey reports whether key is a valid named agent session key.
func IsNamedAgentKey(key string) bool {
	_, ok := NamedAgentName(key)
	return ok
}

// Message is the sealed set of projects-daemon control-plane messages.
type Message interface {
	isDaemonMessage()
	MessageType() string
}

// Hello is the first frame sent by the daemon on connect.
type Hello struct {
	ProjectID         string  `json:"projectId"`
	RepoName          string  `json:"repoName"`
	CapabilityVersion int     `json:"capabilityVersion"`
	DaemonVersion     *string `json:"daemonVersion"`
	DaemonBuildTime   *string `json:"daemonBuildTime"`
}

func (Hello) isDaemonMessage()    {}
func (Hello) MessageType() string { return TypeHello }

// Heartbeat is a periodic liveness frame.
type Heartbeat struct {
	ProjectID string `json:"projectId"`
}

func (Heartbeat) isDaemonMessage()    {}
func (Heartbeat) MessageType() string { return TypeHeartbeat }

// DaemonLog carries a log line from the daemon to qits.
type DaemonLog struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

func (DaemonLog) isDaemonMessage()    {}
func (DaemonLog) MessageType() string { return TypeClientLog }

// CommandChunk carries one streamed output slice of a RunCommand or provision run.
type CommandChunk struct {
	CorrelationID string `json:"correlationId"`
	Stream        Stream `json:"stream"`
	Text          string `json:"text"`
}

func (CommandChunk) isDaemonMessage()    {}
func (CommandChunk) MessageType() string { return TypeCommandChunk }

// CommandExit terminates a RunCommand stream.
type CommandExit struct {
	CorrelationID string `json:"correlationId"`
	ExitCode      int    `json:"exitCode"`
}

func (CommandExit) isDaemonMessage()    {}
func (CommandExit) MessageType() string { return TypeCommandExit }

// ProjectInfo answers a Describe request.
type ProjectInfo struct {
	ProjectID string `json:"projectId"`
	RepoName  string `json:"repoName"`
	Head      string `json:"head"`
	Dirty     bool   `json:"dirty"`
}

func (ProjectInfo) isDaemonMessage()    {}
func (ProjectInfo) MessageType() string { return TypeProjectInfo }

// Provisioned reports that autonomous boot provisioning succeeded.
type Provisioned struct {
	ProjectID string `json:"projectId"`
	Head      string `json:"head"`
}

func (Provisioned) isDaemonMessage()    {}
func (Provisioned) MessageType() string { return TypeProvisioned }

// ProvisionFailed reports that autonomous boot provisioning failed.
type ProvisionFailed struct {
	ProjectID string `json:"projectId"`
	Message   string `json:"message"`
}

func (ProvisionFailed) isDaemonMessage()    {}
func (ProvisionFailed) MessageType() string { return TypeProvisionFailed }

// AgentActivity reports a coding agent's lifecycle state change.
type AgentActivity struct {
	CommandID      string  `json:"commandId"`
	SessionID      *string `json:"sessionId"`
	State          string  `json:"state"`
	HookEvent      string  `json:"hookEvent"`
	Source         *string `json:"source"`
	TranscriptPath *string `json:"transcriptPath"`
	At             int64   `json:"at"`
}

func (AgentActivity) isDaemonMessage()    {}
func (AgentActivity) MessageType() string { return TypeAgentActivity }

// ProjectChanged signals that a project-scoped daemon view changed.
type ProjectChanged struct {
	ProjectID string `json:"projectId"`
	Topic     string `json:"topic"`
}

func (ProjectChanged) isDaemonMessage()    {}
func (ProjectChanged) MessageType() string { return TypeProjectChanged }

// Ack acknowledges a Hello frame.
type Ack struct{}

func (Ack) isDaemonMessage()    {}
func (Ack) MessageType() string { return TypeAck }

// RunCommand asks the daemon to execute argv in cwd with optional extra env.
type RunCommand struct {
	CorrelationID string            `json:"correlationId"`
	Argv          []string          `json:"argv"`
	Cwd           *string           `json:"cwd"`
	Env           map[string]string `json:"env"`
}

func (RunCommand) isDaemonMessage()    {}
func (RunCommand) MessageType() string { return TypeRunCommand }

// Describe requests a ProjectInfo snapshot.
type Describe struct {
	CorrelationID string `json:"correlationId"`
}

func (Describe) isDaemonMessage()    {}
func (Describe) MessageType() string { return TypeDescribe }

// OpenStream asks the daemon to dial back a reverse tunnel stream.
type OpenStream struct {
	Nonce string `json:"nonce"`
	Path  string `json:"path"`
}

func (OpenStream) isDaemonMessage()    {}
func (OpenStream) MessageType() string { return TypeOpenStream }

// Credential is one session's token. Token is redacted in String/GoString.
type Credential struct {
	Key     string `json:"key"`
	Token   string `json:"token"`
	Subject string `json:"subject"`
}

// String redacts Token.
func (c Credential) String() string {
	return "Credential[key=" + c.Key + ", subject=" + c.Subject + ", token=<redacted>]"
}

// GoString redacts Token.
func (c Credential) GoString() string { return c.String() }

// SessionCredentials delivers the full replacement set of per-session tokens.
type SessionCredentials struct {
	Credentials []Credential `json:"credentials"`
}

func (SessionCredentials) isDaemonMessage()    {}
func (SessionCredentials) MessageType() string { return TypeSessionCredentials }

// Find returns the credential for key, if present.
func (sc SessionCredentials) Find(key string) (Credential, bool) {
	for _, c := range sc.Credentials {
		if c.Key == key {
			return c, true
		}
	}
	return Credential{}, false
}

// Entity describes the work item attached to a refinement session.
type Entity struct {
	QualifiedID *string `json:"qualifiedId"`
	Title       *string `json:"title"`
	Status      *string `json:"status"`
	Blocked     bool    `json:"blocked"`
	BlockSource *string `json:"blockSource"`
}

// Session describes one desired session in a Sessions frame.
type Session struct {
	Key             string  `json:"key"`
	Surface         *string `json:"surface"`
	State           string  `json:"state"`
	ResumeSessionID *string `json:"resumeSessionId"`
	Entity          *Entity `json:"entity"`
}

// Running reports whether this session asks to be kept running.
func (s Session) Running() bool {
	return normalizeDesiredState(s.State) == DesiredRunning
}

func normalizeDesiredState(state string) string {
	if state == DesiredRunning {
		return DesiredRunning
	}
	return DesiredStopped
}

// Sessions delivers the full desired list of kept sessions.
type Sessions struct {
	Sessions []Session `json:"sessions"`
}

func (Sessions) isDaemonMessage()    {}
func (Sessions) MessageType() string { return TypeSessions }

// Find returns the desired session for key, if present.
func (s Sessions) Find(key string) (Session, bool) {
	for _, entry := range s.Sessions {
		if entry.Key == key {
			return entry, true
		}
	}
	return Session{}, false
}

// ReportedSession describes one session's live state in a SessionReport frame.
type ReportedSession struct {
	Key       string  `json:"key"`
	State     string  `json:"state"`
	CommandID *string `json:"commandId"`
	SessionID *string `json:"sessionId"`
	Detail    *string `json:"detail"`
}

// SessionReport reports the live state of every tracked session key.
type SessionReport struct {
	Sessions []ReportedSession `json:"sessions"`
}

func (SessionReport) isDaemonMessage()    {}
func (SessionReport) MessageType() string { return TypeSessionReport }

// Find returns the reported session for key, if present.
func (r SessionReport) Find(key string) (ReportedSession, bool) {
	for _, entry := range r.Sessions {
		if entry.Key == key {
			return entry, true
		}
	}
	return ReportedSession{}, false
}

var errNilMessage = errors.New("projectmode: cannot encode nil message")
var errMissingType = errors.New("projectmode: message has no 'type' field")

// Encode marshals a Message to its wire JSON representation, including the "type" discriminator.
func Encode(msg Message) ([]byte, error) {
	if msg == nil {
		return nil, errNilMessage
	}
	switch m := msg.(type) {
	case Hello:
		return json.Marshal(struct {
			Type              string  `json:"type"`
			ProjectID         string  `json:"projectId"`
			RepoName          string  `json:"repoName"`
			CapabilityVersion int     `json:"capabilityVersion"`
			DaemonVersion     *string `json:"daemonVersion"`
			DaemonBuildTime   *string `json:"daemonBuildTime"`
		}{TypeHello, m.ProjectID, m.RepoName, m.CapabilityVersion, m.DaemonVersion, m.DaemonBuildTime})
	case Heartbeat:
		return json.Marshal(struct {
			Type      string `json:"type"`
			ProjectID string `json:"projectId"`
		}{TypeHeartbeat, m.ProjectID})
	case DaemonLog:
		return json.Marshal(struct {
			Type    string `json:"type"`
			Level   string `json:"level"`
			Message string `json:"message"`
		}{TypeClientLog, m.Level, m.Message})
	case CommandChunk:
		if !m.Stream.valid() {
			return nil, fmt.Errorf("projectmode: invalid commandChunk stream: %q", m.Stream)
		}
		return json.Marshal(struct {
			Type          string `json:"type"`
			CorrelationID string `json:"correlationId"`
			Stream        Stream `json:"stream"`
			Text          string `json:"text"`
		}{TypeCommandChunk, m.CorrelationID, m.Stream, m.Text})
	case CommandExit:
		return json.Marshal(struct {
			Type          string `json:"type"`
			CorrelationID string `json:"correlationId"`
			ExitCode      int    `json:"exitCode"`
		}{TypeCommandExit, m.CorrelationID, m.ExitCode})
	case ProjectInfo:
		return json.Marshal(struct {
			Type      string `json:"type"`
			ProjectID string `json:"projectId"`
			RepoName  string `json:"repoName"`
			Head      string `json:"head"`
			Dirty     bool   `json:"dirty"`
		}{TypeProjectInfo, m.ProjectID, m.RepoName, m.Head, m.Dirty})
	case Provisioned:
		return json.Marshal(struct {
			Type      string `json:"type"`
			ProjectID string `json:"projectId"`
			Head      string `json:"head"`
		}{TypeProvisioned, m.ProjectID, m.Head})
	case ProvisionFailed:
		return json.Marshal(struct {
			Type      string `json:"type"`
			ProjectID string `json:"projectId"`
			Message   string `json:"message"`
		}{TypeProvisionFailed, m.ProjectID, m.Message})
	case AgentActivity:
		return json.Marshal(struct {
			Type           string  `json:"type"`
			CommandID      string  `json:"commandId"`
			SessionID      *string `json:"sessionId"`
			State          string  `json:"state"`
			HookEvent      string  `json:"hookEvent"`
			Source         *string `json:"source"`
			TranscriptPath *string `json:"transcriptPath"`
			At             int64   `json:"at"`
		}{TypeAgentActivity, m.CommandID, m.SessionID, m.State, m.HookEvent, m.Source, m.TranscriptPath, m.At})
	case ProjectChanged:
		return json.Marshal(struct {
			Type      string `json:"type"`
			ProjectID string `json:"projectId"`
			Topic     string `json:"topic"`
		}{TypeProjectChanged, m.ProjectID, m.Topic})
	case Ack:
		return []byte(`{"type":"ack"}`), nil
	case RunCommand:
		argv := m.Argv
		if argv == nil {
			argv = []string{}
		}
		env := m.Env
		if env == nil {
			env = map[string]string{}
		}
		return json.Marshal(struct {
			Type          string            `json:"type"`
			CorrelationID string            `json:"correlationId"`
			Argv          []string          `json:"argv"`
			Cwd           *string           `json:"cwd"`
			Env           map[string]string `json:"env"`
		}{TypeRunCommand, m.CorrelationID, argv, m.Cwd, env})
	case Describe:
		return json.Marshal(struct {
			Type          string `json:"type"`
			CorrelationID string `json:"correlationId"`
		}{TypeDescribe, m.CorrelationID})
	case OpenStream:
		return json.Marshal(struct {
			Type  string `json:"type"`
			Nonce string `json:"nonce"`
			Path  string `json:"path"`
		}{TypeOpenStream, m.Nonce, m.Path})
	case SessionCredentials:
		creds := m.Credentials
		if creds == nil {
			creds = []Credential{}
		}
		return json.Marshal(struct {
			Type        string       `json:"type"`
			Credentials []Credential `json:"credentials"`
		}{TypeSessionCredentials, creds})
	case Sessions:
		entries := make([]Session, len(m.Sessions))
		for i, s := range m.Sessions {
			s.State = normalizeDesiredState(s.State)
			entries[i] = s
		}
		return json.Marshal(struct {
			Type     string    `json:"type"`
			Sessions []Session `json:"sessions"`
		}{TypeSessions, entries})
	case SessionReport:
		entries := m.Sessions
		if entries == nil {
			entries = []ReportedSession{}
		}
		return json.Marshal(struct {
			Type     string            `json:"type"`
			Sessions []ReportedSession `json:"sessions"`
		}{TypeSessionReport, entries})
	default:
		return nil, fmt.Errorf("projectmode: unsupported message type %T", msg)
	}
}

// Decode strictly unmarshals a single wire JSON frame into its concrete Message type.
func Decode(raw []byte) (Message, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("projectmode: message must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, fmt.Errorf("projectmode: invalid JSON: %w", err)
	}
	typeRaw, ok := fields["type"]
	if !ok {
		return nil, errMissingType
	}
	var msgType string
	if err := json.Unmarshal(typeRaw, &msgType); err != nil || msgType == "" {
		return nil, errMissingType
	}

	switch msgType {
	case TypeHello:
		var m Hello
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode hello: %w", err)
		}
		return m, nil
	case TypeHeartbeat:
		var m Heartbeat
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode heartbeat: %w", err)
		}
		return m, nil
	case TypeClientLog:
		var m DaemonLog
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode clientLog: %w", err)
		}
		return m, nil
	case TypeCommandChunk:
		var m CommandChunk
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode commandChunk: %w", err)
		}
		if !m.Stream.valid() {
			return nil, fmt.Errorf("projectmode: invalid commandChunk stream: %q", m.Stream)
		}
		return m, nil
	case TypeCommandExit:
		var m CommandExit
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode commandExit: %w", err)
		}
		return m, nil
	case TypeProjectInfo:
		var m ProjectInfo
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode projectInfo: %w", err)
		}
		return m, nil
	case TypeProvisioned:
		var m Provisioned
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode provisioned: %w", err)
		}
		return m, nil
	case TypeProvisionFailed:
		var m ProvisionFailed
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode provisionFailed: %w", err)
		}
		return m, nil
	case TypeAgentActivity:
		var m AgentActivity
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode agentActivity: %w", err)
		}
		return m, nil
	case TypeProjectChanged:
		var m ProjectChanged
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode projectChanged: %w", err)
		}
		return m, nil
	case TypeAck:
		return Ack{}, nil
	case TypeRunCommand:
		var m RunCommand
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode runCommand: %w", err)
		}
		if m.Argv == nil {
			m.Argv = []string{}
		}
		if m.Env == nil {
			m.Env = map[string]string{}
		}
		return m, nil
	case TypeDescribe:
		var m Describe
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode describe: %w", err)
		}
		return m, nil
	case TypeOpenStream:
		var m OpenStream
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, fmt.Errorf("projectmode: decode openStream: %w", err)
		}
		return m, nil
	case TypeSessionCredentials:
		return decodeSessionCredentials(fields["credentials"]), nil
	case TypeSessions:
		return decodeSessions(fields["sessions"]), nil
	case TypeSessionReport:
		return decodeSessionReport(fields["sessions"]), nil
	default:
		return nil, fmt.Errorf("projectmode: unknown message type: %q", msgType)
	}
}

func decodeSessionCredentials(raw json.RawMessage) SessionCredentials {
	out := SessionCredentials{Credentials: []Credential{}}
	var items []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return out
	}
	for _, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil || obj == nil {
			continue
		}
		key, ok := decodeStringField(obj["key"])
		if !ok {
			continue
		}
		token, _ := decodeStringField(obj["token"])
		subject, _ := decodeStringField(obj["subject"])
		out.Credentials = append(out.Credentials, Credential{
			Key:     key,
			Token:   token,
			Subject: subject,
		})
	}
	return out
}

func decodeSessions(raw json.RawMessage) Sessions {
	out := Sessions{Sessions: []Session{}}
	var items []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return out
	}
	for _, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil || obj == nil {
			continue
		}
		key, ok := decodeStringField(obj["key"])
		if !ok {
			continue
		}
		surface := decodeOptionalStringField(obj["surface"])
		state, _ := decodeStringField(obj["state"])
		resume := decodeOptionalStringField(obj["resumeSessionId"])
		var entity *Entity
		if rawEntity, exists := obj["entity"]; exists && len(rawEntity) > 0 {
			var entityObj map[string]json.RawMessage
			if json.Unmarshal(rawEntity, &entityObj) == nil && entityObj != nil {
				var blocked bool
				if rawBlocked, has := entityObj["blocked"]; has {
					_ = json.Unmarshal(rawBlocked, &blocked)
				}
				entity = &Entity{
					QualifiedID: decodeOptionalStringField(entityObj["qualifiedId"]),
					Title:       decodeOptionalStringField(entityObj["title"]),
					Status:      decodeOptionalStringField(entityObj["status"]),
					Blocked:     blocked,
					BlockSource: decodeOptionalStringField(entityObj["blockSource"]),
				}
			}
		}
		out.Sessions = append(out.Sessions, Session{
			Key:             key,
			Surface:         surface,
			State:           normalizeDesiredState(state),
			ResumeSessionID: resume,
			Entity:          entity,
		})
	}
	return out
}

func decodeSessionReport(raw json.RawMessage) SessionReport {
	out := SessionReport{Sessions: []ReportedSession{}}
	var items []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return out
	}
	for _, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil || obj == nil {
			continue
		}
		key, ok := decodeStringField(obj["key"])
		if !ok {
			continue
		}
		state, ok := decodeStringField(obj["state"])
		if !ok {
			continue
		}
		out.Sessions = append(out.Sessions, ReportedSession{
			Key:       key,
			State:     state,
			CommandID: decodeOptionalStringField(obj["commandId"]),
			SessionID: decodeOptionalStringField(obj["sessionId"]),
			Detail:    decodeOptionalStringField(obj["detail"]),
		})
	}
	return out
}

// decodeStringField decodes a non-null JSON string field; false if absent or null.
func decodeStringField(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return "", false
	}
	return s, true
}

// decodeOptionalStringField decodes a nullable JSON string field; nil if absent, null, or non-string.
func decodeOptionalStringField(raw json.RawMessage) *string {
	s, ok := decodeStringField(raw)
	if !ok {
		return nil
	}
	return &s
}
