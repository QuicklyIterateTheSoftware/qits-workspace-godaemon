// Package daemonlog holds the rules of the daemon's own log (qits-5124). A line is a constant message
// with attributes, so that a later export can choose by attribute key. rules_test.go holds every log
// call of the module to them.
package daemonlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// New is the daemon's logger: JSON lines from INFO up, every text redacted and bounded. The handlers
// of also get the same redacted records, after the line is written.
func New(w io.Writer, environ []string, also ...slog.Handler) *slog.Logger {
	var next slog.Handler = slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})
	if len(also) > 0 {
		next = slog.NewMultiHandler(append([]slog.Handler{next}, also...)...)
	}
	return slog.New(&handler{next: next, redactor: redact.ForLog(environ)})
}

type handler struct {
	next     slog.Handler
	redactor *redact.Redactor
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, record slog.Record) error {
	out := slog.NewRecord(record.Time, record.Level, h.redactor.Text(record.Message), record.PC)
	record.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.clean(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cleaned := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		cleaned[i] = h.clean(a)
	}
	return &handler{next: h.next.WithAttrs(cleaned), redactor: h.redactor}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{next: h.next.WithGroup(name), redactor: h.redactor}
}

func (h *handler) clean(a slog.Attr) slog.Attr {
	value := a.Value.Resolve()
	switch value.Kind() {
	case slog.KindString:
		value = slog.StringValue(h.redactor.Text(value.String()))
	case slog.KindGroup:
		var group []slog.Attr
		for _, member := range value.Group() {
			group = append(group, h.clean(member))
		}
		value = slog.GroupValue(group...)
	case slog.KindAny:
		if value.Any() != nil {
			value = slog.StringValue(h.redactor.Text(fmt.Sprint(value.Any())))
		}
	}
	return slog.Attr{Key: a.Key, Value: value}
}

// LibraryWriter takes what libraries write with the standard log package, net/http above all. Of a
// handler's panic it keeps the stack and leaves out the value, which can be anything.
func LibraryWriter(logger *slog.Logger) io.Writer { return libraryWriter{logger} }

type libraryWriter struct{ logger *slog.Logger }

func (w libraryWriter) Write(p []byte) (int, error) {
	text := strings.TrimSpace(string(p))
	if peer, rest, ok := strings.Cut(text, ": panic serving "); ok {
		_, stack, _ := strings.Cut(rest, "\ngoroutine ")
		w.logger.Warn("a library recovered from a panic", "reason", Panicked, "library", peer, "stack", stack)
		return len(p), nil
	}
	w.logger.Warn("a library reported", "reason", LibraryReported, "err", text)
	return len(p), nil
}

// Panic describes a recovered value: the runtime's own errors by their text, anything else by its type.
func Panic(value any) string {
	if err, ok := value.(runtime.Error); ok {
		return err.Error()
	}
	return fmt.Sprintf("%T", value)
}

// Because is Timeout for an error of a deadline, else other.
func Because(err error, other Reason) Reason {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return Timeout
	}
	return other
}
