package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// maxValue is the most characters of one text that leave.
const maxValue = 300

// exportOnly passes on records from INFO up, with the attributes of daemonlog.ExportedKeys only. It
// stands behind the log's redaction. A listed value of any other type goes as text: the exporter would
// add the attribute exception.message for an error.
type exportOnly struct{ next slog.Handler }

func (h exportOnly) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo && h.next.Enabled(ctx, level)
}

func (h exportOnly) Handle(ctx context.Context, record slog.Record) error {
	var attrs []slog.Attr
	record.Attrs(func(a slog.Attr) bool { attrs = append(attrs, a); return true })
	out := slog.NewRecord(record.Time, record.Level, record.Message, 0)
	out.AddAttrs(listed(attrs)...)
	return h.next.Handle(ctx, out)
}

func (h exportOnly) WithAttrs(attrs []slog.Attr) slog.Handler {
	return exportOnly{h.next.WithAttrs(listed(attrs))}
}

// WithGroup leaves the group's name out; its attributes meet the same list.
func (h exportOnly) WithGroup(string) slog.Handler { return h }

func cut(text string) string {
	if runes := []rune(text); len(runes) > maxValue {
		return string(runes[:maxValue])
	}
	return text
}

func listed(attrs []slog.Attr) (out []slog.Attr) {
	for _, a := range attrs {
		value := a.Value.Resolve()
		if !slices.Contains(daemonlog.ExportedKeys, a.Key) || value.Kind() == slog.KindGroup {
			continue
		}
		if value.Kind() == slog.KindAny {
			value = slog.StringValue(fmt.Sprint(value.Any()))
		}
		if value.Kind() == slog.KindString {
			value = slog.StringValue(cut(value.String()))
		}
		out = append(out, slog.Attr{Key: a.Key, Value: value})
	}
	return out
}
