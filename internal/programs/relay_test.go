package programs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

const (
	planted = "hunter2-Planted"
	traces  = "/v1/traces"
	logsTo  = "/v1/logs"
)

type fixture struct {
	*Relay
	t      *testing.T
	stdout *bytes.Buffer
	// answers are all bytes that a program or a registration got.
	answers bytes.Buffer
}

func newRelay(t *testing.T) *fixture {
	f := &fixture{t: t, stdout: &bytes.Buffer{}}
	f.Relay = New(Config{
		Domain: receiver.Domain, Token: func() string { return receiver.Token },
		Attributes: map[string]string{"qits.workspace.id": "ws-7", "qits.repository.name": "repo-a", "qits.project.id": "p-1"},
		Environ:    []string{"QITS_TOKEN=" + receiver.Token}, Stdout: daemonlog.New(f.stdout, nil),
	})
	f.sendEvery = time.Hour // Close sends
	t.Cleanup(f.Close)
	return f
}

// register answers the launch's address.
func (f *fixture) register(request string) LaunchAnswer {
	f.t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/telemetry/launches", strings.NewReader(request))
	req.Header.Set("Content-Type", "application/json")
	f.Register(w, req)
	f.answers.Write(w.Body.Bytes())
	var answer LaunchAnswer
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &answer) != nil {
		f.t.Fatalf("%d %s", w.Code, w.Body)
	}
	return answer
}

// plain reaches loopback although the receiver has replaced the default transport.
var plain = &http.Client{Transport: &http.Transport{}}

func (f *fixture) post(address, contentType string, body []byte, header ...string) int {
	f.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, address, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := plain.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	answer, _ := io.ReadAll(res.Body)
	f.answers.Write(answer)
	_ = res.Header.Write(&f.answers)
	return res.StatusCode
}

func (f *fixture) message(address, path string, m proto.Message) int {
	f.t.Helper()
	body, err := proto.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.post(address+path, "application/x-protobuf", body)
}

func spansOf(list ...*tracepb.Span) *coltrace.ExportTraceServiceRequest {
	return &coltrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: list}}}}}
}

func logsOf(list ...*logpb.LogRecord) *collog.ExportLogsServiceRequest {
	return &collog.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{ScopeLogs: []*logpb.ScopeLogs{{LogRecords: list}}}}}
}

func many(n int) []*tracepb.Span {
	out := make([]*tracepb.Span, n)
	for i := range out {
		out[i] = &tracepb.Span{TraceId: make([]byte, 16), SpanId: make([]byte, 8), Name: "GET /api/items", StartTimeUnixNano: 1, EndTimeUnixNano: 2,
			Attributes: []*common.KeyValue{textAttribute("http.request.method", "GET"), textAttribute("url.path", "/api/items")}}
	}
	return out
}

func zipped(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write(b)
	_ = w.Close()
	return out.Bytes()
}

// bomb is less than a megabyte that unpacks to 200.
func bomb() []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	for range 200 {
		_, _ = w.Write(make([]byte, 1<<20))
	}
	_ = w.Close()
	return out.Bytes()
}

func open(address string) bool {
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err == nil {
		conn.Close()
	}
	return err == nil
}

// Close may come before the server has begun to serve (qits-5231): the port is closed when it returns.
func TestAClosedRelayHasNoPort(t *testing.T) {
	for i := range 200 {
		r := New(Config{})
		if _, err := r.launch(LaunchRequest{}); err != nil {
			t.Fatal(err)
		}
		r.Close()
		if host := r.address; open(host) {
			t.Fatalf("round %d: %s still listens", i, host)
		}
	}
}

func TestNothingListensUnlessAProgramIsRegistered(t *testing.T) {
	r := receiver.New(t, nil)
	f := newRelay(t)
	if f.server != nil || f.done != nil {
		t.Fatal("it runs already")
	}
	answer := f.register(`{}`)
	host := strings.Split(answer.Address, "/")[2]
	if !strings.HasPrefix(host, "127.0.0.1:") || strings.HasSuffix(host, ":4317") || strings.HasSuffix(host, ":4318") || !open(host) {
		t.Errorf("listens at %s", host)
	}
	if f.register(`{}`).Address == answer.Address {
		t.Error("two launches share an address")
	}
	f.Close()
	if open(host) {
		t.Error("it still listens")
	}
	if _, err := f.launch(LaunchRequest{}); err == nil {
		t.Error("a closed relay takes a launch")
	}
	if r.Requests() != 0 {
		t.Error("it sends without records")
	}
}

