package projectmode

import (
	"fmt"
	"maps"
	"strings"
)

// PlatformMCPServer is the key the central platform-access MCP server attaches under.
const PlatformMCPServer = "qits"

// DefaultQitsMCPTools returns the pre-approved tool pattern for the central qits MCP server.
func DefaultQitsMCPTools() []string {
	return []string{"mcp__qits__*"}
}

// MCPServerSpec describes one MCP server attached to a project agent launch.
type MCPServerSpec struct {
	Name         string
	URL          string
	AllowedTools []string
	Headers      map[string]string
}

// String redacts any Authorization header value.
func (s MCPServerSpec) String() string {
	return fmt.Sprintf("MCPServerSpec[name=%s, url=%s, headers=%s]", s.Name, s.URL, formatRedactedHeaders(s.Headers))
}

// GoString redacts any Authorization header value.
func (s MCPServerSpec) GoString() string { return s.String() }

// ProjectMcpServers describes the MCP servers attached to a launch in a project agent container:
// the central platform-access server `qits` and nothing else (qits-1174).
type ProjectMcpServers struct {
	platformMCPURL  string
	platformHeaders map[string]string
}

// NewProjectMcpServers builds a ProjectMcpServers for the given platform MCP URL and bearer token.
// Blank URL attaches no servers; blank token attaches no Authorization header.
func NewProjectMcpServers(platformMCPURL, token string) *ProjectMcpServers {
	headers := map[string]string{}
	if t := strings.TrimSpace(token); t != "" {
		headers["Authorization"] = "Bearer " + t
	}
	return &ProjectMcpServers{
		platformMCPURL:  strings.TrimSpace(platformMCPURL),
		platformHeaders: headers,
	}
}

// Servers returns the MCP server specs for any scope (qits is scoped by bearer token, not URL).
func (p *ProjectMcpServers) Servers() []MCPServerSpec {
	if p == nil || p.platformMCPURL == "" {
		return []MCPServerSpec{}
	}
	return []MCPServerSpec{
		{
			Name:         PlatformMCPServer,
			URL:          p.platformMCPURL,
			AllowedTools: DefaultQitsMCPTools(),
			Headers:      p.PlatformHeaders(),
		},
	}
}

// ServersFor mirrors Java ProjectMcpServers#serversFor(AgentMcpScope): identical at every scope.
func (p *ProjectMcpServers) ServersFor(_ string) []MCPServerSpec {
	return p.Servers()
}

// PlatformHeaders returns a copy of the HTTP headers attached to platform MCP calls.
func (p *ProjectMcpServers) PlatformHeaders() map[string]string {
	if p == nil || len(p.platformHeaders) == 0 {
		return map[string]string{}
	}
	return maps.Clone(p.platformHeaders)
}

// String redacts any Authorization header value.
func (p *ProjectMcpServers) String() string {
	if p == nil {
		return "ProjectMcpServers<nil>"
	}
	return fmt.Sprintf("ProjectMcpServers[url=%s, headers=%s]", p.platformMCPURL, formatRedactedHeaders(p.platformHeaders))
}

// GoString redacts any Authorization header value.
func (p *ProjectMcpServers) GoString() string { return p.String() }

func formatRedactedHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return "{}"
	}
	redacted := make(map[string]string, len(headers))
	for k, v := range headers {
		if strings.EqualFold(k, "Authorization") {
			redacted[k] = "<redacted>"
		} else {
			redacted[k] = v
		}
	}
	return fmt.Sprintf("%v", redacted)
}
