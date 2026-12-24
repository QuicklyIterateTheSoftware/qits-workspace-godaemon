package programs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

const (
	// maxQueued is the most bytes that wait for qits-observability; what comes when it is full is dropped.
	maxQueued = 2 << 20
	// batchSize is about the most bytes of one request to qits-observability, which takes 1 MiB.
	batchSize = 256 << 10

	sendTimeout  = 10 * time.Second
	refusalPause = 10 * time.Minute
	maxBackoff   = time.Minute
	reportEvery  = time.Minute
	// maxReports is the most drop records at once; the smallest beyond them share one.
	maxReports = 20
)

// Why records were dropped.
const (
	reasonRate      = "over_the_limit"
	reasonTooLarge  = "request_too_large"
	reasonBusy      = "relay_busy"
	reasonMalformed = "malformed"
	reasonQueue     = "queue_full"
	reasonRefused   = "refused"
)

type chunk struct {
	launch  *launch
	records int
	data    []byte
}

type dropKey struct {
	launch *launch // nil for several
	reason string
}

type dropped struct{ records, bytes, requests int64 }

// queue is what waits, and what is to be told. The relay's lock guards it. Only the sender takes out.
type queue struct {
	chunks [2][]chunk // by signal
	size   [2]int

	drops     map[dropKey]dropped
	dropsFrom time.Time

	// after is when the next request may go, backoff how long the last failure made it wait.
	after   time.Time
	backoff time.Duration
	said    time.Time
}

// add queues a chunk, unless the minute or the queue has no room for it.
func (r *Relay) add(l *launch, kind signal, records int, data []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, q := r.minute(), &r.queue
	if data == nil {
		r.dropLocked(l, reasonMalformed, records, 0)
		return true
	}
	if b.kept+len(data) > perMinuteKept {
		b.kept = perMinuteKept // or smaller ones would go on
		return false
	}
	b.kept += len(data)
	if q.size[spans]+q.size[logs]+len(data) > maxQueued {
		r.dropLocked(l, reasonQueue, records, int64(len(data)))
		return true
	}
	r.push(chunk{l, records, data}, kind)
	return true
}

func (r *Relay) push(c chunk, kind signal) {
	q := &r.queue
	q.chunks[kind] = append(q.chunks[kind], c)
	q.size[kind] += len(c.data)
	if q.size[kind] >= batchSize {
		select {
		case r.full <- struct{}{}:
		default:
		}
	}
}

// drop remembers what did not go. records is 0 when it was not counted.
func (r *Relay) drop(l *launch, reason string, records int, bytes int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropLocked(l, reason, records, bytes)
}

func (r *Relay) dropLocked(l *launch, reason string, records int, bytes int64) {
	q := &r.queue
	if len(q.drops) == 0 {
		q.drops, q.dropsFrom = map[dropKey]dropped{}, r.now()
	}
	key := dropKey{l, reason}
	if _, known := q.drops[key]; !known && len(q.drops) >= maxLaunches {
		key.launch = nil
	}
	q.drops[key] = q.drops[key].plus(dropped{int64(records), max(0, bytes), 1})
}

func (d dropped) plus(o dropped) dropped {
	return dropped{d.records + o.records, d.bytes + o.bytes, d.requests + o.requests}
}

// report queues a warning for each launch that lost records, beside the programs' budget.
func (r *Relay) report(atOnce bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := &r.queue
	if len(q.drops) == 0 || !atOnce && r.now().Sub(q.dropsFrom) < reportEvery {
		return
	}
	type entry struct {
		dropKey
		dropped
	}
	var entries []entry
	for key, d := range q.drops {
		entries = append(entries, entry{key, d})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(b.records, a.records), cmp.Compare(b.bytes, a.bytes))
	})
	if len(entries) > maxReports {
		rest := entry{dropKey: dropKey{nil, "several"}}
		for _, e := range entries[maxReports-1:] {
			rest.dropped = rest.plus(e.dropped)
		}
		entries = append(entries[:maxReports-1], rest)
	}
	now := uint64(r.now().UnixNano())
	for _, e := range entries {
		l := e.launch
		if l == nil {
			l = &launch{attributes: []*common.KeyValue{textAttribute(programAttribute, "true")}}
			for key, value := range r.cfg.Attributes {
				l.attributes = append(l.attributes, textAttribute(key, value))
			}
		}
		r.push(chunk{l, 0, pack(group{
			resource: &resource.Resource{Attributes: append([]*common.KeyValue{textAttribute(serviceAttribute, "qits-with-telemetry")}, l.attributes...)},
			logs: []*logpb.LogRecord{{
				TimeUnixNano: now, ObservedTimeUnixNano: now,
				SeverityNumber: logpb.SeverityNumber_SEVERITY_NUMBER_WARN, SeverityText: "WARN",
				Body: text("records of a program were dropped"),
				Attributes: []*common.KeyValue{
					textAttribute("reason", e.reason),
					{Key: "records", Value: number(e.records)},
					{Key: "bytes", Value: number(e.bytes)},
					{Key: "requests", Value: number(e.requests)},
				},
			}},
		})}, logs)
	}
	q.drops = nil
}