const jsonSpans = `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"shop"}},
 {"key":"qits.workspace.id","value":{"stringValue":"ws-666"}},{"key":"QITS.agent.id","value":{"stringValue":"forged"}},
 {"key":"host.name","value":{"stringValue":"box"}},{"key":"process.command_args","value":{"arrayValue":{"values":[{"stringValue":"--x"}]}}}]},
 "scopeSpans":[{"scope":{"name":"lib"},"spans":[{"traceId":"5b8efff798038103d269b633813fc60c","spanId":"EEE19B7EC3C1B174",
 "parentSpanId":"eee19b7ec3c1b173","name":"op","kind":3,"startTimeUnixNano":"1544712660000000000","endTimeUnixNano":1544712661000000000,
 "attributes":[{"key":"n","value":{"intValue":"12"}}],"status":{"code":2,"message":"no"},"someday":{"a":[1]}}]}]}]}`

func TestRecordsArriveInEveryForm(t *testing.T) {
	r := receiver.New(t, nil)
	f := newRelay(t)
	l := f.register(`{"service":"fallback","program":"shop","agentId":"agent-1","workId":"qits-5126"}`)
	id := func(n int) []byte { return bytes.Repeat([]byte{0xab}, n) }
	span := &tracepb.Span{TraceId: id(16), SpanId: id(8), Name: "binary", Kind: tracepb.Span_SPAN_KIND_SERVER}
	record := &logpb.LogRecord{Body: text("hello"), SeverityText: "INFO", TraceId: id(16), SpanId: id(8)}
	unnamed := spansOf(span)
	unnamed.ResourceSpans[0].Resource = &resource.Resource{Attributes: []*common.KeyValue{textAttribute("service.name", "unknown_service:node")}}
	raw, _ := proto.Marshal(unnamed)
	for name, status := range map[string]int{
		"JSON":             f.post(l.Address+traces, "application/json; charset=utf-8", []byte(jsonSpans), "Authorization", "Bearer "+planted),
		"JSON packed":      f.post(l.Address+traces, "application/json", zipped([]byte(jsonSpans)), "Content-Encoding", "gzip"),
		"protobuf":         f.post(l.Address+traces, "application/x-protobuf", raw, "Authorization", "Bearer "+planted, "X-Api-Key", planted),
		"protobuf packed":  f.post(l.Address+traces, "application/x-protobuf", zipped(raw), "Content-Encoding", "gzip"),
		"a log":            f.message(l.Address, logsTo, logsOf(record)),
		"a log in JSON":    f.post(l.Address+logsTo, "application/json", []byte(`{"resource_logs":[{"scope_logs":[{"log_records":[{"body":{"stringValue":"json"},"traceId":"5b8efff798038103d269b633813fc60c"}]}]}]}`)),
		"metrics":          f.post(l.Address+"/v1/metrics", "application/x-protobuf", []byte("anything "+planted)),
		"nothing":          f.post(l.Address+traces, "application/x-protobuf", nil),
		"nothing, in JSON": f.post(l.Address+logsTo, "application/json", nil),
	} {
		if status != http.StatusOK {
			t.Errorf("%s: %d", name, status)
		}
	}
	base, _ := strings.CutSuffix(l.Address, IngestPath)
	for name, c := range map[string]struct {
		got, want int
	}{
		"another path":         {f.post(base+"/v1/traces", "application/json", nil), 404},
		"another launch":       {f.post(base[:len(base)-1]+"x"+IngestPath+traces, "application/json", nil), 404},
		"no launch":            {f.post("http://"+f.address+IngestPath+traces, "application/json", nil), 404},
		"broken":               {f.post(l.Address+traces, "application/x-protobuf", []byte("\x0a\xff")), 400},
		"broken JSON":          {f.post(l.Address+traces, "application/json", []byte(`{"resourceSpans":[`)), 400},
		"JSON of another kind": {f.post(l.Address+traces, "application/json", []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":1}]}]}]}`)), 400},
		"broken gzip":          {f.post(l.Address+traces, "application/x-protobuf", []byte("\x1f\x8bxx")), 400},
		"unknown packing":      {f.post(l.Address+traces, "application/x-protobuf", raw, "Content-Encoding", "br"), 400},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d", name, c.got)
		}
	}
	res, err := plain.Get(l.Address + traces)
	if err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %v %v", res, err)
	}
	res.Body.Close()
	f.Close()

	if got := r.Bearers(); len(got) == 0 || got[0] != "Bearer "+receiver.Token {
		t.Errorf("%d requests, or another bearer", len(got))
	}
	secret := strings.Split(l.Address, "/")[3]
	r.Without(planted, receiver.Token, secret, "ws-666", "forged", "box", "--x")
	for name, said := range map[string]string{"an answer": f.answers.String(), "the log": f.stdout.String()} {
		if strings.Contains(said, receiver.Token) || name == "the log" && strings.Contains(said, secret) {
			t.Errorf("%s tells a secret", name)
		}
	}
	names := map[string]int{}
	for _, s := range r.Spans() {
		names[s.Name]++
		want := map[string]string{"service.name": "shop", "qits.workspace.program": "true", "qits.program.launch": l.Launch, "qits.program.command": "shop",
			"qits.agent.id": "agent-1", "qits.work.id": "qits-5126", "qits.workspace.id": "ws-7", "qits.repository.name": "repo-a", "qits.project.id": "p-1"}
		if s.Name == "binary" {
			want["service.name"] = "fallback"
			if s.TraceID != strings.Repeat("ab", 16) || s.SpanID != strings.Repeat("ab", 8) || s.ParentID != "" {
				t.Errorf("ids %s %s %s", s.TraceID, s.SpanID, s.ParentID)
			}
		} else if s.TraceID != "5b8efff798038103d269b633813fc60c" || s.SpanID != "eee19b7ec3c1b174" || s.ParentID != "eee19b7ec3c1b173" ||
			!s.Failed || s.Reason != "no" || s.Took != time.Second || !strings.Contains(s.Attributes["n"], "12") {
			t.Errorf("%+v", s)
		}
		if !maps.Equal(s.Resource, want) {
			t.Errorf("resource %v", s.Resource)
		}
	}
	if names["op"] != 2 || names["binary"] != 2 {
		t.Errorf("spans %v", names)
	}
	bodies := ""
	malformed := ""
	for _, record := range r.Records() {
		bodies += record.Message + ";"
		if record.Severity == "WARN" {
			malformed = record.Attributes["reason"] + " " + record.Attributes["requests"]
		}
	}
	if !strings.Contains(bodies, "hello;") || !strings.Contains(bodies, "json;") || malformed != "malformed int_value:5" {
		t.Errorf("logs %s, %s", bodies, malformed)
	}
}

