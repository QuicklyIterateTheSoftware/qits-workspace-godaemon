package codingagents

import (
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func TestEveryAgyUserRequestInAStepIsKept(t *testing.T) {
	for content, want := range map[string]string{
		"<USER_REQUEST>\none\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nm\n</ADDITIONAL_METADATA>\n<USER_REQUEST>\ntwo\n</USER_REQUEST>": "one\n\ntwo",
		"<USER_REQUEST>\none\n</USER_REQUEST><USER_REQUEST> </USER_REQUEST>":                                                           "one",
		"<USER_REQUEST>\nnever closed": "never closed",
		"no block at all":              "no block at all",
	} {
		if got := extractAgyUserRequest(content); got != want {
			t.Errorf("%q: got %q, want %q", content, got, want)
		}
	}
}

// Antigravity's per-launch home links to the config dir, and the hook reports the path in that home.
func TestAReportedAgyTranscriptIsFoundThroughThePerLaunchHome(t *testing.T) {
	mount := t.TempDir()
	service := NewAgentTranscriptService(nil, nil, nil, mount, nil)
	config := service.configDir(apigen.AgentTypeAgy)
	agent, err := NewCodingAgent(apigen.AgentTypeAgy)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// The reported file is not at the conventional place, so only the reported path finds it.
	file := write(filepath.Join(config, "brain", "other", "transcript.jsonl"))
	home := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli")
	if err := os.MkdirAll(filepath.Dir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(config, home); err != nil {
		t.Fatal(err)
	}
	resolve := func(reported string) string {
		return service.ResolveTranscript(config, agent, TranscriptSessionInfo{SessionID: "s", ReportedTranscriptPath: reported, AgentType: apigen.AgentTypeAgy})
	}
	if got := resolve(filepath.Join(home, "brain", "other", "transcript.jsonl")); got != file {
		t.Errorf("got %q, want %q", got, file)
	}
	// A link inside the config dir that leads out of it is not followed.
	outside := write(filepath.Join(t.TempDir(), "secret.jsonl"))
	link := filepath.Join(config, "brain", "link.jsonl")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got := resolve(link); got != "" {
		t.Errorf("a file outside the config dir was read: %q", got)
	}
}
