package programs

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// maxBody is the most bytes of one request, packed and unpacked.
	maxBody = 1 << 20
	// maxRecords is the most records of one request.
	maxRecords = 2000
	// maxParts is the most messages within one request, so that a small body cannot become a large
	// object. A real attribute has two and takes at least ten bytes.
	maxParts = 100_000
	// maxDrain is what is read of a request that is too large, so that the program sees the answer.
	maxDrain = 16 << 20

	perMinuteRecords = 600
	perMinuteDecoded = 8 << 20
	perMinuteKept    = 1 << 20
	// perMinuteCounted is what is unpacked and counted; of what comes beyond it only the bytes are known.
	perMinuteCounted = 64 << 20

	slotWait = time.Second
)

// signal is a kind of telemetry.
type signal int

const (
	spans signal = iota
	logs
	metrics
)

var signals = map[string]signal{
	IngestPath + "/v1/traces": spans, IngestPath + "/v1/logs": logs, IngestPath + "/v1/metrics": metrics,
}

// budget is what all programs together have used of the current minute.
type budget struct {
	start                           time.Time
	records, decoded, kept, counted int
}

// minute answers the budget of now. The caller holds the lock.
func (r *Relay) minute() *budget {
	if now := r.now(); now.Sub(r.budget.start) >= time.Minute || now.Before(r.budget.start) {
		r.budget = budget{start: now}
	}
	return &r.budget
}

// serve answers a program at once. Over a limit it says 200 all the same: any other answer makes the
// program try again, wait at its end or complain. What is dropped is told by a record (sender.go).
func (r *Relay) serve(w http.ResponseWriter, req *http.Request) {
	secret, path, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	kind, known := signals["/"+path]
	var l *launch
	if known {
		l = r.find(secret)
	}
	if l == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer r.handlers.Done()
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	isJSON := isJSON(req.Header.Get("Content-Type"))
	status := r.take(l, kind, isJSON, req)
	if status == http.StatusOK {
		if isJSON {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf") // an empty answer is an empty message
	}
	w.WriteHeader(status)
}

func isJSON(contentType string) bool {
	kind, _, _ := strings.Cut(strings.ToLower(contentType), ";")
	kind = strings.TrimSpace(kind)
	return kind == "application/json" || strings.HasSuffix(kind, "+json")
}

// take reads a request, counts it, and hands on what the limits leave of it.
func (r *Relay) take(l *launch, kind signal, isJSON bool, req *http.Request) (status int) {
	if kind == metrics {
		return drain(req.Body)
	}
	select {
	case r.reading <- struct{}{}:
		defer func() { <-r.reading }()
	default:
		r.drop(l, reasonBusy, 0, req.ContentLength)
		return drain(req.Body)
	}
	if req.ContentLength > maxBody {
		r.drop(l, reasonTooLarge, 0, req.ContentLength)
		_ = drain(req.Body)
		return http.StatusRequestEntityTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil {
		return http.StatusBadRequest
	}
	if len(body) > maxBody {
		r.drop(l, reasonTooLarge, 0, int64(len(body)))
		_ = drain(req.Body)
		return http.StatusRequestEntityTooLarge
	}

	wait := time.NewTimer(slotWait)
	defer wait.Stop()
	select {
	case r.decoding <- struct{}{}:
		defer func() { <-r.decoding }()
	case <-wait.C:
		r.drop(l, reasonBusy, 0, int64(len(body)))
		return http.StatusOK
	}
	defer func() {
		// Its value could quote the body.
		if recover() != nil {
			r.drop(l, reasonMalformed, 0, int64(len(body)))
			status = http.StatusBadRequest
		}
	}()
	return r.admit(l, kind, isJSON, req.Header.Get("Content-Encoding"), body)
}

func (r *Relay) admit(l *launch, kind signal, isJSON bool, encoding string, body []byte) int {
	r.mu.Lock()
	counting := r.minute().counted < perMinuteCounted
	r.mu.Unlock()
	if !counting {
		r.drop(l, reasonRate, 0, int64(len(body)))
		return http.StatusOK
	}
	raw, err := unpack(body, encoding)
	switch {
	case errors.Is(err, errTooLarge):
		r.mu.Lock()
		r.minute().counted += maxBody
		r.mu.Unlock()
		r.drop(l, reasonTooLarge, 0, int64(len(body)))
		return http.StatusRequestEntityTooLarge
	case err != nil:
		r.drop(l, reasonMalformed, 0, int64(len(body)))
		return http.StatusBadRequest
	}
	r.mu.Lock()
	r.minute().counted += len(raw)
	r.mu.Unlock()
	records, parts, err := count(raw, kind, isJSON)
	size := int64(len(raw))
	switch {
	case err != nil:
		r.drop(l, reasonMalformed, 0, size)
		return http.StatusBadRequest
	case records > maxRecords || parts > maxParts:
		r.drop(l, reasonTooLarge, records, size)
		return http.StatusRequestEntityTooLarge
	case records == 0:
		return http.StatusOK
	}

	r.mu.Lock()
	allowed := 0
	if b := r.minute(); b.kept < perMinuteKept && b.decoded+len(raw) <= perMinuteDecoded {
		if allowed = min(records, perMinuteRecords-b.records); allowed > 0 {
			b.records += allowed
			b.decoded += len(raw)
		}
	}
	r.mu.Unlock()
	kept := 0
	if allowed > 0 {
		groups, err := decode(raw, kind, isJSON)
		if err != nil {
			r.drop(l, reasonMalformed, records, size)
			return http.StatusBadRequest
		}
		kept = r.keep(l, kind, isJSON, groups, allowed)
	}
	if left := records - kept; left > 0 {
		r.drop(l, reasonRate, left, size*int64(left)/int64(records))
	}
	return http.StatusOK
}

var errTooLarge = errors.New("too large")

// unpack answers the body without its gzip, which is told by the header or its first bytes.
func unpack(body []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity", "gzip", "x-gzip":
	default:
		return nil, errors.New("unknown encoding")
	}
	if !bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		return body, nil
	}
	packed, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(packed, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBody {
		return nil, errTooLarge
	}
	return raw, nil
}

func drain(body io.Reader) int {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrain))
	return http.StatusOK
}
