// Package secrets removes daemon-owned credentials from child process environments.
package secrets

import (
	"maps"
	"slices"
	"strings"
)

const (
	// Token is the container's own bearer token (and the name a session's own credential uses).
	Token = "QITS_TOKEN"
	// TokenSubject names whom Token was minted for.
	TokenSubject = "QITS_TOKEN_SUBJECT"
	// DeliveryToken is the desk's delivery token.
	DeliveryToken = "QITS_DELIVERY_TOKEN"
	// DeliveryTokenSubject names whom DeliveryToken was minted for.
	DeliveryTokenSubject = "QITS_DELIVERY_TOKEN_SUBJECT"
	// ProjectsDaemonAPIToken is the projects-daemon loopback API bearer token.
	ProjectsDaemonAPIToken = "QITS_PROJECTS_DAEMON_API_TOKEN"
	// WorkspaceDaemonAPIToken is the workspace-daemon loopback API bearer token.
	WorkspaceDaemonAPIToken = "QITS_WORKSPACE_DAEMON_API_TOKEN"
	// MCPHeaderEnvPrefix prefixes launch env vars carrying MCP server header values.
	MCPHeaderEnvPrefix = "QITS_MCP_HEADER_"
)

var defaultKeys = []string{
	Token,
	TokenSubject,
	DeliveryToken,
	DeliveryTokenSubject,
	ProjectsDaemonAPIToken,
	WorkspaceDaemonAPIToken,
}

// DefaultKeys returns a copy of the environment variable names scrubbed by default.
func DefaultKeys() []string {
	return slices.Clone(defaultKeys)
}

func blockedSet(extraKeys []string) map[string]struct{} {
	blocked := make(map[string]struct{}, len(defaultKeys)+len(extraKeys))
	for _, k := range defaultKeys {
		blocked[k] = struct{}{}
	}
	for _, k := range extraKeys {
		if k != "" {
			blocked[k] = struct{}{}
		}
	}
	return blocked
}

// ScrubEnv returns a new slice containing all entries from env except those whose
// key matches the default daemon secret names or any key in extraKeys.
func ScrubEnv(env []string, extraKeys ...string) []string {
	if env == nil {
		return nil
	}
	blocked := blockedSet(extraKeys)
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, drop := blocked[key]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}

// ScrubMap removes the default daemon secret names and any key in extraKeys from env.
func ScrubMap(env map[string]string, extraKeys ...string) {
	if env == nil {
		return
	}
	for _, k := range defaultKeys {
		delete(env, k)
	}
	for _, k := range extraKeys {
		if k != "" {
			delete(env, k)
		}
	}
}

// ChildEnv builds a child process environment from base, optionally scrubbing daemon
// secrets first, and then applying overrides on top (replacing any existing entries
// with the same key).
func ChildEnv(base []string, overrides map[string]string, scrub bool) []string {
	src := base
	if scrub {
		src = ScrubEnv(base)
	}
	out := make([]string, 0, len(src)+len(overrides))
	for _, entry := range src {
		key, _, ok := strings.Cut(entry, "=")
		if ok && overrides != nil {
			if _, overridden := overrides[key]; overridden {
				continue
			}
		}
		out = append(out, entry)
	}
	if len(overrides) > 0 {
		keys := slices.Sorted(maps.Keys(overrides))
		for _, k := range keys {
			out = append(out, k+"="+overrides[k])
		}
	}
	return out
}
