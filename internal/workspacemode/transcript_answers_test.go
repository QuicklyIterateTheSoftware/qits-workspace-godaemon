package workspacemode

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// answersHost is qits-workspaces at the other end of a real control socket of a real Runtime. It leaves the
// chunks to the test. The runtime has no regular poll, so what is sent follows from the answers.
func answersHost(t *testing.T) (*Runtime, *transcriptHost, <-chan TranscriptChunk, <-chan WorkspaceInfo, func(...Message)) {
	t.Helper()
	chunks, infos := make(chan TranscriptChunk, 10_000), make(chan WorkspaceInfo, 1)
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(1 << 24)
		conns <- c
		for {
			_, raw, err := c.Read(context.Background())
			if err != nil {
				return
			}
			switch m, _ := Decode(raw); m := m.(type) {
			case TranscriptChunk:
				chunks <- m
			case WorkspaceInfo:
				infos <- m
			}
		}
	}))
	t.Cleanup(srv.Close)
	h := newTranscriptHost(t, 0)
	dir := t.TempDir()
	rt, err := NewRuntime(Config{URL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/", WorkspaceID: "1", RepoID: "r", ClaudeMount: h.root},
		RuntimeOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), WorkspaceDir: dir, BaseDir: dir,
			AgentsDir: filepath.Join(dir, "agents"), AgentCfgDir: filepath.Join(dir, "cfg"), CgroupDir: dir, SkipProvision: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	conn := within(t, "a connection", conns)
	return rt, h, chunks, infos, func(messages ...Message) {
		t.Helper()
		for _, m := range messages {
			raw, err := Encode(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.Write(context.Background(), websocket.MessageText, raw); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not come", what)
		panic("unreachable")
	}
}

// The host lacks 1000 files. While the shipper is busy with a Poll, the host's other frames are handled, and
// then its 1000 answers cost a few looks at each file, not a thousand.
func TestOtherFramesDoNotWaitForTheShipper(t *testing.T) {
	const files = 1000
	rt, h, chunks, infos, send := answersHost(t)
	for i := range files {
		h.write(side(i), []byte(strings.Repeat("x", 999)+"\n"))
	}
	rt.shipper.Observe(AgentActivity{AgentID: S("a"), SessionID: S(floodSession), State: S(StateBusy), TranscriptPath: S(h.path(TranscriptMain))})
	rt.shipTranscripts()
	var answers []Message
	for range files {
		c := within(t, "a question", chunks)
		if c.Data != "" {
			t.Fatalf("data before an answer: %+v", c)
		}
		answers = append(answers, TranscriptResync{SessionID: c.SessionID, File: c.File})
	}

	rt.shipper.mu.Lock() // as a Poll has it while it reads files
	before, goroutines := rt.shipper.looks, runtime.NumGoroutine()
	send(answers...)
	send(Describe{})
	select {
	case <-infos:
	case <-time.After(20 * time.Second):
		t.Error("the host's other frame waits for the shipper")
	}
	if more := runtime.NumGoroutine() - goroutines; more > 10 {
		t.Errorf("%d goroutines wait with %d answers", more, files)
	}
	rt.shipper.mu.Unlock()

	for range files {
		c := within(t, "a file", chunks)
		if len(c.Data) != 1000 || c.Offset != 0 {
			t.Fatalf("sent %d bytes at %d", len(c.Data), c.Offset)
		}
	}
	rt.shipper.mu.Lock()
	defer rt.shipper.mu.Unlock()
	if looks := (rt.shipper.looks - before) / files; looks > 10 {
		t.Errorf("looked %d times at each file", looks)
	}
}

func TestTheAnswersKeepTheirOrder(t *testing.T) {
	rt, _, _, infos, send := answersHost(t)
	rt.shipper.mu.Lock()
	defer rt.shipper.mu.Unlock()
	var answers []Message
	for i := range 1000 {
		answers = append(answers, TranscriptResync{SessionID: S(floodSession), File: S(TranscriptMain), Size: int64(i)})
	}
	// The goroutine that takes the answers may have taken some already and waits with them for the lock, or
	// not: it takes them with the lock, so all are still here.
	send(answers...)
	send(Describe{})
	within(t, "the answer to describe", infos)
	rt.shipper.inbox.mu.Lock()
	defer rt.shipper.inbox.mu.Unlock()
	if len(rt.shipper.inbox.answers) != len(answers) {
		t.Fatalf("%d answers wait", len(rt.shipper.inbox.answers))
	}
	for i, a := range rt.shipper.inbox.answers {
		if a.Size != int64(i) {
			t.Fatalf("answer %d is %d", i, a.Size)
		}
	}
}

func TestTheAnswersThatWaitAreLimited(t *testing.T) {
	h := newTranscriptHost(t, 0)
	for range transcriptMaxAnswers + 100 {
		h.shipper.Resync(TranscriptResync{SessionID: S(floodSession), File: S(TranscriptMain)})
	}
	if n := len(h.shipper.inbox.answers); n != transcriptMaxAnswers {
		t.Errorf("%d answers wait", n)
	}
}

// After a new connection neither an answer nor an open question of the old one counts.
func TestAnAnswerOfTheOldConnectionDoesNotCount(t *testing.T) {
	h := newTranscriptHost(t, 0)
	h.write(TranscriptMain, []byte("{}\n"))
	h.shipper.Poll()
	h.shipper.Resync(TranscriptResync{SessionID: S(floodSession), File: S(TranscriptMain)})
	h.shipper.Connected()
	h.shipper.TakeAnswers()
	h.shipper.Poll()
	if h.asks != 2 || h.total() != 0 {
		t.Errorf("%d questions and %d bytes", h.asks, h.total())
	}
	h.shipper.Resync(TranscriptResync{SessionID: S(floodSession), File: S(TranscriptMain)})
	h.shipper.TakeAnswers()
	if h.total() != 3 {
		t.Errorf("%d bytes after the answer of the new connection", h.total())
	}
}

// New lines wait for the answer too, or it would name less than was sent.
func TestNothingIsSentWhileAQuestionIsOpen(t *testing.T) {
	h := newTranscriptHost(t, 0)
	h.write(TranscriptMain, []byte("{}\n"))
	h.run(floodPollMS, nil)
	h.now += transcriptConfirmAfter.Milliseconds()
	h.shipper.Poll()
	if h.asks != 2 || h.total() != 3 {
		t.Fatalf("%d questions and %d bytes", h.asks, h.total())
	}
	h.write(TranscriptMain, []byte("{}\n{}\n"))
	h.shipper.Poll()
	if h.total() != 3 {
		t.Error("sent while the question is open")
	}
	h.run(0, nil)
	if h.total() != 6 || h.mismatches != 0 {
		t.Errorf("%d bytes and %d wrong chunks after the answer", h.total(), h.mismatches)
	}
}

// The same for a file that was left when the queue was full, and whose question was opened since.
func TestWhatWasRefusedWaitsForAnOpenQuestion(t *testing.T) {
	h := newTranscriptHost(t, 0)
	full := false
	var sent []string
	h.shipper = NewTranscriptShipper(func(c TranscriptChunk) bool {
		if full && c.Data != "" {
			return false
		}
		sent = append(sent, V(c.File)+" "+c.Data)
		return true
	}, func() int64 { return h.now }, []string{h.root})
	h.observe()
	answer := func(file string, size int64) {
		h.shipper.Resync(TranscriptResync{SessionID: S(floodSession), File: S(file), Size: size})
	}
	h.write(TranscriptMain, []byte("1\n"))
	h.write(side(1), []byte("12345\n"))
	h.shipper.Poll()
	answer(TranscriptMain, 2)
	answer(side(1), 6)
	h.shipper.Poll()
	h.write(TranscriptMain, []byte("1\n2\n"))
	h.write(side(1), []byte("12345\n67890\n"))
	full, sent = true, nil
	h.shipper.Poll()
	answer(TranscriptMain, 0) // less than before: the question is open
	h.shipper.TakeAnswers()
	full = false
	h.shipper.inbox.goOn = true
	h.shipper.TakeAnswers()
	if len(sent) != 1 || sent[0] != side(1)+" 67890\n" {
		t.Errorf("sent %q", sent)
	}
}

// The runtime goes on where a frame was refused, as soon as the socket has written what waited.
func TestTheEmptyQueueOfTheSocketWakesTheShipper(t *testing.T) {
	rt, h, chunks, _, _ := answersHost(t)
	h.write(TranscriptMain, []byte("{}\n"))
	rt.shipper.Observe(AgentActivity{AgentID: S("a"), SessionID: S(floodSession), State: S(StateBusy), TranscriptPath: S(h.path(TranscriptMain))})
	rt.shipper.setRefused(true)
	rt.controlSocket.Send(Heartbeat{WorkspaceID: S("1")})
	within(t, "the question", chunks)
}

type fullLine struct{ waiting, sent int }

func (l *fullLine) QueueLen() int                { return l.waiting }
func (l *fullLine) SendIfConnected(Message) bool { l.sent++; return true }

func TestNoDataBehindSixteenWaitingFrames(t *testing.T) {
	data, question := TranscriptChunk{Data: "{}\n"}, TranscriptChunk{Offset: transcriptAskOffset}
	for _, c := range []struct {
		waiting int
		chunk   TranscriptChunk
		sent    bool
	}{{15, data, true}, {16, data, false}, {100, data, false}, {16, question, true}} {
		line := &fullLine{waiting: c.waiting}
		if got := sendTranscript(line, c.chunk); got != c.sent || (line.sent == 1) != c.sent {
			t.Errorf("%d waiting, %d bytes: %v", c.waiting, len(c.chunk.Data), got)
		}
	}
}

// smallFiles is a shipper at a line that takes 16 frames each perStep and a host that answers at once, in the time
// of synctest. It writes n files of 1 KiB, and calls each after every step until that is false.
func smallFiles(t *testing.T, n int, perStep time.Duration, each func(ts *TranscriptShipper, main string, held map[string]int) bool) {
	root := t.TempDir()
	main := filepath.Join(root, floodSession+".jsonl")
	if err := os.MkdirAll(filepath.Join(root, floodSession, TranscriptSubagents), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(filepath.Join(root, floodSession, side(i)), []byte(strings.Repeat("x", 1023)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var queue []TranscriptChunk
		shipper := NewTranscriptShipper(func(c TranscriptChunk) bool {
			mu.Lock()
			defer mu.Unlock()
			if c.Data != "" && len(queue) >= transcriptQueueFrames {
				return false
			}
			queue = append(queue, c)
			return true
		}, nil, []string{root})
		shipper.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		shipper.Observe(AgentActivity{AgentID: S("a"), SessionID: S(floodSession), State: S(StateBusy), TranscriptPath: S(main)})
		shipper.PollSoon()
		held := map[string]int{}
		for more := true; more; {
			synctest.Wait()
			mu.Lock()
			frames := queue
			queue = nil
			mu.Unlock()
			for _, c := range frames {
				if c.Offset == int64(held[V(c.File)]) {
					held[V(c.File)] += len(c.Data)
				} else {
					shipper.Resync(TranscriptResync{SessionID: c.SessionID, File: c.File, Size: int64(held[V(c.File)])})
					shipper.TakeAnswersSoon()
				}
			}
			more = each(shipper, main, held)
			shipper.QueueEmpty()
			time.Sleep(perStep)
		}
	}) // fails when a goroutine is left
}

// 6 MiB in small files, more than the queue takes at once, are there after two renewals of the budget. Nothing
// but the answers and the empty queue drives the shipper, and nothing of it is left at the end.
func TestTheUploadGoesOnWithoutTheRegularPoll(t *testing.T) {
	const files = 6 * 1024
	var start time.Time
	smallFiles(t, files, time.Millisecond, func(ts *TranscriptShipper, _ string, held map[string]int) bool {
		if start.IsZero() {
			start = time.Now()
		}
		took := time.Since(start)
		if len(held) < files && took < time.Minute {
			return true
		}
		if len(held) != files || took < 6*time.Second || took > 7*time.Second {
			t.Errorf("%d of %d files after %v", len(held), files, took)
		}
		// A Poll for the questions, one for the answers, and one or two at each renewal of the budget.
		if looks := ts.looks / files; looks > 8 {
			t.Errorf("looked %d times at each file", looks)
		}
		return false
	})
}

// On a fast and on a slow line the new lines of a live session wait for the next regular poll at most.
func TestALiveLineOvertakesManySmallFiles(t *testing.T) {
	for _, perStep := range []time.Duration{time.Millisecond, 20 * time.Millisecond} {
		var polled, written time.Time
		size, lines := 0, 0
		var worst time.Duration
		smallFiles(t, 10*1024, perStep, func(ts *TranscriptShipper, main string, held map[string]int) bool {
			if written.IsZero() || held[TranscriptMain] == size && time.Since(written) > 700*time.Millisecond {
				size += 3
				lines++
				written = time.Now()
				if err := os.WriteFile(main, []byte(strings.Repeat("{}\n", lines)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if held[TranscriptMain] < size {
				worst = max(worst, time.Since(written))
			}
			if polled.IsZero() || time.Since(polled) >= 3*time.Second {
				polled = time.Now()
				ts.PollSoon()
			}
			return len(held) < 10*1024+1 && worst < time.Minute
		})
		t.Logf("%d live lines beside 10240 files, one waited at most %v", lines, worst)
		if worst > 3*time.Second+5*perStep || lines < 4 {
			t.Errorf("a line waited %v of %d", worst, lines)
		}
	}
}