// run sends what is collected until ctx ends.
func (r *Relay) run(ctx context.Context) {
	defer close(r.done)
	tick := time.NewTicker(r.sendEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-r.full:
		}
		r.mu.Lock()
		waiting := r.now().Before(r.queue.after)
		r.mu.Unlock()
		if waiting {
			continue
		}
		// While nothing goes out, the drops are not told either but added up.
		r.report(false)
		r.flush(ctx)
	}
}

// last sends what is left, unless the last request failed.
func (r *Relay) last() {
	r.mu.Lock()
	failing := r.now().Before(r.queue.after)
	r.mu.Unlock()
	if failing {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	r.report(true)
	r.flush(ctx)
}

func (r *Relay) flush(ctx context.Context) {
	for _, kind := range []signal{spans, logs} {
		for {
			batch, n := r.next(kind)
			if n == 0 {
				break
			}
			if !r.deliver(ctx, kind, batch, n) {
				return
			}
		}
	}
}

// next answers the oldest chunks as one request, and how many they are. They stay in the queue.
func (r *Relay) next(kind signal) (batch []byte, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.queue.chunks[kind] {
		if n > 0 && len(batch)+len(c.data) > batchSize {
			break
		}
		batch = append(batch, c.data...)
		n++
	}
	return batch, n
}

// deliver sends the first n chunks, and answers whether the next may follow.
func (r *Relay) deliver(ctx context.Context, kind signal, batch []byte, n int) bool {
	status, err := r.send(ctx, kind, batch)
	if ctx.Err() != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	q := &r.queue
	taken := func(reason string) {
		for _, c := range q.chunks[kind][:n] {
			q.size[kind] -= len(c.data)
			if reason != "" && c.records > 0 {
				r.dropLocked(c.launch, reason, c.records, int64(len(c.data)))
			}
		}
		q.chunks[kind] = slices.Delete(q.chunks[kind], 0, n)
	}
	switch {
	case err == nil && status/100 == 2:
		taken("")
		q.after, q.backoff = time.Time{}, 0
		return true
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		taken(reasonRefused)
		q.after = r.now().Add(refusalPause)
		r.cfg.Stdout.Warn("the telemetry of programs is refused; pausing it", "reason", daemonlog.RequestFailed, "status", status,
			"retrySeconds", int(refusalPause.Seconds()))
		return false
	case err != nil || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500:
		q.backoff = min(maxBackoff, max(r.sendEvery, 2*q.backoff))
		q.after = r.now().Add(q.backoff)
		r.failed(status, err)
		return false
	}
	taken(reasonRefused)
	r.failed(status, err)
	return true
}

// failed writes at most one line a minute. The caller holds the lock.
func (r *Relay) failed(status int, err error) {
	if now := r.now(); now.Sub(r.queue.said) >= time.Minute {
		r.queue.said = now
		r.cfg.Stdout.Warn("sending the telemetry of programs failed", "reason", daemonlog.Because(err, daemonlog.RequestFailed),
			"status", status, "err", err)
	}
}

func (r *Relay) send(ctx context.Context, kind signal, body []byte) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	path := "/v1/traces"
	if kind == logs {
		path = "/v1/logs"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://observability.qits."+r.cfg.Domain+IngestPath+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	token := strings.TrimSpace(r.cfg.Token())
	if token == "" {
		return 0, errors.New("the daemon has no token")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-protobuf")
	// A redirect is an answer like any other: the token goes to no other host.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxText))
	return res.StatusCode, nil
}
