package workspacemode

import (
	"testing"
)

func TestWorkspaceMCPServers(t *testing.T) {
	empty := NewWorkspaceMCPServers("   ", "   ")
	if got := empty.ServersFor("workspace"); len(got) != 0 {
		t.Errorf("expected no remote servers when URL blank, got %+v", got)
	}
	if len(empty.PlatformHeaders()) != 0 {
		t.Errorf("expected empty headers when token blank, got %+v", empty.PlatformHeaders())
	}
	local := empty.LocalServers()
	if len(local) != 1 || local[0].Key != "browser" || local[0].Command != "qits-browser-mcp" {
		t.Fatalf("unexpected local servers: %+v", local)
	}
	if len(local[0].Tools) != 1 || local[0].Tools[0] != "mcp__browser__*" {
		t.Errorf("unexpected browser tools: %+v", local[0].Tools)
	}

	s := NewWorkspaceMCPServers(" https://mcp.example/qits ", " tok-abc ")
	servers := s.ServersFor("any")
	if len(servers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(servers))
	}
	if servers[0].Key != PlatformMCPKey || servers[0].URL != "https://mcp.example/qits" {
		t.Errorf("unexpected server: %+v", servers[0])
	}
	if servers[0].Headers["Authorization"] != "Bearer tok-abc" {
		t.Errorf("unexpected auth header: %+v", servers[0].Headers)
	}
	if len(servers[0].Tools) != 0 {
		t.Errorf("platform tools must be empty, got %+v", servers[0].Tools)
	}

	// Mutating returned headers must not affect future calls.
	h := s.PlatformHeaders()
	h["Authorization"] = "mutated"
	if s.PlatformHeaders()["Authorization"] != "Bearer tok-abc" {
		t.Error("PlatformHeaders returned aliased map")
	}
}
