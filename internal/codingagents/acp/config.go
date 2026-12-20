// Package acp implements the JSON-RPC 2.0 Agent Client Protocol (ACP) client
// that drives a `kimi acp` process as a live chat session and normalizes Kimi's
// ACP updates and wire.jsonl transcripts into the shared Claude event envelope.
//
// 1:1 port of eu.wohlben.qits.agents.acp from qits-coding-agents.
package acp

import (
	"fmt"
	"maps"
	"slices"
)

// AcpMcpServer is one scoped MCP server as ACP carries it: a stable Name, the
// HTTP URL, the bare (prefix-stripped) tool names allowed on it, and — for an
// external catalog server or fixed-header platform server — the headers it
// presents.
type AcpMcpServer struct {
	Name         string
	URL          string
	EnabledTools []string
	Headers      map[string]string
}

// NewAcpMcpServer constructs an AcpMcpServer with defensive copies of slices and maps.
func NewAcpMcpServer(name, url string, enabledTools []string, headers map[string]string) AcpMcpServer {
	var tools []string
	if len(enabledTools) > 0 {
		tools = slices.Clone(enabledTools)
	}
	var hdrs map[string]string
	if len(headers) > 0 {
		hdrs = maps.Clone(headers)
	}
	return AcpMcpServer{
		Name:         name,
		URL:          url,
		EnabledTools: tools,
		Headers:      hdrs,
	}
}

// String formats everything except credential values — an ACP session config may
// be logged like any other object.
func (s AcpMcpServer) String() string {
	keys := slices.Sorted(maps.Keys(s.Headers))
	return fmt.Sprintf("AcpMcpServer[name=%s, url=%s, enabledTools=%v, headers=%v]",
		s.Name, s.URL, s.EnabledTools, keys)
}

// AcpSessionConfig holds the per-session inputs an AcpChatProtocol needs to
// open a Kimi ACP session.
type AcpSessionConfig struct {
	Cwd             string
	McpServers      []AcpMcpServer
	ResumeSessionID string
	OnSessionID     func(string)
}