// One secret in every place that holds a text.
func TestNoPlaceLetsASecretThrough(t *testing.T) {
	r := receiver.New(t, nil)
	f := newRelay(t)
	l := f.register(`{"service":"password=` + planted + `","program":"bad/` + planted + `","agentId":"a b","workId":"gl` + "pat-" + `0123456789"}`)
	said := "password: " + planted
	attributes := func() []*common.KeyValue {
		return []*common.KeyValue{
			textAttribute("text", said), textAttribute("db.password", planted), {Key: "x-api-key", Value: number(4711424242)},
			textAttribute(said, "x"), textAttribute("bearer.token", receiver.Token), textAttribute("own", receiver.Token),
			{Key: "list", Value: &common.AnyValue{Value: &common.AnyValue_ArrayValue{ArrayValue: &common.ArrayValue{Values: []*common.AnyValue{
				text(said), {Value: &common.AnyValue_KvlistValue{KvlistValue: &common.KeyValueList{Values: []*common.KeyValue{
					textAttribute("secret", planted), textAttribute("deep", said)}}}}}}}}},
			{Key: "bytes", Value: &common.AnyValue{Value: &common.AnyValue_BytesValue{BytesValue: []byte(planted)}}},
			textAttribute("process.command_line", planted), textAttribute("Process.Command_Args", planted), textAttribute("host.id", planted),
			textAttribute("exception.message", said), textAttribute("exception.stacktrace", "at x\n"+said+"\nat y"),
			{Key: "cookies", Value: &common.AnyValue{Value: &common.AnyValue_ArrayValue{ArrayValue: &common.ArrayValue{Values: []*common.AnyValue{text(planted)}}}}},
		}
	}
	of := func() *resource.Resource {
		return &resource.Resource{Attributes: attributes(), EntityRefs: []*common.EntityRef{{Type: planted}}}
	}
	scope := func() *common.InstrumentationScope {
		return &common.InstrumentationScope{Name: said, Version: said, Attributes: attributes()}
	}
	span := &tracepb.Span{
		TraceId: []byte(planted), SpanId: []byte(planted), TraceState: "token=" + planted, Name: said, Attributes: attributes(),
		Status: &tracepb.Status{Code: 2, Message: said},
		Events: []*tracepb.Span_Event{{Name: said, Attributes: attributes()}},
		Links:  []*tracepb.Span_Link{{TraceId: []byte(planted), TraceState: "token=" + planted, Attributes: attributes()}},
	}
	// A field that OTLP may get later.
	span.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), planted))
	record := func(body *common.AnyValue) *logpb.LogRecord {
		return &logpb.LogRecord{Body: body, SeverityText: said, EventName: said, Attributes: attributes()}
	}
	if got := f.message(l.Address, traces, &coltrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: of(), SchemaUrl: planted, ScopeSpans: []*tracepb.ScopeSpans{{Scope: scope(), SchemaUrl: planted, Spans: []*tracepb.Span{span}}}}}}); got != 200 {
		t.Error(got)
	}
	if got := f.message(l.Address, logsTo, &collog.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
		Resource: of(), SchemaUrl: planted, ScopeLogs: []*logpb.ScopeLogs{{Scope: scope(), SchemaUrl: planted, LogRecords: []*logpb.LogRecord{
			record(text(said)), record(&common.AnyValue{Value: &common.AnyValue_BytesValue{BytesValue: []byte(planted)}}),
			record(&common.AnyValue{Value: &common.AnyValue_KvlistValue{KvlistValue: &common.KeyValueList{Values: attributes()}}})}}}}}}); got != 200 {
		t.Error(got)
	}
	f.Close()
	r.Without(planted, receiver.Token, "4711424242", "gl"+"pat-0123456789")
	got := r.Spans()
	if len(got) != 1 || got[0].Attributes["db.password"] != "***" || got[0].Attributes["text"] != "password: ***" || got[0].Extras != 2 ||
		!strings.HasPrefix(got[0].Attributes["exception.stacktrace"], "at x\n") || !strings.HasSuffix(got[0].Attributes["exception.stacktrace"], "\nat y") {
		t.Errorf("%+v", got)
	}
}

