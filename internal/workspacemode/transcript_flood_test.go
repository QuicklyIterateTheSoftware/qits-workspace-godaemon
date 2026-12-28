package workspacemode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

const (
	floodSession = "11111111-1111-1111-1111-111111111111"
	floodPollMS  = 3000
	mib          = 1024 * 1024
)

// transcriptHost is qits-workspaces at the end of a line with a delay: it takes the chunks in their order and
// answers as Ingest.Accept does, which TestTheFakeHostAnswersAsTheHostDoes holds it to. Time is simulated.
type transcriptHost struct {
	t       *testing.T
	now     int64
	delay   int64 // from the send of a chunk to its answer
	shipper *TranscriptShipper
	root    string

	held map[string][]byte
	sent map[string]int64 // bytes of data
	asks int
	// mismatches are the lines "a transcript chunk does not start where the store ends".
	mismatches int
	// lose tells of a chunk that it never reaches the store.
	lose func(TranscriptChunk) bool
	line []lineEntry
}

type lineEntry struct {
	at    int64
	chunk TranscriptChunk
}

func newTranscriptHost(t *testing.T, delayMS int64) *transcriptHost {
	h := &transcriptHost{t: t, now: 1000, delay: delayMS, root: t.TempDir(), held: map[string][]byte{}, sent: map[string]int64{}}
	h.restart()
	return h
}

// restart is a recreated workspace: a new daemon that knows nothing.
func (h *transcriptHost) restart() {
	h.shipper = NewTranscriptShipper(h.send, func() int64 { return h.now }, []string{h.root})
	h.shipper.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.observe()
}

func (h *transcriptHost) observe() {
	h.shipper.Observe(AgentActivity{AgentID: S("a"), CommandID: S("c"), SessionID: S(floodSession),
		State: S(StateBusy), TranscriptPath: S(h.path(TranscriptMain))})
}

func (h *transcriptHost) path(file string) string {
	if file == TranscriptMain {
		return filepath.Join(h.root, floodSession+".jsonl")
	}
	return filepath.Join(h.root, floodSession, file)
}

func (h *transcriptHost) write(file string, content []byte) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(file)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(file), content, 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *transcriptHost) send(c TranscriptChunk) bool {
	raw, err := Encode(c)
	if err != nil {
		h.t.Fatal(err)
	}
	m, err := Decode(raw)
	if err != nil {
		h.t.Fatal(err)
	}
	c = m.(TranscriptChunk)
	h.sent[V(c.File)] += int64(len(c.Data))
	if c.Data == "" {
		h.asks++
	}
	h.line = append(h.line, lineEntry{h.now + h.delay, c})
	return true
}

// accept is Ingest.Accept.
func (h *transcriptHost) accept(c TranscriptChunk) *TranscriptResync {
	file := V(c.File)
	if c.Offset != int64(len(h.held[file])) {
		if c.Data != "" {
			h.mismatches++
		}
		return &TranscriptResync{SessionID: c.SessionID, File: c.File, Size: int64(len(h.held[file]))}
	}
	h.held[file] = append(h.held[file], c.Data...)
	return nil
}

// run lets time pass, with the polls of the runtime, until done or the end of limitMS. It answers the time taken.
func (h *transcriptHost) run(limitMS int64, done func() bool) int64 {
	h.t.Helper()
	start := h.now
	for ; h.now-start <= limitMS; h.now += 50 {
		if done != nil && done() {
			return h.now - start
		}
		for len(h.line) > 0 && h.line[0].at <= h.now {
			c := h.line[0].chunk
			h.line = h.line[1:]
			if h.lose != nil && h.lose(c) {
				continue
			}
			if answer := h.accept(c); answer != nil {
				h.shipper.Resync(*answer)
				h.shipper.TakeAnswers()
			}
		}
		if (h.now-start)%floodPollMS == 0 {
			h.shipper.Poll()
		}
	}
	if done != nil {
		h.t.Fatalf("not done after %d ms; sent %v", limitMS, h.total())
	}
	return h.now - start
}

func (h *transcriptHost) total() (n int64) {
	for _, s := range h.sent {
		n += s
	}
	return n
}

func (h *transcriptHost) holds(want map[string][]byte) func() bool {
	return func() bool { return maps.EqualFunc(h.held, want, bytes.Equal) }
}

// transcriptOf is size bytes of whole lines, no two alike.
func transcriptOf(name string, size int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < size-1200; i++ {
		fmt.Fprintf(&b, `{"file":%q,"line":%d,"text":"%s"}`+"\n", name, i, bytes.Repeat([]byte("x"), i%1000))
	}
	b.Write(bytes.Repeat([]byte("y"), size-b.Len()-1))
	b.WriteByte('\n')
	return b.Bytes()
}

func side(i int) string { return fmt.Sprintf("subagents/agent-%04d.jsonl", i) }

