package projectmode

import (
	"reflect"
	"strings"
	"testing"
)

func TestProjectMcpServers(t *testing.T) {
	empty := NewProjectMcpServers("   ", "tok")
	if len(empty.Servers()) != 0 {
		t.Fatalf("blank URL must attach no servers, got %#v", empty.Servers())
	}
	if h := empty.PlatformHeaders(); h["Authorization"] != "Bearer tok" {
		t.Fatalf("PlatformHeaders = %v", h)
	}

	noTok := NewProjectMcpServers("http://mcp:8080/mcp", "  ")
	if len(noTok.PlatformHeaders()) != 0 {
		t.Fatalf("blank token must produce empty headers, got %v", noTok.PlatformHeaders())
	}
	specs := noTok.ServersFor("PROJECT")
	if len(specs) != 1 || specs[0].Name != PlatformMCPServer || specs[0].URL != "http://mcp:8080/mcp" || len(specs[0].Headers) != 0 {
		t.Fatalf("unexpected specs: %#v", specs)
	}

	withTok := NewProjectMcpServers(" http://mcp:8080/mcp ", " secret-bearer ")
	s1 := withTok.ServersFor("PROJECT")
	s2 := withTok.ServersFor("TICKET")
	if !reflect.DeepEqual(s1, s2) {
		t.Fatalf("ServersFor must be scope-invariant: %#v vs %#v", s1, s2)
	}
	if !reflect.DeepEqual(s1[0].AllowedTools, []string{"mcp__qits__*"}) {
		t.Fatalf("AllowedTools = %v", s1[0].AllowedTools)
	}
	if s1[0].Headers["Authorization"] != "Bearer secret-bearer" {
		t.Fatalf("Authorization header = %q", s1[0].Headers["Authorization"])
	}
	// Mutating returned header map must not affect internal state.
	s1[0].Headers["Authorization"] = "mutated"
	if got := withTok.PlatformHeaders()["Authorization"]; got != "Bearer secret-bearer" {
		t.Fatalf("internal headers mutated: %q", got)
	}
	if strings.Contains(withTok.String(), "secret-bearer") || strings.Contains(s2[0].String(), "secret-bearer") {
		t.Fatalf("String() leaked bearer token: %s / %s", withTok.String(), s2[0].String())
	}
	if strings.Contains(withTok.GoString(), "secret-bearer") || strings.Contains(s2[0].GoString(), "secret-bearer") {
		t.Fatalf("GoString() leaked bearer token")
	}
	var nilServers *ProjectMcpServers
	if nilServers.String() != "ProjectMcpServers<nil>" || len(nilServers.Servers()) != 0 || len(nilServers.PlatformHeaders()) != 0 {
		t.Fatalf("unexpected nil ProjectMcpServers behavior")
	}
	if got := formatRedactedHeaders(map[string]string{"X-Test": "val", "Authorization": "Bearer secret"}); !strings.Contains(got, "X-Test:val") || strings.Contains(got, "secret") {
		t.Fatalf("unexpected formatRedactedHeaders: %q", got)
	}
}
