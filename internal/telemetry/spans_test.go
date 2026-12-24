package telemetry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

const planted = "planted-text"

// early is what a library holds that takes its tracer before the daemon starts the export.
var (
	early           = otel.Tracer("early library")
	earlyPropagator = otel.GetTextMapPropagator()
)

func startSpans(t *testing.T) (*Spans, *receiver.Receiver, func()) {
	t.Helper()
	r := receiver.New(t, nil)
	_, spans, stop := Start(Config{Domain: receiver.Domain, Token: fixed, Stdout: daemonlog.New(&syncBuffer{}, nil)})
	if spans == nil {
		t.Fatal("no spans")
	}
	return spans, r, stop
}

func TestOnlyListedThingsLeaveWithASpan(t *testing.T) {
	spans, r, stop := startSpans(t)
	secrets := []string{planted, "hunter2", receiver.Token, "gh" + "p_fakefakefake0123456789"}

	ctx, span := spans.Start(context.Background(), Push, "branch", "ticket/"+secrets[3], "repository", receiver.Token,
		"agentId", "https://user:hunter2@host/x", "err", errors.New(planted), planted, 1, "reason", planted)
	for _, key := range daemonlog.LocalKeys {
		span.Set(key, planted)
	}
	span.Set("failures", errors.New(planted), "sessionId", []string{planted}, "mode", struct{ A string }{planted}, "count", 3, "odd "+planted)
	// Whatever is done to the span that the context has does nothing.
	loose := trace.SpanFromContext(ctx)
	loose.SetName(planted)
	loose.SetAttributes(attribute.String("branch", planted))
	loose.RecordError(errors.New(planted))
	loose.AddEvent(planted)
	loose.AddLink(trace.Link{SpanContext: loose.SpanContext(), Attributes: []attribute.KeyValue{attribute.String("a", planted)}})
	loose.SetStatus(codes.Error, planted)
	for name, tracer := range map[string]trace.Tracer{"early": early, "late": otel.Tracer("late library"),
		"of the span": loose.TracerProvider().Tracer("a library")} {
		_, library := tracer.Start(ctx, string(Push), trace.WithAttributes(attribute.String("branch", planted)))
		if library.IsRecording() {
			t.Errorf("the span of a library records: %s", name)
		}
		library.End()
	}
	span.Fail(daemonlog.Reason(planted))
	span.End()

	if _, none := spans.Start(ctx, Operation(planted)); none != nil {
		t.Error("a span with another name")
	}
	long := strings.Repeat("ä", maxValue-5)
	_, span = spans.Start(context.Background(), Push, "branch", long+receiver.Token)
	span.Succeed()
	span.End()
	stop()

	for _, secret := range append(secrets, receiver.Token[:5]) {
		if strings.Contains(r.Raw(), secret) {
			t.Errorf("%q was exported: %q", secret, r.Raw())
		}
	}
	got := r.Spans()
	if len(got) != 2 {
		t.Fatalf("%d spans: %v", len(got), got)
	}
	if want := map[string]string{"branch": "ticket/***", "repository": got[0].Attributes["repository"],
		"agentId": "https://***@host/x", "count": "int_value:3"}; !maps.Equal(got[0].Attributes, want) {
		t.Errorf("attributes %v, want %v", got[0].Attributes, want)
	}
	if got[0].Name != "push" || !got[0].Failed || got[0].Reason != notListed || got[0].Extras != 0 || got[0].Resource["service.name"] != serviceName {
		t.Errorf("%+v", got[0])
	}
	if n := len([]rune(got[1].Attributes["branch"])); n > maxValue || !strings.HasPrefix(got[1].Attributes["branch"], long) || got[1].Failed {
		t.Errorf("%d characters: %+v", n, got[1])
	}
}

