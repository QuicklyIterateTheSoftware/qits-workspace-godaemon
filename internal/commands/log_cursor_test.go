package commands

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

const errorResult = `{"type":"result","is_error":true,"result":"%d"}`

// follower is a caller that keeps what it was sent, as the Chat tab does.
type follower struct {
	cursor string
	lines  []CommandLogLine
}

func (f *follower) read(b *CommandLogBuffer, q LogQuery) LogPage {
	q.Cursor = f.cursor
	page := b.Read(q)
	if page.Reset {
		f.lines = nil
	}
	f.lines = append(f.lines, page.Lines...)
	f.cursor = page.Cursor
	return page
}

func texts(lines []CommandLogLine) string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line.Content
	}
	return strings.Join(out, " ")
}

func bySequence(lines []CommandLogLine) []CommandLogLine {
	out := slices.Clone(lines)
	slices.SortStableFunc(out, func(a, b CommandLogLine) int { return cmp.Compare(a.Sequence, b.Sequence) })
	return out
}

func put(b *CommandLogBuffer, sequence int64, channel apigen.LogChannel, content string) {
	b.Append(CommandLogLine{Sequence: sequence, Channel: channel, Content: content, Timestamp: time.Unix(sequence%1000, 0)})
}

func expect(t *testing.T, page LogPage, reset bool, want string) {
	t.Helper()
	if got := texts(page.Lines); page.Reset != reset || got != want {
		t.Fatalf("reset %v with %q, want %v with %q", page.Reset, got, reset, want)
	}
}

func TestCursorStartsAgainAfterAnImport(t *testing.T) {
	b, f, q := NewCommandLogBuffer(0), &follower{}, LogQuery{Channel: apigen.LogChannelTranscript}
	expect(t, f.read(b, q), true, "")
	expect(t, f.read(b, q), false, "")
	put(b, 100, apigen.LogChannelTranscript, "a")
	put(b, 101, apigen.LogChannelTranscript, "b")
	put(b, 1, apigen.LogChannelOutput, "elsewhere")
	expect(t, f.read(b, q), false, "a b")
	before := f.cursor

	// The import gives the same sequences to other lines, and has more of them.
	b.ClearChannel(apigen.LogChannelTranscript)
	put(b, 100, apigen.LogChannelTranscript, "z")
	expect(t, f.read(b, q), true, "z") // a read in the middle of the import
	put(b, 101, apigen.LogChannelTranscript, "a")
	put(b, 102, apigen.LogChannelTranscript, "b")
	expect(t, f.read(b, q), false, "a b")
	f.cursor = before
	expect(t, f.read(b, q), true, "z a b")

	// Also when nothing was left to clear.
	b.ClearChannel(apigen.LogChannelTranscript)
	expect(t, f.read(b, q), true, "")
	b.ClearChannel(apigen.LogChannelTranscript)
	expect(t, f.read(b, q), true, "")
}

func TestCursorIsOfOneLogAndOneQuestion(t *testing.T) {
	b, other, f := NewCommandLogBuffer(0), NewCommandLogBuffer(0), &follower{}
	transcript := LogQuery{Channel: apigen.LogChannelTranscript}
	for _, log := range []*CommandLogBuffer{b, other} {
		put(log, 100, apigen.LogChannelTranscript, "a")
		put(log, 1, apigen.LogChannelOutput, "o")
	}
	f.read(b, transcript)
	expect(t, f.read(b, LogQuery{}), true, "a o")
	expect(t, f.read(b, LogQuery{Channel: apigen.LogChannelOutput}), true, "o")
	expect(t, f.read(b, LogQuery{Channel: apigen.LogChannelOutput, Severity: apigen.LogSeverityError}), true, "")
	expect(t, f.read(b, transcript), true, "a")
	expect(t, f.read(other, transcript), true, "a")
	good := f.cursor
	for _, foreign := range []string{"x", "1", good + "0", good + ".1", good[:len(good)-1], good[:len(good)-1] + "-1", strings.ToUpper(good)} {
		f.cursor = foreign
		expect(t, f.read(other, transcript), true, "a")
	}
}

