package daemonlog

// Reason is a short, constant code for why a line was written. It stands beside the detail, which
// stays in the container's own log.
type Reason string

const (
	BadFrame             Reason = "bad_frame"
	BindFailed           Reason = "bind_failed"
	CommandEnded         Reason = "command_ended"
	ConfigInvalid        Reason = "config_invalid"
	ConnectionFailed     Reason = "connection_failed"
	CredentialStale      Reason = "credential_stale"
	DuplicateKey         Reason = "duplicate_key"
	GitConfigTampered    Reason = "git_config_tampered"
	GitFailed            Reason = "git_failed"
	InputNotTaken        Reason = "input_not_taken"
	InvalidInput         Reason = "invalid_input"
	InvalidText          Reason = "invalid_text"
	IOFailed             Reason = "io_failed"
	Killed               Reason = "killed"
	LaunchFailed         Reason = "launch_failed"
	LibraryReported      Reason = "library_reported"
	MessageTooBig        Reason = "message_too_big"
	NoCredential         Reason = "no_credential"
	NoHostCopy           Reason = "no_host_copy"
	NoPreviousSession    Reason = "no_previous_session"
	NotConfigured        Reason = "not_configured"
	NotSignedIn          Reason = "not_signed_in"
	OOMKilled            Reason = "oom_killed"
	Panicked             Reason = "panic"
	PluginFailed         Reason = "plugin_failed"
	PushNoAnswer         Reason = "push_no_answer"
	PushRefused          Reason = "push_refused"
	PushTransient        Reason = "push_transient"
	QueueFull            Reason = "queue_full"
	RemoteSessionOpen    Reason = "remote_session_open"
	RequestFailed        Reason = "request_failed"
	RestoreIncomplete    Reason = "restore_incomplete"
	RuntimeFailed        Reason = "runtime_failed"
	SessionNotResumed    Reason = "session_not_resumed"
	StreamRefused        Reason = "stream_refused"
	SubmoduleInvalid     Reason = "submodule_invalid"
	Timeout              Reason = "timeout"
	TranscriptBehind     Reason = "transcript_behind"
	TranscriptUnfinished Reason = "transcript_unfinished"
)

// ExportedKeys are the attributes that may leave the container: ids, names, states and numbers of the
// daemon's own. No key belongs here whose value quotes a program, a file, an error or a person.
var ExportedKeys = []string{
	"actions", "actionsBefore", "agentId", "attempt", "bootstrapSteps", "bootstrapStepsBefore",
	"branch", "buildTime", "bytes", "capacity", "commandId", "count", "cycle", "exitCode", "failed",
	"failures", "first", "frameworks", "frameworksBefore", "graceMs", "harness", "hasLastGood",
	"held", "hookState", "hostSize", "imageVersion", "keptLastGood", "key", "kind", "label", "line",
	"listener", "localSize", "maxMessageBytes", "maxTunnels", "memoryCapBytes", "messageId", "mode",
	"op", "owner", "port", "position", "projectId", "reason", "remaining", "repository", "result",
	"retrySeconds", "sessionId", "size", "state", "status", "stoppedBy", "submitted",
	"suppressedSinceLastLog", "timeout", "tooBig", "turnEndedAt", "type", "typings", "validUntil",
	"version", "workspaceId",
}

// LocalKeys are the attributes that stay in the container's own log.
var LocalKeys = []string{
	"addr", "base", "claudeMount", "configKeys", "detail", "directory", "err", "file", "keys",
	"library", "localAddr", "nonce", "panic", "path", "plugin", "remoteArchive", "remoteSession",
	"stack", "target", "warning",
}