func TestASpanEndsOnce(t *testing.T) {
	spans, r, stop := startSpans(t)
	reached := func(value any) (got any) {
		defer func() { got = recover() }()
		_, span := spans.Start(context.Background(), ControlConnect)
		defer span.End()
		if value != nil {
			panic(value)
		}
		return // early, with nothing said
	}
	if got := reached(planted); got != planted {
		t.Errorf("the panic became %v", got)
	}
	reached(nil)
	_, span := spans.Start(context.Background(), ControlConnect)
	span.Cancel()
	span.End()
	span.Fail(daemonlog.Timeout)
	span.End()
	stop()
	got := r.Spans()
	if len(got) != 3 || strings.Contains(r.Raw(), planted) {
		t.Fatalf("%d spans: %v", len(got), got)
	}
	for i, want := range []string{"panic", "panic", ""} {
		if got[i].Reason != want || got[i].Failed != (want != "") || got[i].Extras != 0 {
			t.Errorf("%d: %+v", i, got[i])
		}
	}
	if got[2].Attributes["result"] != cancelled {
		t.Errorf("%+v", got[2])
	}
}

func TestParentsAndTheLogOfASpan(t *testing.T) {
	r := receiver.New(t, nil)
	out := &syncBuffer{}
	export, spans, stop := Start(Config{Domain: receiver.Domain, Token: fixed, Stdout: daemonlog.New(out, nil)})
	logger := daemonlog.New(out, nil, export)

	foreign := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled}))
	ctx, parent := spans.Start(foreign, Provision)
	inner, child := spans.StartAt(ctx, time.Now().Add(-time.Minute), ProvisionClone)
	logger.InfoContext(inner, "inside")
	logger.Info("outside")
	for _, propagator := range []propagation.TextMapPropagator{earlyPropagator, otel.GetTextMapPropagator()} {
		header := http.Header{}
		propagator.Inject(inner, propagation.HeaderCarrier(header))
		if len(header) != 0 {
			t.Errorf("a request would carry %v", header)
		}
	}
	child.Succeed()
	child.End()
	parent.Succeed()
	parent.End()
	stop()

	got, records := r.Spans(), r.Records()
	if len(got) != 2 || len(records) != 2 {
		t.Fatal(got, records)
	}
	clone, whole := got[0], got[1]
	if whole.ParentID != "" || strings.HasPrefix(whole.TraceID, "01000000") || clone.ParentID != whole.SpanID || clone.TraceID != whole.TraceID {
		t.Errorf("clone %+v, whole %+v", clone, whole)
	}
	if clone.Took < time.Minute || whole.Took > time.Minute {
		t.Errorf("clone took %s, the whole %s", clone.Took, whole.Took)
	}
	if records[0].TraceID != clone.TraceID || records[0].SpanID != clone.SpanID || records[1].TraceID != "" {
		t.Errorf("records %+v", records)
	}
	if strings.Contains(out.String(), clone.TraceID) {
		t.Error("the log on stdout changed")
	}
}

func TestAnOperationMakesFewSpansAMinute(t *testing.T) {
	spans, r, stop := startSpans(t)
	for range 1000 {
		_, span := spans.Start(context.Background(), ControlConnect)
		span.Succeed()
		span.End()
	}
	_, span := spans.Start(context.Background(), Push)
	span.Succeed()
	span.End()
	stop()
	if got := r.Spans(); len(got) != perMinute+1 || got[perMinute].Name != "push" {
		t.Errorf("%d spans", len(got))
	}
}

func TestWithoutTheExportThereAreNoSpans(t *testing.T) {
	var spans *Spans
	before := context.Background()
	ctx, span := spans.Start(before, Push, "branch", "b")
	span.Set("branch", "b")
	span.Fail(daemonlog.Timeout)
	span.Cancel()
	span.End()
	if ctx != before || span != nil {
		t.Error("something was made")
	}
}

func TestTheListsOfSpans(t *testing.T) {
	for _, key := range spanKeys {
		if key == "reason" || !slices.Contains(daemonlog.ExportedKeys, key) {
			t.Errorf("the key %q", key)
		}
	}
	if text := fmt.Sprint(operations, spanReasons); strings.ContainsAny(text, "/:@") {
		t.Error(text)
	}
}
