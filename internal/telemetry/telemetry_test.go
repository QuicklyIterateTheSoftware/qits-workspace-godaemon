package telemetry

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func start(t *testing.T, token func() string) (logger *slog.Logger, stop func(), out *syncBuffer) {
	t.Helper()
	out = &syncBuffer{}
	stdout := daemonlog.New(out, nil)
	export, _, stop := Start(Config{Domain: receiver.Domain, Token: token, Stdout: stdout,
		Attributes: map[string]string{"service.version": "1.2.3", "qits.workspace.id": "ws-1", "qits.project.id": ""}})
	if export == nil {
		t.Fatal(out)
	}
	return daemonlog.New(out, nil, export), stop, out
}

func fixed() string { return receiver.Token }

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not in time: " + what)
		}
	}
}

func TestOnlyListedKeysLeave(t *testing.T) {
	r := receiver.New(t, nil)
	logger, stop, out := start(t, fixed)
	const planted = "planted-text"
	for _, key := range daemonlog.LocalKeys {
		logger.Info("local", key, planted)
		logger.With(key, planted).Warn("local", "reason", daemonlog.GitFailed)
	}
	for _, key := range daemonlog.ExportedKeys {
		logger.Info("exported", key, "value of "+key)
	}
	logger.WithGroup(planted).Error("grouped", "err", errors.New(planted), "branch", "main",
		"state", slog.GroupValue(slog.String("branch", planted)))
	logger.Info("long", "branch", strings.Repeat("ä", 400))
	logger.Info("masked", "branch", "https://user:hunter2@host")
	logger.Debug("debug " + planted)
	stop()

	if strings.Contains(r.Raw(), planted) || strings.Contains(r.Raw(), "hunter2") {
		t.Error("a text that is not to leave was exported")
	}
	records := r.Records()
	if want := 2*len(daemonlog.LocalKeys) + len(daemonlog.ExportedKeys) + 3; len(records) != want {
		t.Fatalf("%d records, want %d", len(records), want)
	}
	of := map[string]map[string]string{}
	for _, record := range records {
		if of[record.Message] == nil {
			of[record.Message] = map[string]string{}
		}
		maps.Copy(of[record.Message], record.Attributes)
	}
	if !maps.Equal(of["local"], map[string]string{"reason": "git_failed"}) {
		t.Errorf("of local keys: %v", of["local"])
	}
	for _, key := range daemonlog.ExportedKeys {
		if of["exported"][key] != "value of "+key {
			t.Errorf("%s: %q", key, of["exported"][key])
		}
	}
	if !maps.Equal(of["grouped"], map[string]string{"branch": "main"}) || of["long"]["branch"] != strings.Repeat("ä", 300) {
		t.Errorf("grouped %v, long %d bytes", of["grouped"], len(of["long"]["branch"]))
	}
	resource := records[0].Resource
	for key := range resource {
		if strings.HasPrefix(key, "telemetry.sdk.") {
			delete(resource, key)
		}
	}
	if want := map[string]string{"service.name": serviceName, "service.version": "1.2.3", "qits.workspace.id": "ws-1"}; !maps.Equal(resource, want) {
		t.Errorf("resource %v, want %v", resource, want)
	}
	if n := strings.Count(out.String(), planted); n < 2*len(daemonlog.LocalKeys) {
		t.Errorf("stdout is not complete: %d planted texts", n)
	}
}