func TestTheFakeHostAnswersAsTheHostDoes(t *testing.T) {
	raw, err := os.ReadFile("testdata/transcript-host.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Steps []struct {
			About, Data, Held string
			Offset            int64
			Answer            *int64
		}
	}
	if err := json.Unmarshal(raw, &contract); err != nil || len(contract.Steps) == 0 {
		t.Fatal(err)
	}
	h := newTranscriptHost(t, 0)
	for _, step := range contract.Steps {
		h.send(TranscriptChunk{SessionID: S(floodSession), File: S(TranscriptMain), Offset: step.Offset, Data: step.Data})
		got := h.accept(h.line[len(h.line)-1].chunk)
		if (got == nil) != (step.Answer == nil) || got != nil && got.Size != *step.Answer {
			t.Errorf("%s: answered %+v", step.About, got)
		}
		if held := string(h.held[TranscriptMain]); held != step.Held {
			t.Errorf("%s: held %q", step.About, held)
		}
	}
	if contract.Steps[0].Offset != transcriptAskOffset {
		t.Errorf("the daemon asks at %d", int64(transcriptAskOffset))
	}
}

// The live case of 2026-12-28, smaller: the host holds everything, the workspace is recreated, and the answers
// are late.
func TestARecreatedWorkspaceSendsNothingThatTheHostHolds(t *testing.T) {
	for _, delay := range []int64{0, 100, 3000, 30_000, 95_000} {
		t.Run(fmt.Sprint(delay), func(t *testing.T) {
			h := newTranscriptHost(t, delay)
			var stored int64
			for i := range 41 {
				file, size := side(i), 2*mib
				if i == 40 {
					file, size = TranscriptMain, 21_408_630
				}
				h.held[file] = transcriptOf(file, size)
				h.write(file, h.held[file])
				stored += int64(size)
			}
			h.restart()
			h.run(300_000, nil)
			t.Logf("answers after %d ms: the host holds %d bytes; sent again %d, %d questions, %d wrong chunks",
				delay, stored, h.total(), h.asks, h.mismatches)
			if h.total() != 0 || h.mismatches != 0 || h.asks > 41*7 {
				t.Errorf("sent %d bytes, %d questions, %d wrong chunks", h.total(), h.asks, h.mismatches)
			}
		})
	}
}

func TestAFileTheHostHoldsInPartIsCompletedWithoutRepeats(t *testing.T) {
	for _, delay := range []int64{0, 100, 3000, 30_000, 95_000} {
		t.Run(fmt.Sprint(delay), func(t *testing.T) {
			h := newTranscriptHost(t, delay)
			want, missing := map[string][]byte{}, int64(0)
			for i, part := range []int{0, 1, 700_000, 3 * mib, 3*mib + 1} {
				file := side(i)
				want[file] = transcriptOf(file, 3*mib+1)
				h.write(file, want[file])
				if part > 0 {
					h.held[file] = bytes.Clone(want[file][:part])
				}
				missing += int64(len(want[file]) - part)
			}
			h.run(3_600_000, h.holds(want))
			h.run(300_000, nil)
			if h.total() != missing || h.mismatches != 0 || !h.holds(want)() {
				t.Errorf("sent %d bytes of %d missing, %d wrong chunks", h.total(), missing, h.mismatches)
			}
		})
	}
}

// Without an answer only the question goes out, ever more seldom. A late first answer still starts the upload.
func TestAHostThatNeverAnswersIsSentNothingButTheQuestion(t *testing.T) {
	h := newTranscriptHost(t, 100)
	want := map[string][]byte{TranscriptMain: transcriptOf("m", 5*mib)}
	h.write(TranscriptMain, want[TranscriptMain])
	h.lose = func(TranscriptChunk) bool { return true }
	h.run(3_600_000, nil)
	if h.total() != 0 || h.asks < 10 || h.asks > 20 {
		t.Fatalf("sent %d bytes and %d questions in an hour", h.total(), h.asks)
	}
	h.lose = nil
	h.run(400_000, h.holds(want))
}

// Any lost chunk or question is made up for, and costs no more than a window sent twice.
func TestALostFrameIsMadeUpFor(t *testing.T) {
	for _, delay := range []int64{0, 100, 30_000} {
		for lost := range 32 {
			t.Run(fmt.Sprint(delay, "/", lost), func(t *testing.T) {
				h := newTranscriptHost(t, delay)
				want := map[string][]byte{TranscriptMain: transcriptOf("m", 5*mib/2)}
				h.write(TranscriptMain, want[TranscriptMain])
				n := 0
				h.lose = func(TranscriptChunk) bool { n++; return n == lost+1 }
				h.run(1_200_000, h.holds(want))
				h.run(300_000, nil)
				if repeated := h.total() - int64(len(want[TranscriptMain])); repeated > transcriptWindow+DefaultTranscriptMaxChunkBytes {
					t.Errorf("sent %d bytes twice", repeated)
				}
			})
		}
	}
}