func TestARecordIsCut(t *testing.T) {
	c := cleaner{}
	long := strings.Repeat("some text ", 10<<10)
	var attributes []*common.KeyValue
	for i := range 40 {
		attributes = append(attributes, textAttribute("k"+strconv.Itoa(i), "v"))
	}
	span := &tracepb.Span{Name: long, Attributes: attributes}
	for range 10 {
		span.Events = append(span.Events, &tracepb.Span_Event{Name: "exception", Attributes: []*common.KeyValue{textAttribute(stackAttribute, long)}})
		span.Links = append(span.Links, &tracepb.Span_Link{})
	}
	got := c.span(span, false)
	if len(got.Name) > maxName || len(got.Attributes) != maxAttributes || got.DroppedAttributesCount != 8 || proto.Size(got) > maxRecord+200 {
		t.Errorf("%d, %d, %d, %d", len(got.Name), len(got.Attributes), got.DroppedAttributesCount, proto.Size(got))
	}
	if stack := got.Events[0].Attributes[0].Value.GetStringValue(); len(stack) > maxStack || len(stack) < maxStack-100 {
		t.Errorf("a stack of %d", len(stack))
	}
	if n := len(got.Events) + int(got.DroppedEventsCount); n != 10 || len(got.Events) > maxEvents {
		t.Errorf("%d events", n)
	}
	if n := len(got.Links) + int(got.DroppedLinksCount); n != 10 {
		t.Errorf("%d links", n)
	}
	var wide []*common.KeyValue
	for i := range 40 {
		wide = append(wide, textAttribute("k"+strconv.Itoa(i), long))
	}
	body := &common.AnyValue{Value: &common.AnyValue_KvlistValue{KvlistValue: &common.KeyValueList{Values: wide}}}
	for _, b := range []*common.AnyValue{text(long), body} {
		if got := c.log(&logpb.LogRecord{Body: b, Attributes: wide}, false); proto.Size(got) > maxRecord+200 || len(got.Body.GetStringValue()) > maxLogBody {
			t.Errorf("a log of %d", proto.Size(got))
		}
	}
	deep := text("x")
	for range 40 {
		deep = &common.AnyValue{Value: &common.AnyValue_ArrayValue{ArrayValue: &common.ArrayValue{Values: []*common.AnyValue{deep}}}}
	}
	if got := c.value(deep, maxText, 0); strings.Contains(got.String(), "x") && strings.Count(got.String(), "array_value") > maxNesting+1 {
		t.Error("a value is nested too deep")
	}
}

