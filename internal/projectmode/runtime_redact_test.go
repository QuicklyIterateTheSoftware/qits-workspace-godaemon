package projectmode

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// The projects daemon redacts every stored command log line with credentials
// from its own environment (qits-4720). Synthetic values only.
func TestRuntimeCommandLogRedactsDaemonCredentials(t *testing.T) {
	const fakeHeaderSecret = "Bearer fake-mcp-header-secret-000000"
	const fakeToken = "qits_tok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	t.Setenv("QITS_MCP_HEADER_0", fakeHeaderSecret)

	rt, err := NewRuntime(Config{
		ProjectID:       "proj-1",
		RepoName:        "repo-1",
		ClaudeMount:     t.TempDir(),
		ClaudeConfigDir: t.TempDir(),
		TermGrace:       200 * time.Millisecond,
	},
		WithWorkspaceDir(t.TempDir()),
		WithSkipProvision(true),
		WithSkipCapabilityProbe(true),
		WithProcessRunner(fakeProcessRunner{}),
	)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	rt.wireCapabilities()

	raw := `{"tool_result":"QITS_TOKEN=` + fakeToken + ` auth=` + fakeHeaderSecret + `"}`
	rt.logs.Append("cmd-redact", 1, commands.LogChannelTranscript, raw, time.Now())
	stored := rt.logs.Log("cmd-redact", "", commands.LogChannelTranscript)
	want := `{"tool_result":"QITS_TOKEN=qits_tok_` + strings.Repeat("*", 43) +
		` auth=` + strings.Repeat("*", len(fakeHeaderSecret)) + `"}`
	if len(stored) != 1 || stored[0].Content != want {
		t.Fatalf("stored transcript line = %+v, want %q", stored, want)
	}
}
