// Package codingagents is a 1:1 port of qits-coding-agents: harness rendering
// (ClaudeCodeAgent, KimiCodeAgent), launch orchestration (AgentLaunchService),
// capability/auth/plugin probing, transcript import/tailing, prompt refinement,
// Remote Control log handling, and terminal turn gating.
package codingagents

import (
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// AgentNotSignedInError indicates that nobody has signed the harness in on the
// shared credential volume, so the launch cannot proceed.
type AgentNotSignedInError struct {
	Harness apigen.AgentType
}

// NewAgentNotSignedInError creates an AgentNotSignedInError for harness.
func NewAgentNotSignedInError(harness apigen.AgentType) *AgentNotSignedInError {
	return &AgentNotSignedInError{Harness: harness}
}

func (e *AgentNotSignedInError) Error() string {
	label := agentLabel(e.Harness)
	return "Nobody has signed " + label +
		" in on this platform's shared credential volume, so this session cannot start." +
		" Open the " + label + " sign-in terminal to complete it once for every container on the volume."
}

func agentLabel(harness apigen.AgentType) string {
	switch harness {
	case apigen.AgentTypeClaude:
		return "Claude Code"
	case apigen.AgentTypeKimi:
		return "Kimi Code"
	case apigen.AgentTypeAgy:
		return "Antigravity"
	default:
		return "the coding agent"
	}
}

// ClaudeLoginHeldByEgressError indicates that the shared credential volume's
// .credentials.json already carries qits-egress's placeholder rather than a real
// login, so running the local sign-in terminal would overwrite the placeholder.
type ClaudeLoginHeldByEgressError struct{}

// NewClaudeLoginHeldByEgressError returns a new ClaudeLoginHeldByEgressError.
func NewClaudeLoginHeldByEgressError() *ClaudeLoginHeldByEgressError {
	return &ClaudeLoginHeldByEgressError{}
}

func (e *ClaudeLoginHeldByEgressError) Error() string {
	return "the Claude login is held by qits-egress; sign in with 'qits targets sign-in'"
}

// AgyLoginHeldByEgressError indicates that the shared credential volume's
// Antigravity token file carries qits-egress's placeholder (qits-5265).
type AgyLoginHeldByEgressError struct{}

// NewAgyLoginHeldByEgressError returns a new AgyLoginHeldByEgressError.
func NewAgyLoginHeldByEgressError() *AgyLoginHeldByEgressError {
	return &AgyLoginHeldByEgressError{}
}

func (e *AgyLoginHeldByEgressError) Error() string {
	return "the Antigravity login is held by qits-egress; sign in with 'qits targets sign-in --harness agy'"
}

// InvalidAgentConfigurationError indicates a malformed mounted agent configuration
// document, naming the offending key.
type InvalidAgentConfigurationError struct {
	Message string
	Cause   error
}

// NewInvalidAgentConfigurationError creates an InvalidAgentConfigurationError.
func NewInvalidAgentConfigurationError(message string, cause error) *InvalidAgentConfigurationError {
	return &InvalidAgentConfigurationError{Message: message, Cause: cause}
}

func (e *InvalidAgentConfigurationError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "invalid agent configuration"
}

func (e *InvalidAgentConfigurationError) Unwrap() error {
	return e.Cause
}

func invalidConfig(origin, key, problem string) *InvalidAgentConfigurationError {
	where := strings.TrimSpace(origin)
	if where == "" {
		where = "Agent configuration"
	}
	if key == "" {
		return NewInvalidAgentConfigurationError(where+" "+problem, nil)
	}
	return NewInvalidAgentConfigurationError(fmt.Sprintf("%s: %s %s", where, key, problem), nil)
}