func TestTheCountIsRight(t *testing.T) {
	wrap := func(n protowire.Number, b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), b)
	}
	empty := wrap(1, wrap(2, bytes.Repeat([]byte{0x12, 0}, 5000)))
	if n, parts, err := count(empty, spans, false); n != 5000 || parts != 5002 || err != nil {
		t.Error(n, parts, err)
	}
	if n, _, err := count([]byte(jsonSpans), spans, true); n != 1 || err != nil {
		t.Error(n, err)
	}
	raw, _ := proto.Marshal(logsOf(manyLogs(7)...))
	if n, _, err := count(raw, logs, false); n != 7 || err != nil {
		t.Error(n, err)
	}
	deep := []byte{}
	for range 200 {
		deep = wrap(5, wrap(1, deep))
	}
	if _, _, err := count(wrap(1, wrap(2, wrap(2, wrap(9, wrap(2, deep))))), spans, false); err == nil {
		t.Error("nested too deep, and taken")
	}
	if _, _, err := count([]byte(strings.Repeat("[", 5000)), spans, true); err == nil {
		t.Error("nested too deep, and taken")
	}
}

func manyLogs(n int) []*logpb.LogRecord {
	out := make([]*logpb.LogRecord, n)
	for i := range out {
		out[i] = &logpb.LogRecord{Body: text("x")}
	}
	return out
}

func TestRegistration(t *testing.T) {
	receiver.New(t, nil)
	f := newRelay(t)
	f.SetWorkspace("ws-7")
	first := f.register(`{"service":"x"}`)
	if first.Workspace != "ws-7" {
		t.Error(first.Workspace)
	}
	for name, change := range map[string]func(*http.Request){
		"a page":       func(r *http.Request) { r.Header.Set("Origin", "http://evil.test") },
		"another type": func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		change(req)
		if f.Register(w, req); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"service":"`+strings.Repeat("x", 5000)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if f.Register(w, req); w.Code != http.StatusBadRequest {
		t.Error(w.Code)
	}
	second := f.register(`{}`)
	for range maxLaunches - 2 {
		f.register(`{}`)
	}
	f.post(first.Address+"/v1/metrics", "application/json", nil) // now second is the one unused longest
	f.register(`{}`)
	if a, b := f.post(first.Address+"/v1/metrics", "application/json", nil), f.post(second.Address+"/v1/metrics", "application/json", nil); a != 200 || b != 404 {
		t.Errorf("the used launch: %d, the unused: %d", a, b)
	}
}

