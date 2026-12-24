// Package receiver is a qits-observability for tests, on this machine (qits-5124). No test may send
// to the live one.
package receiver

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// Domain is the platform's in these tests; it exists nowhere.
	Domain = "platform.test"
	// Token is what the receiver's tests send with.
	Token = "fake-token-of-the-daemon-0123456789"

	host   = "observability.qits." + Domain + ":443"
	logs   = "/observability/api/otel/v1/logs"
	traces = "/observability/api/otel/v1/traces"
)

// Receiver keeps what reaches it.
type Receiver struct {
	t       testing.TB
	mu      sync.Mutex
	calls   []string
	bearers []string
	bodies  [][]byte
}

// Record is one exported log record, all values as text.
type Record struct {
	Severity   string
	Message    string
	Attributes map[string]string
	Resource   map[string]string
	TraceID    string
	SpanID     string
}

// Span is one exported span. Reason is its status description, Failed says that the status is Error.
type Span struct {
	Name       string
	Failed     bool
	Reason     string
	Attributes map[string]string
	Resource   map[string]string
	TraceID    string
	SpanID     string
	ParentID   string
	Took       time.Duration
	// Extras is how many events and links it has.
	Extras int
}

// New starts a receiver that answers with answer, or with 200, and makes it the only host the process
// reaches over http.DefaultTransport. It also sets the domain and a fake token.
func New(t testing.TB, answer http.HandlerFunc) *Receiver {
	r := &Receiver{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.keep(req)
		if answer != nil {
			answer(w, req)
		}
	}))
	t.Cleanup(func() { server.CloseClientConnections(); server.Close() })
	Dial(t, func(ctx context.Context) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
	})
	return r
}

// Dial makes dial the way to the receiver's host, and leaves none to any other.
func Dial(t testing.TB, dial func(ctx context.Context) (net.Conn, error)) {
	t.Setenv("QITS_DOMAIN", Domain)
	t.Setenv("QITS_WORKSPACE_DAEMON_DOMAIN", "")
	t.Setenv("QITS_WORKSPACE_DAEMON_TOKEN", "")
	t.Setenv("QITS_TOKEN", Token)
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("no plain connection in this test")
		},
		DialTLSContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			if address != host {
				return nil, errors.New("no connection to this host in this test")
			}
			return dial(ctx)
		},
	}
	before := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		http.DefaultTransport = before
	})
}

func (r *Receiver) keep(req *http.Request) {
	var body io.Reader = req.Body
	if req.Header.Get("Content-Encoding") == "gzip" {
		unzipped, err := gzip.NewReader(req.Body)
		if err != nil {
			r.t.Errorf("%v", err)
			return
		}
		body = unzipped
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		r.t.Errorf("%v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, req.URL.Path)
	r.bearers = append(r.bearers, req.Header.Get("Authorization"))
	r.bodies = append(r.bodies, raw)
}

// Requests is how many there were.
func (r *Receiver) Requests() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// Bearers are the Authorization headers, in order.
func (r *Receiver) Bearers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.bearers)
}

// Raw is every exported byte, uncompressed.
func (r *Receiver) Raw() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var all strings.Builder
	for _, body := range r.bodies {
		all.Write(body)
	}
	return all.String()
}

// Without fails the test unless log records came, and none of unwanted is in the bytes of anything.
func (r *Receiver) Without(unwanted ...string) {
	r.t.Helper()
	if len(r.Records()) == 0 {
		r.t.Errorf("nothing was exported")
	}
	for _, text := range unwanted {
		if raw := r.Raw(); strings.Contains(raw, text) {
			r.t.Errorf("%q was exported: %q", text, raw)
		}
	}
}

// Records decodes the log records that came. Anything but logs and spans fails the test.
func (r *Receiver) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Record
	for i, body := range r.bodies {
		if r.calls[i] == traces {
			continue
		}
		if r.calls[i] != logs {
			r.t.Errorf("a request to %s", r.calls[i])
			continue
		}
		var request collog.ExportLogsServiceRequest
		if err := proto.Unmarshal(body, &request); err != nil {
			r.t.Errorf("%v", err)
			continue
		}
		for _, resource := range request.ResourceLogs {
			of := texts(resource.Resource.Attributes)
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					out = append(out, Record{record.SeverityText, record.Body.GetStringValue(), texts(record.Attributes), maps.Clone(of),
						hex.EncodeToString(record.TraceId), hex.EncodeToString(record.SpanId)})
				}
			}
		}
	}
	return out
}

// Spans decodes the spans that came, in the order in which they ended.
func (r *Receiver) Spans() []Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Span
	for i, body := range r.bodies {
		if r.calls[i] != traces {
			continue
		}
		var request coltrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &request); err != nil {
			r.t.Errorf("%v", err)
			continue
		}
		for _, resource := range request.ResourceSpans {
			of := texts(resource.Resource.Attributes)
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					out = append(out, Span{
						Name:       span.Name,
						Failed:     span.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR,
						Reason:     span.Status.GetMessage(),
						Attributes: texts(span.Attributes),
						Resource:   maps.Clone(of),
						TraceID:    hex.EncodeToString(span.TraceId),
						SpanID:     hex.EncodeToString(span.SpanId),
						ParentID:   hex.EncodeToString(span.ParentSpanId),
						Took:       time.Duration(span.EndTimeUnixNano - span.StartTimeUnixNano),
						Extras:     len(span.Events) + len(span.Links),
					})
				}
			}
		}
	}
	return out
}

func texts(attributes []*common.KeyValue) map[string]string {
	out := map[string]string{}
	for _, a := range attributes {
		out[a.Key] = a.Value.GetStringValue()
		if _, ok := a.Value.Value.(*common.AnyValue_StringValue); !ok {
			out[a.Key] = a.Value.String()
		}
	}
	return out
}
