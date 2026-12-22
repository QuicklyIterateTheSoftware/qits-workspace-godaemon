package workspacemode

import (
	"strings"
	"sync"
	"testing"
)

// Regression: cmd.Wait closes the pipes, so stderr reads must finish before it.
func TestExecuteRunCommandStderrNeverTruncated(t *testing.T) {
	for i := 0; i < 200; i++ {
		var mu sync.Mutex
		var stderr strings.Builder
		ExecuteRunCommand(RunCommand{
			CorrelationID: S("r"),
			Argv:          []string{"sh", "-c", "printf out; printf err >&2"},
		}, func(m Message) {
			if c, ok := m.(CommandChunk); ok && c.Stream == StreamStderr {
				mu.Lock()
				stderr.WriteString(V(c.Text))
				mu.Unlock()
			}
		})
		mu.Lock()
		got := stderr.String()
		mu.Unlock()
		if got != "err" {
			t.Fatalf("run %d: stderr = %q, want %q", i, got, "err")
		}
	}
}