// drops adds up what the drop records in r say.
func drops(t *testing.T, r *receiver.Receiver) (records int, reasons map[string]int) {
	t.Helper()
	reasons = map[string]int{}
	for _, record := range r.Records() {
		if record.Message != "records of a program were dropped" {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(record.Attributes["records"], "int_value:"))
		if err != nil || record.Severity != "WARN" || record.Resource["qits.workspace.program"] != "true" || record.Resource["qits.workspace.id"] != "ws-7" {
			t.Errorf("%+v %v", record, err)
		}
		records += n
		reasons[record.Attributes["reason"]] += n
	}
	return records, reasons
}

// peak answers what the heap grows by while do runs, at most.
func peak(do func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(20))
	runtime.GC()
	var before, now runtime.MemStats
	runtime.ReadMemStats(&before)
	stop, highest := make(chan struct{}), make(chan uint64)
	go func() {
		var most uint64
		for {
			runtime.ReadMemStats(&now)
			most = max(most, now.HeapAlloc)
			select {
			case <-stop:
				highest <- most
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	do()
	close(stop)
	return max(before.HeapAlloc, <-highest) - before.HeapAlloc
}

func TestAFloodIsCut(t *testing.T) {
	r := receiver.New(t, nil)
	own := bytes.Buffer{}
	handler, _, stop := telemetry.Start(telemetry.Config{Domain: receiver.Domain, Token: func() string { return receiver.Token }, Stdout: daemonlog.New(&own, nil)})
	daemon := slog.New(handler)
	f := newRelay(t)
	f.sendEvery = 20 * time.Millisecond
	l := f.register(`{"service":"flood"}`)
	body, _ := proto.Marshal(spansOf(many(500)...))
	const requests, workers = 400, 4 // 200,000 spans
	begin := time.Now()
	grown := peak(func() {
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range requests / workers {
					if got := f.postAtOnce(l.Address+traces, body); got != 200 {
						t.Errorf("answered %d", got)
					}
				}
			})
		}
		daemon.Info("the daemon goes on")
		wg.Wait()
	})
	took := time.Since(begin)
	f.Close()
	stop()
	arrived := len(r.Spans())
	missing, reasons := drops(t, r)
	if arrived > 600 || arrived == 0 || arrived+missing != requests*500 {
		t.Errorf("%d arrived, %d are said to be missing: %v", arrived, missing, reasons)
	}
	if grown > 64<<20 || took > 20*time.Second {
		t.Errorf("%d MiB more, %s", grown>>20, took)
	}
	t.Logf("%d arrived, %v missing, %d MiB more, %s", arrived, reasons, grown>>20, took)
	found := false
	for _, record := range r.Records() {
		found = found || record.Message == "the daemon goes on"
	}
	if !found || own.Len() != 0 {
		t.Errorf("the daemon's own export: %v %s", found, own.String())
	}
}

