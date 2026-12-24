package programs

import (
	"slices"
	"strings"

	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

const (
	programAttribute = "qits.workspace.program"
	launchAttribute  = "qits.program.launch"
	commandAttribute = "qits.program.command"
	serviceAttribute = "service.name"
	stackAttribute   = "exception.stacktrace"

	// The most bytes of one text.
	maxLogBody = 4 << 10
	maxStack   = 8 << 10
	maxText    = 1 << 10
	maxName    = 200

	// The most of one record.
	maxAttributes = 32
	maxEvents     = 8
	maxLinks      = 8
	maxRecord     = 32 << 10
	// roomForAttributes leaves the other half of a record to its events: an exception is one.
	roomForAttributes = maxRecord / 2
	maxNesting        = 8

	// chunkSize is about what goes into the queue in one piece.
	chunkSize = 64 << 10
)

// leftOut are attributes that say more of the machine or the call than a reader needs.
var leftOut = []string{"process.command", "process.command_args", "process.command_line", "process.executable.path", "process.owner"}

// cleaner builds new messages of what may leave. What it does not name, such as a field that OTLP gets
// later, stays behind.
type cleaner struct{ redact *redact.Redactor }

// keep cleans up to allowed records and puts them into the queue. It answers how many it took.
func (r *Relay) keep(l *launch, kind signal, isJSON bool, groups []group, allowed int) (taken int) {
	c := cleaner{r.redact}
	var of, cleaned *resource.Resource
	for _, g := range groups {
		if len(g.spans)+len(g.logs) == 0 {
			continue
		}
		if cleaned == nil || of != g.resource {
			of, cleaned = g.resource, c.resource(g.resource, l)
		}
		out := group{resource: cleaned, scope: c.scope(g.scope)}
		size := 0
		flush := func() bool {
			n := len(out.spans) + len(out.logs)
			if n == 0 {
				return true
			}
			ok := r.add(l, kind, n, pack(out))
			out.spans, out.logs, size = nil, nil, 0
			if ok {
				taken += n
			}
			return ok
		}
		for i := range len(g.spans) + len(g.logs) {
			if allowed == 0 {
				flush()
				return taken
			}
			allowed--
			if kind == spans {
				span := c.span(g.spans[i], isJSON)
				out.spans = append(out.spans, span)
				size += proto.Size(span)
			} else {
				record := c.log(g.logs[i], isJSON)
				out.logs = append(out.logs, record)
				size += proto.Size(record)
			}
			if size >= chunkSize && !flush() {
				return taken
			}
		}
		if !flush() {
			return taken
		}
	}
	return taken
}

// pack is g as a request, or nil if it cannot be written. Requests of one kind put behind each other are one request again.
func pack(g group) []byte {
	var message proto.Message
	if g.spans != nil {
		message = &coltrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: g.resource, ScopeSpans: []*tracepb.ScopeSpans{{Scope: g.scope, Spans: g.spans}}}}}
	} else {
		message = &collog.ExportLogsServiceRequest{ResourceLogs: []*logpb.ResourceLogs{{
			Resource: g.resource, ScopeLogs: []*logpb.ScopeLogs{{Scope: g.scope, LogRecords: g.logs}}}}}
	}
	data, err := proto.Marshal(message)
	if err != nil {
		return nil
	}
	return data
}

func (c cleaner) resource(in *resource.Resource, l *launch) *resource.Resource {
	attributes, dropped := c.attributes(in.GetAttributes(), roomForAttributes)
	attributes = slices.DeleteFunc(attributes, func(a *common.KeyValue) bool {
		// An SDK that was told no name says "unknown_service" or "unknown_service:<program>".
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.Key)), "qits.") ||
			l.service != "" && a.Key == serviceAttribute && strings.HasPrefix(a.Value.GetStringValue(), "unknown_service")
	})
	if l.service != "" && !slices.ContainsFunc(attributes, func(a *common.KeyValue) bool { return a.Key == serviceAttribute }) {
		attributes = append(attributes, textAttribute(serviceAttribute, l.service))
	}
	return &resource.Resource{Attributes: append(attributes, l.attributes...), DroppedAttributesCount: in.GetDroppedAttributesCount() + dropped}
}

func (c cleaner) scope(in *common.InstrumentationScope) *common.InstrumentationScope {
	attributes, dropped := c.attributes(in.GetAttributes(), maxLogBody)
	return &common.InstrumentationScope{Name: c.name(in.GetName()), Version: c.name(in.GetVersion()),
		Attributes: attributes, DroppedAttributesCount: in.GetDroppedAttributesCount() + dropped}
}