// An evicted line that the caller has needs no reset, one it never saw does.
func TestCursorTellsOfEvictedLines(t *testing.T) {
	b, f, q := NewCommandLogBuffer(3), &follower{}, LogQuery{Channel: apigen.LogChannelTranscript}
	add := func(from, to int64) {
		for ; from <= to; from++ {
			put(b, from, apigen.LogChannelTranscript, fmt.Sprint(from))
		}
	}
	add(1, 3)
	f.read(b, q)
	add(4, 6)
	expect(t, f.read(b, q), false, "4 5 6")
	if got := texts(f.lines); got != "1 2 3 4 5 6" {
		t.Fatalf("the caller has %q", got)
	}
	add(7, 10)
	expect(t, f.read(b, q), true, "8 9 10")
	expect(t, f.read(b, q), false, "")
	// Lines of another channel that were evicted unseen are no loss here.
	for i := range int64(9) {
		put(b, 100+i, apigen.LogChannelOutput, "o")
	}
	expect(t, f.read(b, q), false, "")

	// The same for the bytes, and for the log of a finished command.
	big := strings.Repeat("x", MaxLogChannelBytes/4)
	b, f = NewCommandLogBuffer(0), &follower{}
	put(b, 1, apigen.LogChannelTranscript, big)
	f.read(b, q)
	for i := range int64(4) {
		put(b, 2+i, apigen.LogChannelTranscript, big)
	}
	// The log was trimmed to 7/8 of its bytes: the first two lines went, and the caller has one.
	if page := f.read(b, q); !page.Reset || len(page.Lines) != 3 {
		t.Fatalf("reset %v, %d lines", page.Reset, len(page.Lines))
	}
	b.Trim(1)
	expect(t, f.read(b, q), false, "")
}

// A chat shows its plain output until the transcript is there, then the transcript with the error
// lines of the output, whose sequences are lower.
func TestCursorOfAChat(t *testing.T) {
	b, f, q := NewCommandLogBuffer(0), &follower{}, LogQuery{Channel: apigen.LogChannelTranscript, Chat: true}
	put(b, 1, apigen.LogChannelOutput, "plain")
	expect(t, f.read(b, q), true, "plain")
	put(b, 2, apigen.LogChannelOutput, "more")
	expect(t, f.read(b, q), false, "more")
	put(b, 1000, apigen.LogChannelTranscript, "a")
	expect(t, f.read(b, q), true, "a")
	put(b, 1001, apigen.LogChannelTranscript, "b")
	expect(t, f.read(b, q), false, "b")
	failed := fmt.Sprintf(errorResult, 3)
	put(b, 3, apigen.LogChannelOutput, failed)
	put(b, 4, apigen.LogChannelOutput, "plain again")
	expect(t, f.read(b, q), false, failed)
	expect(t, f.read(b, q), false, "")
	b.ClearChannel(apigen.LogChannelTranscript)
	expect(t, f.read(b, q), true, "plain more "+failed+" plain again")
	// The cursor of the plain output is none for the terminal's transcript.
	expect(t, f.read(b, LogQuery{Channel: apigen.LogChannelTranscript}), true, "")
}

// A line never changes once it is in a log. A secret learned later masks what is written from then
// on, and the older lines only with the next import, which starts the cursor again.
func TestCursorAfterALateRedaction(t *testing.T) {
	store := NewCommandStore()
	logs := NewCommandLogService(store, nil)
	f, q := &follower{}, LogQuery{Channel: apigen.LogChannelTranscript}
	secret := strings.Repeat("late-secret-", 3)
	line := []PendingLogLine{{CommandID: "c", Sequence: 100, Channel: apigen.LogChannelTranscript, Content: "say " + secret, Timestamp: time.Unix(1, 0)}}
	logs.ImportLines(line)
	expect(t, f.read(store.Log("c"), q), true, "say "+secret)
	logs.SetRedactor(redact.New(secret))
	expect(t, f.read(store.Log("c"), q), false, "")
	logs.DeleteChannel("c", apigen.LogChannelTranscript)
	logs.ImportLines(line)
	if page := f.read(store.Log("c"), q); !page.Reset || len(page.Lines) != 1 || strings.Contains(texts(f.lines), secret) {
		t.Fatalf("reset %v, %q", page.Reset, texts(f.lines))
	}
}