// The connection dies with chunks and answers on it. The same daemon goes on where the host is.
func TestALostConnectionIsMadeUpFor(t *testing.T) {
	for _, at := range []int64{0, 50, 150, 3050, 6000, 9100} {
		h := newTranscriptHost(t, 100)
		want := map[string][]byte{TranscriptMain: transcriptOf("m", 5*mib), side(1): transcriptOf("s", 5000)}
		for file, content := range want {
			h.write(file, content)
		}
		h.run(at, nil)
		h.line = nil
		h.shipper.Connected()
		h.run(120_000, h.holds(want))
		if repeated := h.total() - 5*mib - 5000; repeated > 2*transcriptWindow {
			t.Errorf("cut at %d ms: sent %d bytes twice", at, repeated)
		}
		h.run(60_000, nil)
		asks, sent := h.asks, h.total()
		h.shipper.Connected()
		h.run(60_000, nil)
		if h.asks != asks || h.total() != sent {
			t.Errorf("a new connection with everything confirmed sent %d questions", h.asks-asks)
		}
	}
}

func TestAThousandHeldFilesAreAskedForOnce(t *testing.T) {
	h := newTranscriptHost(t, 500)
	for i := range 1000 {
		h.held[side(i)] = transcriptOf(side(i), 5000)
		h.write(side(i), h.held[side(i)])
	}
	h.run(120_000, nil)
	if h.asks != 1000 || h.total() != 0 {
		t.Errorf("%d questions, %d bytes", h.asks, h.total())
	}
}

// A first upload is as fast as before, 2 MiB in each 3 seconds, and no faster: it shares a line at home.
func TestAFirstUploadKeepsItsSpeed(t *testing.T) {
	for _, delay := range []int64{50, 500, 1000} {
		h := newTranscriptHost(t, delay)
		want := map[string][]byte{TranscriptMain: transcriptOf("m", 40*mib)}
		h.write(TranscriptMain, want[TranscriptMain])
		took := h.run(600_000, h.holds(want))
		t.Logf("40 MiB with answers after %d ms: %d ms", delay, took)
		if took < 57_000 || took > 66_000 {
			t.Errorf("40 MiB took %d ms", took)
		}
	}
}

// The new lines of a live session do not wait behind old files that are uploaded.
func TestALiveLineOvertakesABacklog(t *testing.T) {
	h := newTranscriptHost(t, 200)
	for i := range 20 {
		h.write(side(i), transcriptOf(side(i), 10*mib))
	}
	live := []byte("{\"live\":0}\n")
	h.write(TranscriptMain, live)
	h.run(10_000, nil)
	for i := range 10 {
		live = append(live, fmt.Sprintf("{\"live\":%d}\n", i+1)...)
		h.write(TranscriptMain, live)
		if took := h.run(20_000, func() bool { return bytes.Equal(h.held[TranscriptMain], live) }); took > 2*floodPollMS+200 {
			t.Errorf("a live line took %d ms", took)
		}
	}
	if len(h.held) == 1 {
		t.Error("the backlog waits for ever")
	}
}

// A file that changes while it is sent is never sent again from its start, and grows on at the host.
func TestAFileThatChangesUnderTheShipper(t *testing.T) {
	whole := transcriptOf("m", 3*mib)
	for name, change := range map[string]func(*transcriptHost){
		"grown":              func(*transcriptHost) {},
		"cut":                func(h *transcriptHost) { h.write(TranscriptMain, whole[:mib/2]) },
		"deleted":            func(h *transcriptHost) { _ = os.Remove(h.path(TranscriptMain)) },
		"longer at the host": func(h *transcriptHost) { h.held[TranscriptMain] = bytes.Clone(whole) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newTranscriptHost(t, 100)
			h.write(TranscriptMain, whole[:2*mib])
			h.run(4000, nil)
			change(h)
			h.run(120_000, nil)
			before := h.total()
			if before > 2*mib || h.mismatches > 8 {
				t.Errorf("sent %d bytes, %d wrong chunks", before, h.mismatches)
			}
			longer := append(bytes.Clone(whole), "{\"end\":1}\n"...)
			h.write(TranscriptMain, longer)
			h.run(120_000, h.holds(map[string][]byte{TranscriptMain: longer}))
		})
	}
}

// The host lost its copy, or the file began anew there: it is sent again whole.
func TestAHostThatLostAFileGetsItAgain(t *testing.T) {
	h := newTranscriptHost(t, 100)
	content := transcriptOf("m", 3*mib)
	h.write(TranscriptMain, content)
	h.run(60_000, h.holds(map[string][]byte{TranscriptMain: content}))
	h.run(60_000, nil)
	delete(h.held, TranscriptMain)
	content = append(content, "{\"more\":1}\n"...)
	h.write(TranscriptMain, content)
	h.run(120_000, h.holds(map[string][]byte{TranscriptMain: content}))
}
