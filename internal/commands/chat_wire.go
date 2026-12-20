package commands

import "io"

// ChatWire is the seam a ChatProtocol uses to feed normalized newline-delimited
// JSON conversation envelopes back into its ChatSession.
type ChatWire interface {
	Emit(envelopeLine string)
}

// ChatWireFunc adapts a function to ChatWire.
type ChatWireFunc func(envelopeLine string)

// Emit calls f(envelopeLine).
func (f ChatWireFunc) Emit(envelopeLine string) {
	if f != nil {
		f(envelopeLine)
	}
}

// ChatProcess exposes the stdin/stdout/stderr pipes of a spawned chat process.
// Kept as an interface so protocols (StreamJsonChatProtocol, AcpChatProtocol)
// can be tested over in-memory io.Pipe pairs without launching a real binary.
type ChatProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
}

// ProcessPipes adapts raw stdin/stdout/stderr streams to ChatProcess.
type ProcessPipes struct {
	StdinPipe  io.WriteCloser
	StdoutPipe io.ReadCloser
	StderrPipe io.ReadCloser
}

func (p ProcessPipes) Stdin() io.WriteCloser  { return p.StdinPipe }
func (p ProcessPipes) Stdout() io.ReadCloser  { return p.StdoutPipe }
func (p ProcessPipes) Stderr() io.ReadCloser  { return p.StderrPipe }

// ChatProtocol is the pluggable transport half of a live chat session.
// StreamJsonChatProtocol implements Claude's stream-json pipe protocol;
// internal/codingagents/acp implements Kimi's ACP JSON-RPC protocol.
type ChatProtocol interface {
	// Start begins pumping process output into wire asynchronously and invokes
	// onEnd exactly once when the output stream closes.
	Start(wire ChatWire, onEnd func())

	// SendUser delivers a user turn to the agent (and echoes it onto the wire).
	SendUser(text string)

	// Rename renames the session in its remote session list without putting a
	// turn in the conversation. Returns false when unsupported.
	Rename(name string) bool

	// Close releases transport resources (best effort).
	Close() error
}

// ChatInterrupter is an optional extension interface a ChatProtocol may
// implement to support protocol-level turn cancellation/interrupts.
type ChatInterrupter interface {
	Interrupt() bool
}

// ChatProtocolFactory builds the ChatProtocol bound to a freshly spawned chat
// process. A nil factory selects the default StreamJsonChatProtocol.
type ChatProtocolFactory func(proc ChatProcess, commandID string) ChatProtocol
