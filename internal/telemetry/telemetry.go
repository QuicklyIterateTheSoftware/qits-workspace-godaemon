// Package telemetry sends the daemon's own log and a few spans to the platform's qits-observability
// (qits-5124). The container's log stays complete; what leaves is a choice, made by export.go for the log
// and by spans.go for the spans.
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// Switch turns the export on, with the value "true" only. qits-workspaces sets it, and never on a
// person's own machine.
const Switch = "QITS_WORKSPACE_DAEMON_TELEMETRY"

const (
	serviceName  = "qits-workspace-godaemon"
	stopTimeout  = 2 * time.Second
	failureEvery = time.Minute
)

// Config says where the log goes, and as whom.
type Config struct {
	Domain string
	// Token is asked for every request, as it can change.
	Token func() string
	// Attributes describe the sender, beside its name.
	Attributes map[string]string
	// Stdout takes what the export says about itself. It must not lead back into the export, or each
	// failure would make the next.
	Stdout *slog.Logger
}

// Start answers the handler that exports the log, what makes the spans, and what stops both within
// stopTimeout. The first two are nil when there is no export. Nothing here waits for the network but stop.
func Start(cfg Config) (handler slog.Handler, spans *Spans, stop func()) {
	if cfg.Domain == "" {
		cfg.Stdout.Warn("no telemetry: no platform domain", "reason", daemonlog.NotConfigured)
		return nil, nil, func() {}
	}
	failures := &failureLog{stdout: cfg.Stdout, now: time.Now}
	otel.SetErrorHandler(failures)
	collector := &collector{}
	attributes := map[string]string{"service.name": serviceName}
	for key, value := range cfg.Attributes {
		if value != "" {
			attributes[key] = value
		}
	}
	seal()
	shutdown, err := telemetry.Setup(context.Background(), telemetry.Options{
		Endpoint:           "https://observability.qits." + cfg.Domain + "/observability/api/otel",
		Tokens:             tokenFunc(cfg.Token),
		Client:             &http.Client{Transport: collector},
		ResourceAttributes: attributes,
		NoMetrics:          true,
		OnRefused: func(status int) {
			cfg.Stdout.Warn("telemetry is refused; pausing it", "reason", daemonlog.RequestFailed, "status", status,
				"retrySeconds", int(telemetry.RefusalPause.Seconds()))
		},
	})
	if err != nil {
		cfg.Stdout.Warn("no telemetry", "reason", daemonlog.NotConfigured, "err", err)
		return nil, nil, func() {}
	}
	spans = &Spans{tracer: otel.Tracer(serviceName), redact: redact.ForLog(os.Environ()).Text}
	seal()

	return exportOnly{telemetry.Logger(serviceName).Handler()}, spans, func() {
		ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		collector.stopping(cancel)
		if err := shutdown(ctx); err != nil {
			failures.Handle(err)
		}
	}
}

type tokenFunc func() string

func (f tokenFunc) Token(context.Context) (string, error) {
	token := strings.TrimSpace(f())
	if token == "" {
		return "", errors.New("the daemon has no token")
	}
	return token, nil
}

// collector remembers whether the last request failed. The exporter tries a failed one again for a
// while, and a stop must not wait for that.
type collector struct {
	mu     sync.Mutex
	failed bool
	giveUp context.CancelFunc
}

func (c *collector) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failed = err != nil || res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500
	if c.failed && c.giveUp != nil {
		c.giveUp()
	}
	return res, err
}

func (c *collector) stopping(giveUp context.CancelFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.giveUp = giveUp
	if c.failed {
		giveUp()
	}
}

// failureLog writes at most one line in failureEvery.
type failureLog struct {
	stdout *slog.Logger
	now    func() time.Time

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (f *failureLog) Handle(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now := f.now(); f.last.IsZero() || now.Sub(f.last) >= failureEvery {
		f.stdout.Warn("telemetry failed", "reason", daemonlog.Because(err, daemonlog.RequestFailed), "err", err,
			"suppressedSinceLastLog", f.suppressed)
		f.last, f.suppressed = now, 0
		return
	}
	f.suppressed++
}
