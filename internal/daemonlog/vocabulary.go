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
	GitConfigTampered    Reason = "git_config_tampered"
	GitFailed            Reason = "git_failed"
	HarnessError         Reason = "harness_error"
	InputNotTaken        Reason = "input_not_taken"
	InvalidInput         Reason = "invalid_input"
	InvalidText          Reason = "invalid_text"
	IOFailed             Reason = "io_failed"
	Killed               Reason = "killed"
	LaunchFailed         Reason = "launch_failed"
	LibraryReported      Reason = "library_reported"
	MessageTooBig        Reason = "message_too_big"
	NoHostCopy           Reason = "no_host_copy"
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
	SessionLost          Reason = "session_lost"
	StreamRefused        Reason = "stream_refused"
	SubmoduleInvalid     Reason = "submodule_invalid"
	TakenBackLimit       Reason = "taken_back_limit"
	Timeout              Reason = "timeout"
	TranscriptBehind     Reason = "transcript_behind"
	TranscriptUnfinished Reason = "transcript_unfinished"
)

// ExportedKeys are the attributes that may leave the container: ids, names, states and numbers of the
// daemon's own. No key belongs here whose value quotes a program, a file, an error or a person.
var ExportedKeys = []string{
	"actions", "actionsBefore", "agentId", "attempt", "bootstrapSteps", "bootstrapStepsBefore",
	"branch", "buildTime", "by", "bytes", "commandId", "count", "cycle", "exitCode", "failed", "failures",
	"frameworks", "frameworksBefore", "harness", "held", "hostSize", "imageVersion",
	"keptLastGood", "kind", "line", "localSize", "maxMessageBytes", "maxTunnels", "memoryCapBytes",
	"messageId", "mode", "port", "position", "previousSessionId", "project", "reason", "repository", "result", "retrySeconds",
	"sessionId", "size", "status", "stoppedBy", "suppressedSinceLastLog", "timeout", "tooBig",
	"type", "typings", "version", "workspaceId",
	// The start of the container (qits-5438); steps is rebuilt from plain names and numbers only.
	"cpuFullMs", "cpuSomeMs", "entrypointAfterMs", "ioFullMs", "ioSomeMs", "memoryFullMs", "memorySomeMs",
	"sinceInitMs", "steps",
}

// LocalKeys are the attributes that stay in the container's own log.
var LocalKeys = []string{
	"addr", "base", "claudeMount", "configKeys", "directory", "err", "file", "library", "localAddr",
	"nonce", "panic", "path", "plugin", "remoteArchive", "remoteSession", "resolved", "stack", "target",
}
