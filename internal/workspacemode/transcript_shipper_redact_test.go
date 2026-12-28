package workspacemode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// Synthetic, obviously fake credentials only (qits-4720).
const (
	shipperFakeToken  = "qits_tok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	shipperFakeSecret = "fake-delivery-secret-0123456789"
)

func redactingShipper(t *testing.T, root string, maxChunk int) (*TranscriptShipper, *[]TranscriptChunk) {
	t.Helper()
	var chunks []TranscriptChunk
	shipper := NewTranscriptShipperWithLimits(
		func(c TranscriptChunk) bool {
			chunks = append(chunks, c)
			return true
		},
		func() int64 { return 1000 },
		[]string{root},
		maxChunk,
		1<<30,
	)
	shipper.SetRedactor(redact.New(shipperFakeSecret))
	return shipper, &chunks
}

func observeMain(shipper *TranscriptShipper, mainPath string) {
	shipper.Observe(AgentActivity{
		CommandID:      S("cmd-1"),
		SessionID:      S("sess-1"),
		State:          S(StateIdle),
		HookEvent:      S("Stop"),
		TranscriptPath: S(mainPath),
	})
	// The host holds nothing of it.
	shipper.Resync(TranscriptResync{SessionID: S("sess-1"), File: S(TranscriptMain), Size: 0})
}

func pollUntilDrained(t *testing.T, shipper *TranscriptShipper, chunks *[]TranscriptChunk) {
	t.Helper()
	for i := 0; i < 100; i++ {
		before := len(*chunks)
		shipper.Poll()
		if len(*chunks) == before {
			return
		}
	}
	t.Fatal("shipper never drained")
}

func assertContiguous(t *testing.T, chunks []TranscriptChunk, size int64) string {
	t.Helper()
	var all strings.Builder
	var next int64
	for _, c := range chunks {
		if c.Offset != next {
			t.Fatalf("chunk offset %d, want raw position %d", c.Offset, next)
		}
		next += int64(len(c.Data))
		all.WriteString(c.Data)
	}
	if next != size {
		t.Fatalf("shipped %d bytes, file holds %d", next, size)
	}
	return all.String()
}

func TestTranscriptShipperMasksCredentialsLengthPreserving(t *testing.T) {
	root := t.TempDir()
	mainPath := filepath.Join(root, "projects", "-ws", "sess-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"type":"user","text":"hello"}` + "\n" +
		`{"tool_result":"QITS_TOKEN=` + shipperFakeToken + `"}` + "\n" +
		`{"tool_result":"QITS_DELIVERY_TOKEN=` + shipperFakeSecret + `"}` + "\n"
	if err := os.WriteFile(mainPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	shipper, chunks := redactingShipper(t, root, DefaultTranscriptMaxChunkBytes)
	observeMain(shipper, mainPath)
	pollUntilDrained(t, shipper, chunks)

	shipped := assertContiguous(t, *chunks, int64(len(content)))
	if strings.Contains(shipped, shipperFakeToken) || strings.Contains(shipped, shipperFakeSecret) {
		t.Fatalf("credential shipped in clear: %s", shipped)
	}
	want := strings.ReplaceAll(content, shipperFakeToken, "qits_tok_"+strings.Repeat("*", 43))
	want = strings.ReplaceAll(want, shipperFakeSecret, strings.Repeat("*", len(shipperFakeSecret)))
	if shipped != want {
		t.Fatalf("shipped %q, want %q", shipped, want)
	}
}

func TestTranscriptShipperHoldsBackTokenStraddlingLongLineCut(t *testing.T) {
	for _, secret := range []string{shipperFakeToken, shipperFakeSecret} {
		root := t.TempDir()
		mainPath := filepath.Join(root, "projects", "-ws", "sess-1.jsonl")
		if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
			t.Fatal(err)
		}
		// One >128 KiB line whose secret starts 20 bytes before the cut.
		maxChunk := DefaultTranscriptMaxChunkBytes
		prefix := `{"tool_result":"` + strings.Repeat("x", maxChunk-20-len(`{"tool_result":"`))
		content := prefix + secret + strings.Repeat("y", 1000) + `"}` + "\n"
		if err := os.WriteFile(mainPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		shipper, chunks := redactingShipper(t, root, maxChunk)
		observeMain(shipper, mainPath)
		pollUntilDrained(t, shipper, chunks)

		if len(*chunks) < 2 {
			t.Fatalf("expected the long line to be cut, got %d chunk(s)", len(*chunks))
		}
		shipped := assertContiguous(t, *chunks, int64(len(content)))
		if strings.Contains(shipped, secret) {
			t.Fatalf("secret shipped in clear")
		}
		masked := strings.Repeat("*", len(secret))
		if strings.HasPrefix(secret, "qits_tok_") {
			masked = "qits_tok_" + strings.Repeat("*", 43)
		}
		if !strings.Contains((*chunks)[1].Data, masked) {
			t.Fatalf("second chunk does not carry the whole masked secret: %.80q", (*chunks)[1].Data)
		}
		if (*chunks)[0].Offset != 0 || int64(len((*chunks)[0].Data)) != (*chunks)[1].Offset {
			t.Fatalf("offsets not on raw bytes: %d, %d", (*chunks)[0].Offset, (*chunks)[1].Offset)
		}
		if len((*chunks)[0].Data) != len(prefix) {
			t.Fatalf("first chunk is %d bytes, want cut before the secret at %d", len((*chunks)[0].Data), len(prefix))
		}
	}
}
