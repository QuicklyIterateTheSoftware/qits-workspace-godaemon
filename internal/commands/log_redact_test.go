package commands

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

func TestCommandLogServiceRedactsEveryChannel(t *testing.T) {
	const fakeToken = "qits_tok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const fakeSecret = "fake-delivery-secret-0123456789"
	maskedToken := "qits_tok_" + strings.Repeat("*", 43)
	maskedSecret := strings.Repeat("*", len(fakeSecret))

	logs := NewCommandLogService(NewCommandStore(), nil)
	now := time.Now()
	// Without a redactor, platform tokens are still masked.
	logs.Append("cmd-1", 1, apigen.LogChannelOutput, "QITS_TOKEN="+fakeToken, now)

	logs.SetRedactor(redact.New(fakeSecret))
	logs.Append("cmd-1", 2, apigen.LogChannelStderr, "secret "+fakeSecret, now)
	logs.ImportLines([]PendingLogLine{{
		CommandID: "cmd-1", Sequence: 3, Channel: apigen.LogChannelTranscript,
		Content: `{"out":"` + fakeToken + " " + fakeSecret + `"}`, Timestamp: now,
	}})

	want := []string{
		"QITS_TOKEN=" + maskedToken,
		"secret " + maskedSecret,
		`{"out":"` + maskedToken + " " + maskedSecret + `"}`,
	}
	got := logs.Log("cmd-1", apigen.LogSeverity{}, apigen.LogChannel{})
	if len(got) != len(want) {
		t.Fatalf("got %d lines: %+v", len(got), got)
	}
	for i, line := range got {
		if line.Content != want[i] {
			t.Fatalf("line %d = %q, want %q", i, line.Content, want[i])
		}
	}
}