// Followers of a long random session have the same lines as a caller that reads everything, at every
// step. One reads at every step, the others now and then.
func TestCursorsReplayARandomSession(t *testing.T) {
	for _, chat := range []bool{false, true} {
		for seed := range uint64(20) {
			r := rand.New(rand.NewPCG(seed, 5544))
			b := NewCommandLogBuffer(40)
			q := LogQuery{Channel: apigen.LogChannelTranscript, Chat: chat}
			followers := make([]follower, 4)
			output, transcript := int64(1), int64(1<<40)
			resets, deltas := 0, 0
			imported := map[string]bool{} // the transcript since it was last cleared
			for step := range 3000 {
				for range r.IntN(4) {
					switch n := r.IntN(100); {
					case n < 60:
						text := fmt.Sprintf("t%d-%d", step, transcript)
						put(b, transcript, apigen.LogChannelTranscript, text)
						imported[text] = true
						transcript++
					case n < 85:
						put(b, output, apigen.LogChannelOutput, fmt.Sprintf("o%d", output))
						output++
					case n < 97:
						put(b, output, apigen.LogChannelOutput, fmt.Sprintf(errorResult, output))
						output++
					case n < 98:
						b.Trim(r.IntN(60))
					default:
						b.ClearChannel(apigen.LogChannelTranscript)
						transcript = 1 << 40
						clear(imported)
					}
				}
				full := bySequence(b.Read(q).Lines)
				for i := range followers {
					f := &followers[i]
					if i > 0 && r.IntN(i*8) > 0 {
						continue
					}
					if f.read(b, q).Reset {
						resets++
					} else {
						deltas++
					}
					// It may have older lines that were evicted since, never cleared ones, and none twice.
					have := bySequence(f.lines)
					for _, line := range have {
						if line.Channel == apigen.LogChannelTranscript && !imported[line.Content] {
							t.Fatalf("seed %d step %d: follower %d still has %q", seed, step, i, line.Content)
						}
					}
					for j := 1; j < len(have); j++ {
						if have[j].Sequence == have[j-1].Sequence {
							t.Fatalf("seed %d step %d: follower %d has %q twice", seed, step, i, have[j].Content)
						}
					}
					kept := map[string]bool{}
					for _, line := range full {
						kept[line.Content] = true
					}
					have = slices.DeleteFunc(have, func(line CommandLogLine) bool { return !kept[line.Content] })
					if texts(have) != texts(full) {
						t.Fatalf("chat %v seed %d step %d: follower %d has\n%s\nof\n%s", chat, seed, step, i, texts(have), texts(full))
					}
				}
			}
			if resets == 0 || deltas < resets {
				t.Fatalf("seed %d: %d resets, %d deltas prove little", seed, resets, deltas)
			}
		}
	}
}

// Reads beside an import and a chat's output, for -race: each follower ends with the whole log.
func TestCursorsBesideAnImport(t *testing.T) {
	b, q := NewCommandLogBuffer(0), LogQuery{Channel: apigen.LogChannelTranscript, Chat: true}
	var writers, readers sync.WaitGroup
	done := make(chan struct{})
	writers.Go(func() {
		for round := range 20 {
			b.ClearChannel(apigen.LogChannelTranscript)
			for i := range int64(200) {
				put(b, 1<<40+i, apigen.LogChannelTranscript, fmt.Sprintf("%d-%d", round, i))
			}
		}
	})
	writers.Go(func() {
		for i := range int64(500) {
			put(b, i, apigen.LogChannelOutput, fmt.Sprintf(errorResult, i))
		}
	})
	followers := make([]follower, 3)
	for i := range followers {
		readers.Go(func() {
			for {
				select {
				case <-done:
					followers[i].read(b, q)
					return
				default:
					followers[i].read(b, q)
				}
			}
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	want := texts(bySequence(b.Read(q).Lines))
	for i := range followers {
		if got := texts(bySequence(followers[i].lines)); got != want {
			t.Errorf("follower %d has %d lines of %d", i, len(followers[i].lines), 700)
		}
	}
}

// Asking a full log for what is new costs no copy of it.
func TestCursorOfAnUnchangedLogIsCheap(t *testing.T) {
	b, f, q := NewCommandLogBuffer(0), &follower{}, LogQuery{Channel: apigen.LogChannelTranscript}
	for i := range int64(DefaultLogCapacity) {
		put(b, i, apigen.LogChannelTranscript, "line")
	}
	f.read(b, q)
	if n := testing.AllocsPerRun(100, func() { f.read(b, q) }); n > 10 {
		t.Fatalf("%v allocations", n)
	}
	result := testing.Benchmark(func(b2 *testing.B) {
		b2.ReportAllocs()
		for b2.Loop() {
			f.read(b, q)
		}
	})
	if result.AllocedBytesPerOp() > 1024 {
		t.Fatalf("%d bytes for each call", result.AllocedBytesPerOp())
	}
}