func TestStdoutIsTheSameWithAndWithoutTheExport(t *testing.T) {
	receiver.New(t, nil)
	_, stop, _ := start(t, fixed)
	defer stop()
	export, _, stopSecond := Start(Config{Domain: receiver.Domain, Token: fixed, Stdout: slog.New(slog.DiscardHandler)})
	defer stopSecond()
	write := func(also ...slog.Handler) string {
		var out bytes.Buffer
		handler := daemonlog.New(&out, nil, also...).With("branch", "b").WithGroup("g").Handler()
		record := slog.NewRecord(time.Unix(1, 0), slog.LevelWarn, "a", 0)
		record.Add("err", errors.New("x"), "count", 3, "none", nil, "for", time.Second)
		if err := handler.Handle(context.Background(), record); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if with, without := write(export), write(); with != without {
		t.Errorf("with %s without %s", with, without)
	}
}

func TestTheTokenIsReadForEachRequest(t *testing.T) {
	r := receiver.New(t, nil)
	var mu sync.Mutex
	token := "first"
	logger, stop, _ := start(t, func() string { mu.Lock(); defer mu.Unlock(); return token })
	logger.Info("a")
	eventually(t, "the first export", func() bool { return r.Requests() == 1 })
	mu.Lock()
	token = "second"
	mu.Unlock()
	logger.Info("b")
	stop()
	if got := r.Bearers(); !slices.Equal(got, []string{"Bearer first", "Bearer second"}) {
		t.Error(got)
	}
}

func TestWithoutATokenNothingIsSent(t *testing.T) {
	r := receiver.New(t, nil)
	logger, stop, out := start(t, func() string { return " " })
	logger.Info("a")
	stop()
	if r.Requests() != 0 || !strings.Contains(out.String(), "the daemon has no token") {
		t.Error(r.Requests(), out)
	}
}

func TestARefusalIsSaidOnceAndPauses(t *testing.T) {
	r := receiver.New(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	logger, stop, out := start(t, fixed)
	logger.Info("a")
	eventually(t, "the refusal", func() bool { return strings.Contains(out.String(), "telemetry is refused") })
	logger.Info("b")
	begin := time.Now()
	stop()
	if took := time.Since(begin); took > time.Second {
		t.Errorf("the stop took %s", took)
	}
	if n := strings.Count(out.String(), "telemetry"); r.Requests() != 1 || n != 1 {
		t.Errorf("%d requests, %d lines: %s", r.Requests(), n, out)
	}
	if strings.Contains(r.Raw(), "telemetry is refused") {
		t.Error("the line about the refusal was exported")
	}
}

func TestALibrarysSpanDoesNotLeave(t *testing.T) {
	r := receiver.New(t, nil)
	_, stop, _ := start(t, fixed)
	for _, tracer := range []trace.Tracer{early, otel.Tracer("a library")} {
		_, span := tracer.Start(context.Background(), "a request")
		if span.IsRecording() {
			t.Error("a span records")
		}
		span.End()
	}
	stop()
	if r.Requests() != 0 {
		t.Errorf("%d requests", r.Requests())
	}
}

func TestTheEnvironmentIsLeftAlone(t *testing.T) {
	receiver.New(t, nil)
	before := os.Environ()
	logger, stop, _ := start(t, fixed)
	logger.Info("a")
	stop()
	if !slices.Equal(before, os.Environ()) {
		t.Error("the process environment changed")
	}
}

// Neither start, a log line nor the stop waits for a receiver that is no help.
func TestABadReceiverHoldsNothingUp(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)
	for name, c := range map[string]struct {
		prepare func(t *testing.T)
		stop    time.Duration
	}{
		"away": {func(t *testing.T) {
			receiver.Dial(t, func(context.Context) (net.Conn, error) { return nil, errors.New("connection refused") })
		}, 500 * time.Millisecond},
		"failing": {func(t *testing.T) {
			receiver.New(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
		}, 500 * time.Millisecond},
		"no route": {func(t *testing.T) {
			receiver.Dial(t, func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() })
		}, stopTimeout + 500*time.Millisecond},
		"hanging": {func(t *testing.T) {
			receiver.New(t, func(_ http.ResponseWriter, r *http.Request) {
				select {
				case <-hang:
				case <-r.Context().Done():
				}
			})
		}, stopTimeout + 500*time.Millisecond},
	} {
		for _, wait := range []time.Duration{0, 1500 * time.Millisecond} {
			t.Run(name+" after "+wait.String(), func(t *testing.T) {
				c.prepare(t)
				begin := time.Now()
				logger, stop, out := start(t, fixed)
				for range 5000 { // more than the queue holds
					logger.Info("a")
				}
				if took := time.Since(begin); took > 2*time.Second {
					t.Errorf("start and 5000 lines took %s", took)
				}
				time.Sleep(wait) // with a wait, an export already failed or hangs
				begin = time.Now()
				stop()
				if took := time.Since(begin); took > c.stop {
					t.Errorf("the stop took %s, at most %s", took, c.stop)
				}
				if n := strings.Count(out.String(), "telemetry failed"); n != 1 {
					t.Errorf("%d lines about it", n)
				}
			})
		}
	}
}

func TestFailuresAreSaidOnceAMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		log := &failureLog{stdout: daemonlog.New(&out, nil), now: time.Now}
		for range 150 { // one a second
			log.Handle(errors.New("away"))
			time.Sleep(time.Second)
		}
		if n := strings.Count(out.String(), "\n"); n != 3 || !strings.Contains(out.String(), `"suppressedSinceLastLog":59`) {
			t.Errorf("%d lines: %s", n, &out)
		}
	})
}

func TestWithoutADomainThereIsNoExport(t *testing.T) {
	var out bytes.Buffer
	export, _, stop := Start(Config{Stdout: daemonlog.New(&out, nil)})
	stop()
	if export != nil || !strings.Contains(out.String(), "no platform domain") {
		t.Error(&out)
	}
}