// postAtOnce is post for many goroutines.
func (f *fixture) postAtOnce(address string, body []byte) int {
	res, err := plain.Post(address, "application/x-protobuf", bytes.NewReader(body))
	if err != nil {
		f.t.Error(err)
		return 0
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

func TestBodiesThatGrow(t *testing.T) {
	receiver.New(t, nil)
	f := newRelay(t)
	l := f.register(`{}`)
	wrap := func(n protowire.Number, b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), b)
	}
	const half = 1<<19 - 16
	fill := func(tag byte) []byte { return bytes.Repeat([]byte{tag, 0}, half) }
	list := func(item string) []byte { return []byte(strings.Repeat(item+",", (maxBody-200)/(len(item)+1)) + item) }
	for name, c := range map[string]struct {
		body        []byte
		contentType string
		want        int
	}{
		"empty spans":            {wrap(1, wrap(2, fill(0x12))), "", 413},
		"empty resources":        {fill(0x0a), "", 413},
		"empty attributes":       {wrap(1, wrap(2, wrap(2, fill(0x4a)))), "", 413},
		"empty links":            {wrap(1, wrap(2, wrap(2, fill(0x6a)))), "", 413},
		"empty values":           {wrap(1, wrap(2, wrap(2, wrap(9, wrap(2, wrap(5, fill(0x0a))))))), "", 413},
		"empty spans in JSON":    {fmt.Appendf(nil, `{"resourceSpans":[{"scopeSpans":[{"spans":[%s]}]}]}`, list("{}")), "application/json", 413},
		"a bomb":                 {bomb(), "", 413},
		"too large":              {make([]byte, maxBody+1), "", 413},
		"much too large":         {make([]byte, 5*maxBody), "", 413},
		"as large as it may be":  {wrap(1, wrap(99, make([]byte, maxBody-20))), "", 200},
		"one span full of texts": {wrap(1, wrap(2, wrap(2, bytes.Repeat(wrap(9, wrap(1, []byte("token: x y"))), 60000)))), "", 200},
	} {
		if c.contentType == "" {
			c.contentType = "application/x-protobuf"
		}
		if name == "a bomb" && len(c.body) > maxBody/2 {
			t.Fatalf("the bomb has %d bytes", len(c.body))
		}
		begin := time.Now()
		grown := peak(func() {
			if got := f.post(l.Address+traces, c.contentType, c.body); got != c.want {
				t.Errorf("%s: %d", name, got)
			}
		})
		t.Logf("%-24s %3d MiB more, %s", name, grown>>20, time.Since(begin).Round(time.Millisecond))
		if grown > 64<<20 || time.Since(begin) > 5*time.Second {
			t.Errorf("%s: %d MiB more, %s", name, grown>>20, time.Since(begin))
		}
	}
}

func TestTheMinuteEnds(t *testing.T) {
	r := receiver.New(t, nil)
	f := newRelay(t)
	now := time.Now()
	var mu sync.Mutex
	f.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	l := f.register(`{}`)
	for range 3 {
		f.message(l.Address, traces, spansOf(many(500)...))
	}
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	f.message(l.Address, traces, spansOf(many(500)...))
	f.Close()
	if n := len(r.Spans()); n != 1100 {
		t.Errorf("%d arrived", n)
	}
	if n, _ := drops(t, r); n != 900 {
		t.Errorf("%d missing", n)
	}
}

func TestWhatIsKeptInAMinuteIsBounded(t *testing.T) {
	r := receiver.New(t, nil)
	f := newRelay(t)
	l := f.register(`{}`)
	var attributes []*common.KeyValue
	for i := range 20 {
		attributes = append(attributes, textAttribute("k"+strconv.Itoa(i), strings.Repeat("some text ", 100)))
	}
	for range 10 {
		var list []*logpb.LogRecord
		for range 40 {
			list = append(list, &logpb.LogRecord{Body: text("x"), Attributes: attributes})
		}
		f.message(l.Address, logsTo, logsOf(list...))
	}
	f.Close()
	missing, _ := drops(t, r)
	if size := len(r.Raw()); size > 1<<20+4096 || size < 1<<19 || len(r.Records())-1+missing != 400 {
		t.Errorf("%d bytes left, %d records arrived, %d missing", size, len(r.Records()), missing)
	}
}

