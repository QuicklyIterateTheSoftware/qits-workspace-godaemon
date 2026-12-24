package telemetry

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// Operation is the name of a span.
type Operation string

// The operations that make a span: few and coarse ones, none that runs by a clock.
const (
	Provision           Operation = "provision"
	ProvisionClone      Operation = "provision.clone"
	ProvisionSubmodules Operation = "provision.submodules"
	AgentStart          Operation = "agent.start"
	AgentLaunch         Operation = "agent.launch"
	Push                Operation = "push"
	SessionRestore      Operation = "session.restore"
	ControlConnect      Operation = "control.connect"
)

var operations = []Operation{Provision, ProvisionClone, ProvisionSubmodules, AgentStart, AgentLaunch,
	Push, SessionRestore, ControlConnect}

// spanKeys are the attributes of spans, a part of daemonlog.ExportedKeys. "reason" is none: it is the status.
var spanKeys = []string{"agentId", "attempt", "branch", "bytes", "commandId", "count", "exitCode", "failed",
	"failures", "harness", "mode", "repository", "result", "sessionId", "status"}

// spanReasons are the texts a failed span's status can have.
var spanReasons = []daemonlog.Reason{daemonlog.ConnectionFailed, daemonlog.GitFailed, daemonlog.InputNotTaken,
	daemonlog.InvalidInput, daemonlog.LaunchFailed, daemonlog.NotConfigured, daemonlog.NotSignedIn,
	daemonlog.Panicked, daemonlog.PushNoAnswer, daemonlog.PushRefused, daemonlog.PushTransient,
	daemonlog.RestoreIncomplete, daemonlog.Timeout}

const (
	// perMinute is the most spans of one operation in a minute; the others are not made.
	perMinute = 30
	// notListed is the status of a span that failed for a reason not in spanReasons.
	notListed = "not_listed"
	cancelled = "cancelled"
)

// Spans makes the daemon's spans. It is the only way to the exporter: nobody else holds the tracer, the
// context of a span carries its ids only, and OpenTelemetry's global provider makes no spans. So what is
// not on the lists above cannot leave, and a library's span cannot either. A nil Spans makes none.
type Spans struct {
	tracer trace.Tracer
	redact func(string) string

	mu     sync.Mutex
	minute time.Time
	made   map[Operation]int
}

// seal keeps OpenTelemetry's globals without effect. The first provider ever set also becomes that of
// every tracer a library took before, so this runs before the exporting one is set, and again after.
func seal() {
	otel.SetTracerProvider(noop.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
}

// Start begins the span of op, below the span that ctx has from here, with attributes as key and value
// pairs. The context answered is for log calls and for further spans. End must be deferred.
func (s *Spans) Start(ctx context.Context, op Operation, attributes ...any) (context.Context, *Span) {
	return s.StartAt(ctx, time.Time{}, op, attributes...)
}

// StartAt is Start for an operation that began at an earlier time.
func (s *Spans) StartAt(ctx context.Context, at time.Time, op Operation, attributes ...any) (context.Context, *Span) {
	if s == nil || !slices.Contains(operations, op) || !s.admit(op) {
		return ctx, nil
	}
	parent, _ := ctx.Value(parentKey{}).(trace.SpanContext)
	_, inner := s.tracer.Start(trace.ContextWithSpanContext(context.Background(), parent), string(op), trace.WithTimestamp(at))
	span := &Span{inner: inner, redact: s.redact}
	span.Set(attributes...)
	ctx = context.WithValue(ctx, parentKey{}, inner.SpanContext())
	return trace.ContextWithSpanContext(ctx, inner.SpanContext()), span
}

type parentKey struct{}

func (s *Spans) admit(op Operation) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := time.Now(); s.made == nil || now.Sub(s.minute) >= time.Minute {
		s.minute, s.made = now, map[Operation]int{}
	}
	s.made[op]++
	return s.made[op] <= perMinute
}

// Span is one operation. It has succeeded, failed or been cancelled when one of these is said before End.
// All methods of a nil Span do nothing.
type Span struct {
	inner  trace.Span
	redact func(string) string
	said   atomic.Bool
	ended  atomic.Bool
}

// Set adds attributes, as key and value pairs. A key that is not in spanKeys is left out, and so is a
// value that is neither a text, a number nor a boolean: an error could say anything.
func (s *Span) Set(attributes ...any) {
	if s == nil {
		return
	}
	var pairs slog.Record
	pairs.Add(attributes...)
	pairs.Attrs(func(a slog.Attr) bool {
		if !slices.Contains(spanKeys, a.Key) {
			return true
		}
		switch a.Value.Kind() {
		case slog.KindString:
			s.inner.SetAttributes(attribute.String(a.Key, cut(s.redact(a.Value.String()))))
		case slog.KindInt64:
			s.inner.SetAttributes(attribute.Int64(a.Key, a.Value.Int64()))
		case slog.KindBool:
			s.inner.SetAttributes(attribute.Bool(a.Key, a.Value.Bool()))
		}
		return true
	})
}

// Succeed says that the operation did what it was to do.
func (s *Span) Succeed() {
	if s != nil {
		s.said.Store(true)
	}
}

// Cancel says that the daemon's own stop ended the operation, which is no failure.
func (s *Span) Cancel() {
	s.Set("result", cancelled)
	s.Succeed()
}

// Fail says why the operation failed.
func (s *Span) Fail(reason daemonlog.Reason) {
	if s == nil {
		return
	}
	if !slices.Contains(spanReasons, reason) {
		reason = notListed
	}
	s.said.Store(true)
	s.inner.SetStatus(codes.Error, string(reason))
}

// End ends the span, once. If nothing was said of it, a panic came first.
func (s *Span) End() {
	if s == nil || !s.ended.CompareAndSwap(false, true) {
		return
	}
	if !s.said.Load() {
		s.Fail(daemonlog.Panicked)
	}
	// Deferred itself, the inner End would add an event with the panic's value.
	s.inner.End()
}
