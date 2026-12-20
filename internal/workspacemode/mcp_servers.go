package workspacemode

import (
	"maps"
	"strings"
)

// MCP server constants matching Java's WorkspaceMcpServers.
const (
	PlatformMCPKey    = "qits"
	BrowserMCPKey     = "browser"
	BrowserMCPCommand = "qits-browser-mcp"
)

// BrowserMCPTools lists pre-approved tool wildcards for the in-image browser MCP server.
var BrowserMCPTools = []string{"mcp__browser__*"}

// MCPScope identifies the launch scope for MCP server attachment.
type MCPScope string

// ScopedMCP describes an HTTP MCP server attached to an agent harness launch.
type ScopedMCP struct {
	Key     string
	URL     string
	Tools   []string
	Headers map[string]string
}

// LocalMCP describes a stdio MCP server shipped in the workspace image.
type LocalMCP struct {
	Key     string
	Command string
	Tools   []string
}

// BrowserMCP returns the descriptor for the workspace image's stdio browser MCP server.
func BrowserMCP() LocalMCP {
	tools := make([]string, len(BrowserMCPTools))
	copy(tools, BrowserMCPTools)
	return LocalMCP{
		Key:     BrowserMCPKey,
		Command: BrowserMCPCommand,
		Tools:   tools,
	}
}

// WorkspaceMCPServers builds the MCP server declarations for a workspace agent session.
type WorkspaceMCPServers struct {
	platformMCPURL  string
	platformHeaders map[string]string
}

// NewWorkspaceMCPServers constructs MCP server declarations for a platform MCP URL and bearer token.
// Both values are trimmed; empty values omit the server or Authorization header respectively.
func NewWorkspaceMCPServers(platformMCPURL, token string) *WorkspaceMCPServers {
	headers := map[string]string{}
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		headers["Authorization"] = "Bearer " + trimmed
	}
	return &WorkspaceMCPServers{
		platformMCPURL:  strings.TrimSpace(platformMCPURL),
		platformHeaders: headers,
	}
}

// ServersFor returns the remote MCP servers attached at scope ("qits" when configured).
func (w *WorkspaceMCPServers) ServersFor(_ MCPScope) []ScopedMCP {
	if w == nil || w.platformMCPURL == "" {
		return nil
	}
	headers := make(map[string]string, len(w.platformHeaders))
	maps.Copy(headers, w.platformHeaders)
	return []ScopedMCP{
		{
			Key:     PlatformMCPKey,
			URL:     w.platformMCPURL,
			Tools:   []string{},
			Headers: headers,
		},
	}
}

// LocalServers returns the stdio MCP servers shipped in the workspace image (browser).
func (w *WorkspaceMCPServers) LocalServers() []LocalMCP {
	return []LocalMCP{BrowserMCP()}
}

// PlatformHeaders returns a copy of the Authorization header map for the platform MCP server.
func (w *WorkspaceMCPServers) PlatformHeaders() map[string]string {
	if w == nil || len(w.platformHeaders) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(w.platformHeaders))
	maps.Copy(out, w.platformHeaders)
	return out
}