func (c cleaner) span(in *tracepb.Span, isJSON bool) *tracepb.Span {
	out := &tracepb.Span{
		TraceId: identifier(in.GetTraceId(), 16, isJSON), SpanId: identifier(in.GetSpanId(), 8, isJSON),
		ParentSpanId: identifier(in.GetParentSpanId(), 8, isJSON), TraceState: c.name(in.GetTraceState()), Flags: in.GetFlags(),
		Name: c.name(in.GetName()), Kind: in.GetKind(),
		StartTimeUnixNano: in.GetStartTimeUnixNano(), EndTimeUnixNano: in.GetEndTimeUnixNano(),
		DroppedEventsCount: in.GetDroppedEventsCount(), DroppedLinksCount: in.GetDroppedLinksCount(),
	}
	if in.GetStatus() != nil {
		out.Status = &tracepb.Status{Code: in.GetStatus().GetCode(), Message: c.redact.Strict(in.GetStatus().GetMessage(), maxText)}
	}
	out.Attributes, out.DroppedAttributesCount = c.attributes(in.GetAttributes(), roomForAttributes)
	out.DroppedAttributesCount += in.GetDroppedAttributesCount()
	room := maxRecord - proto.Size(out)
	for i, event := range in.GetEvents() {
		if i == maxEvents || room <= 0 {
			out.DroppedEventsCount += uint32(len(in.GetEvents()) - i)
			break
		}
		attributes, dropped := c.attributes(event.GetAttributes(), room)
		clean := &tracepb.Span_Event{TimeUnixNano: event.GetTimeUnixNano(), Name: c.name(event.GetName()),
			Attributes: attributes, DroppedAttributesCount: event.GetDroppedAttributesCount() + dropped}
		out.Events = append(out.Events, clean)
		room -= proto.Size(clean)
	}
	for i, link := range in.GetLinks() {
		if i == maxLinks || room <= 0 {
			out.DroppedLinksCount += uint32(len(in.GetLinks()) - i)
			break
		}
		attributes, dropped := c.attributes(link.GetAttributes(), room)
		clean := &tracepb.Span_Link{TraceId: identifier(link.GetTraceId(), 16, isJSON), SpanId: identifier(link.GetSpanId(), 8, isJSON),
			TraceState: c.name(link.GetTraceState()), Flags: link.GetFlags(),
			Attributes: attributes, DroppedAttributesCount: link.GetDroppedAttributesCount() + dropped}
		out.Links = append(out.Links, clean)
		room -= proto.Size(clean)
	}
	return out
}

func (c cleaner) log(in *logpb.LogRecord, isJSON bool) *logpb.LogRecord {
	out := &logpb.LogRecord{
		TraceId: identifier(in.GetTraceId(), 16, isJSON), SpanId: identifier(in.GetSpanId(), 8, isJSON), Flags: in.GetFlags(),
		TimeUnixNano: in.GetTimeUnixNano(), ObservedTimeUnixNano: in.GetObservedTimeUnixNano(),
		SeverityNumber: in.GetSeverityNumber(), SeverityText: c.name(in.GetSeverityText()), EventName: c.name(in.GetEventName()),
	}
	if in.GetBody() != nil {
		if out.Body = c.value(in.GetBody(), maxLogBody, 0); proto.Size(out.Body) > roomForAttributes {
			out.Body = text("[...]")
		}
	}
	out.Attributes, out.DroppedAttributesCount = c.attributes(in.GetAttributes(), roomForAttributes)
	out.DroppedAttributesCount += in.GetDroppedAttributesCount()
	return out
}

func (c cleaner) name(s string) string { return c.redact.Strict(s, maxName) }

// attributes keeps what fits into room bytes, and answers how many it left out.
func (c cleaner) attributes(in []*common.KeyValue, room int) (out []*common.KeyValue, dropped uint32) {
	for i, a := range in {
		if len(out) == maxAttributes || room <= 0 {
			return out, dropped + uint32(len(in)-i)
		}
		if clean := c.attribute(a, 0); clean == nil || proto.Size(clean) > room {
			dropped++
		} else {
			out = append(out, clean)
			room -= proto.Size(clean)
		}
	}
	return out, dropped
}

// attribute is nil for one that must not leave.
func (c cleaner) attribute(in *common.KeyValue, depth int) *common.KeyValue {
	key := c.name(in.GetKey())
	low := strings.ToLower(strings.TrimSpace(key))
	if key == "" || slices.Contains(leftOut, low) || strings.HasPrefix(low, "host.") {
		return nil
	}
	if redact.SecretName(in.GetKey()) || redact.SecretName(key) {
		return textAttribute(key, "***")
	}
	limit := maxText
	if low == stackAttribute {
		limit = maxStack
	}
	value := c.value(in.GetValue(), limit, depth)
	if value == nil {
		return nil
	}
	return &common.KeyValue{Key: key, Value: value}
}

// value is nil for bytes, for what is nested too deep and for a kind that is not known.
func (c cleaner) value(in *common.AnyValue, limit, depth int) *common.AnyValue {
	if depth > maxNesting {
		return nil
	}
	switch v := in.GetValue().(type) {
	case *common.AnyValue_StringValue:
		return text(c.redact.Strict(v.StringValue, limit))
	case *common.AnyValue_BoolValue:
		return &common.AnyValue{Value: &common.AnyValue_BoolValue{BoolValue: v.BoolValue}}
	case *common.AnyValue_IntValue:
		return &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v.IntValue}}
	case *common.AnyValue_DoubleValue:
		return &common.AnyValue{Value: &common.AnyValue_DoubleValue{DoubleValue: v.DoubleValue}}
	case *common.AnyValue_ArrayValue:
		list := &common.ArrayValue{}
		for _, item := range v.ArrayValue.GetValues()[:min(maxAttributes, len(v.ArrayValue.GetValues()))] {
			if clean := c.value(item, maxText, depth+1); clean != nil {
				list.Values = append(list.Values, clean)
			}
		}
		return &common.AnyValue{Value: &common.AnyValue_ArrayValue{ArrayValue: list}}
	case *common.AnyValue_KvlistValue:
		list := &common.KeyValueList{}
		for _, item := range v.KvlistValue.GetValues()[:min(maxAttributes, len(v.KvlistValue.GetValues()))] {
			if clean := c.attribute(item, depth+1); clean != nil {
				list.Values = append(list.Values, clean)
			}
		}
		return &common.AnyValue{Value: &common.AnyValue_KvlistValue{KvlistValue: list}}
	}
	return nil
}

func text(s string) *common.AnyValue {
	return &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: s}}
}

func number(n int64) *common.AnyValue {
	return &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: n}}
}

func textAttribute(key, value string) *common.KeyValue {
	return &common.KeyValue{Key: key, Value: text(value)}
}