func TestTheReceiverIsAway(t *testing.T) {
	var mu sync.Mutex
	status := http.StatusServiceUnavailable
	r := receiver.New(t, func(w http.ResponseWriter, _ *http.Request) { mu.Lock(); defer mu.Unlock(); w.WriteHeader(status) })
	f := newRelay(t)
	now := time.Now()
	f.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	forward := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); now = now.Add(d) }
	l := f.register(`{}`)
	wait := func(what string, done func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s did not happen", what)
			}
		}
	}
	kick := func() { f.full <- struct{}{} }

	f.message(l.Address, traces, spansOf(many(10)...))
	kick()
	wait("a request", func() bool { return r.Requests() == 1 })
	wait("the wait", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return !f.queue.after.IsZero() })
	kick()
	big := text(strings.Repeat("some text ", 390))
	for minute := range 4 {
		var list []*logpb.LogRecord
		for range 240 {
			list = append(list, &logpb.LogRecord{Body: big})
		}
		if got := f.message(l.Address, logsTo, logsOf(list...)); got != 200 {
			t.Errorf("minute %d: %d", minute, got)
		}
		forward(time.Minute)
	}
	f.mu.Lock()
	size, count := f.queue.size[spans]+f.queue.size[logs], len(f.queue.drops)
	f.mu.Unlock()
	if size > maxQueued || size < maxQueued/2 || count == 0 {
		t.Errorf("%d bytes wait, %d reasons", size, count)
	}

	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	forward(time.Hour)
	kick()
	wait("the rest", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.queue.size[spans]+f.queue.size[logs] == 0 })

	mu.Lock()
	status = http.StatusForbidden
	mu.Unlock()
	before := r.Requests()
	f.message(l.Address, traces, spansOf(many(10)...))
	kick()
	wait("the refusal", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.queue.drops) == 1 })
	f.message(l.Address, traces, spansOf(many(10)...))
	forward(9 * time.Minute)
	kick()
	time.Sleep(20 * time.Millisecond)
	if r.Requests() != before+1 {
		t.Errorf("%d requests while it is refused", r.Requests()-before)
	}
	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	forward(2 * time.Minute)
	f.Close()
	if _, reasons := drops(t, r); reasons[reasonRefused] != 10 || reasons[reasonQueue] == 0 {
		t.Errorf("reasons %v", reasons)
	}
	if lines := strings.Count(f.stdout.String(), "\n"); lines < 2 || lines > 6 || strings.Contains(f.stdout.String(), receiver.Token) {
		t.Errorf("the log: %s", f.stdout)
	}
}

func TestAHangingReceiverHoldsNobodyUp(t *testing.T) {
	receiver.Dial(t, func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() })
	f := newRelay(t)
	f.sendEvery = time.Millisecond
	l := f.register(`{}`)
	for range 3 {
		begin := time.Now()
		if got := f.message(l.Address, traces, spansOf(many(10)...)); got != 200 || time.Since(begin) > time.Second {
			t.Errorf("%d after %s", got, time.Since(begin))
		}
	}
	begin := time.Now()
	f.Close()
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("the end took %s", took)
	}
}

// The token goes to no other place than qits-observability.
func TestARedirectGetsNothing(t *testing.T) {
	r := receiver.New(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://observability.qits."+receiver.Domain+"/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	f := newRelay(t)
	l := f.register(`{}`)
	f.message(l.Address, traces, spansOf(many(1)...))
	f.Close()
	if n := r.Requests(); n != 1 {
		t.Errorf("%d requests", n)
	}
}

func TestSlowAndManyRequests(t *testing.T) {
	r := receiver.New(t, nil)
	f := newRelay(t)
	l := f.register(`{}`)
	f.decoding <- struct{}{}
	f.decoding <- struct{}{}
	begin := time.Now()
	if got := f.message(l.Address, traces, spansOf(many(1)...)); got != 200 || time.Since(begin) > 3*time.Second {
		t.Errorf("%d after %s", got, time.Since(begin))
	}
	<-f.decoding
	<-f.decoding
	var conns []net.Conn
	for range maxConnections + 20 {
		conn, err := net.Dial("tcp", f.address)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	_ = conns[len(conns)-1].SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conns[len(conns)-1].Read(make([]byte, 1)); err != io.EOF && !strings.Contains(fmt.Sprint(err), "reset") {
		t.Errorf("one connection too many: %v", err)
	}
	for _, conn := range conns {
		conn.Close()
	}
	for end := time.Now().Add(5 * time.Second); f.connections.Load() > 5 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	if got := f.message(l.Address, traces, spansOf(many(1)...)); got != 200 {
		t.Error(got)
	}
	f.Close()
	if n := len(r.Spans()); n != 1 {
		t.Errorf("%d spans", n)
	}
}

func TestEveryGoroutineEnds(t *testing.T) {
	receiver.New(t, nil)
	before := runtime.NumGoroutine()
	for range 2 {
		f := newRelay(t)
		l := f.register(`{}`)
		f.message(l.Address, traces, spansOf(many(5)...))
		conn, err := net.Dial("tcp", f.address) // a program that connects and says nothing
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		f.Close()
	}
	plain.CloseIdleConnections()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	if now := runtime.NumGoroutine(); now > before {
		t.Errorf("%d goroutines, %d before", now, before)
	}
}
