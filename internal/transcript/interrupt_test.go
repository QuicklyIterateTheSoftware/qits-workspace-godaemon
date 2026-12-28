package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLines(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	content := strings.Join(lines, "\n")
	if content != "" {
		content += "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInterruptStatus(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  InterruptState
	}{
		{
			name:  "empty file",
			lines: nil,
			want:  InterruptNone,
		},
		{
			name: "normal turn without interrupt",
			lines: []string{
				`{"type":"user","message":{"content":"hello"}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}`,
			},
			want: InterruptNone,
		},
		{
			name: "partial answer then interrupted string content",
			lines: []string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"partial"}]}}`,
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
			},
			want: InterruptEnded,
		},
		{
			name: "interrupted block content during tool use with metadata afterwards",
			lines: []string{
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"cancelled"}]}}`,
				`{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`,
				`{"type":"last-prompt","lastPrompt":"hi"}`,
				`{"type":"file-history-snapshot","snapshot":{}}`,
				`{"type":"mode","mode":"default"}`,
				`{"type":"permission-mode","mode":"default"}`,
				`{"type":"api-request-route","route":"x"}`,
				`{"type":"atis-latch","value":true}`,
				`{"type":"system","subtype":"turn_duration"}`,
				`{"type":"user","isMeta":true,"message":{"content":"meta caveat"}}`,
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"late"}]}}`,
			},
			want: InterruptEnded,
		},
		{
			name: "sidechain entries after main interrupt are ignored",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"user","isSidechain":true,"message":{"content":"subagent prompt"}}`,
				`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"subagent reply"}]}}`,
				`{"type":"api-request","isSidechain":true}`,
				`{"type":"attachment","isSidechain":true,"attachment":{"type":"queued_command","prompt":"sub"}}`,
				`{"type":"queue-operation","isSidechain":true,"operation":"enqueue","content":"sub"}`,
			},
			want: InterruptEnded,
		},
		{
			name: "sidechain interrupt does not end main turn",
			lines: []string{
				`{"type":"user","isSidechain":true,"message":{"content":"[Request interrupted by user]"}}`,
			},
			want: InterruptNone,
		},
		{
			name: "queued prompt runs right after Esc",
			lines: []string{
				`{"type":"queue-operation","operation":"enqueue","content":"queued prompt"}`,
				`{"type":"queue-operation","operation":"dequeue"}`,
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"user","message":{"content":"queued prompt"}}`,
				`{"type":"api-request"}`,
			},
			want: InterruptContinued,
		},
		{
			name: "assistant after interrupt continues",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"continuing"}]}}`,
			},
			want: InterruptContinued,
		},
		{
			name: "api-request after interrupt continues",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"api-request"}`,
			},
			want: InterruptContinued,
		},
		{
			name: "queued_command attachment after interrupt continues",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"attachment","attachment":{"type":"queued_command","prompt":"next"}}`,
			},
			want: InterruptContinued,
		},
		{
			name: "remaining un-dequeued enqueue continues",
			lines: []string{
				`{"type":"queue-operation","operation":"enqueue","content":"still queued"}`,
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
			},
			want: InterruptContinued,
		},
		{
			name: "enqueue after interrupt continues",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"queue-operation","operation":"enqueue","content":"just queued"}`,
			},
			want: InterruptContinued,
		},
		{
			name: "enqueue cleared before interrupt ends cleanly",
			lines: []string{
				`{"type":"queue-operation","operation":"enqueue","content":"dropped"}`,
				`{"type":"queue-operation","operation":"remove","content":"dropped"}`,
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
			},
			want: InterruptEnded,
		},
		{
			name: "enqueue popped after interrupt ends cleanly",
			lines: []string{
				`{"type":"queue-operation","operation":"enqueue","content":"dropped"}`,
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"queue-operation","operation":"popAll"}`,
			},
			want: InterruptEnded,
		},
		{
			name: "second interrupt after continuation ends cleanly",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"user","message":{"content":"queued prompt"}}`,
				`{"type":"api-request"}`,
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
			},
			want: InterruptEnded,
		},
		{
			name: "partial trailing JSON line ignored",
			lines: []string{
				`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
				`{"type":"api-req`,
			},
			want: InterruptEnded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeLines(t, tc.lines...)
			if got := InterruptStatus(path, 0); got != tc.want {
				t.Fatalf("InterruptStatus = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestInterruptStatusOffsetAndShrink(t *testing.T) {
	if got := InterruptStatus("", 0); got != InterruptNone {
		t.Fatalf("empty path: got %s, want NONE", got)
	}
	if got := InterruptStatus(filepath.Join(t.TempDir(), "missing.jsonl"), 0); got != InterruptNone {
		t.Fatalf("missing file: got %s, want NONE", got)
	}

	path := writeLines(t,
		`{"type":"user","message":{"content":"[Request interrupted by user]"}}`,
	)
	offset := Size(path)
	if got := InterruptStatus(path, offset); got != InterruptNone {
		t.Fatalf("at EOF offset: got %s, want NONE", got)
	}

	// Append a new turn without an interrupt after offset: old interrupt before offset must not match.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"user","message":{"content":"second turn"}}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if got := InterruptStatus(path, offset); got != InterruptNone {
		t.Fatalf("after offset without interrupt: got %s, want NONE", got)
	}

	// Offset beyond file size (file shrank) falls back to 0.
	if got := InterruptStatus(path, Size(path)+1000); got != InterruptContinued {
		t.Fatalf("shrunk file fallback: got %s, want CONTINUED", got)
	}
}
