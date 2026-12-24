package dial

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

const planted = "planted-secret"

func observed(t *testing.T) (*telemetry.Spans, *receiver.Receiver, func()) {
	t.Helper()
	r := receiver.New(t, nil)
	_, spans, stop := telemetry.Start(telemetry.Config{Domain: receiver.Domain, Stdout: slog.New(slog.DiscardHandler),
		Token: func() string { return receiver.Token }})
	return spans, r, stop
}

func TestEachAttemptToConnectIsASpan(t *testing.T) {
	spans, observability, stop := observed(t)
	var mu sync.Mutex
	var headers []http.Header
	hang := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Clone())
		mu.Unlock()
		switch r.URL.Path {
		case "/refuses":
			http.Error(w, planted, http.StatusUnauthorized)
		case "/hangs":
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		default:
			if conn, err := websocket.Accept(w, r, nil); err == nil {
				_ = conn.CloseNow()
			}
		}
	}))
	defer server.Close()
	defer close(hang)
	attempt := func(ctx context.Context, url string, attempt int) {
		c := New(Config{URL: url, Token: planted, ConnectTimeout: 200 * time.Millisecond, Spans: spans, Logger: slog.New(slog.DiscardHandler)})
		if conn, err := c.connect(ctx, attempt); err == nil {
			_ = conn.CloseNow()
		}
	}
	base := "ws://user:" + planted + "@" + strings.TrimPrefix(server.URL, "http://")
	attempt(context.Background(), base+"/accepts?token="+planted, 0)
	attempt(context.Background(), base+"/refuses", 1)
	attempt(context.Background(), base+"/hangs", 2)
	attempt(context.Background(), "ws://user:"+planted+"@127.0.0.1:1/x", 3)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	attempt(cancelled, base+"/accepts", 4)
	stop()

	got := observability.Spans()
	want := []struct{ attempt, status, result, reason string }{
		{"int_value:0", "int_value:101", "", ""},
		{"int_value:1", "int_value:401", "", "connection_failed"},
		{"int_value:2", "", "", "timeout"},
		{"int_value:3", "", "", "connection_failed"},
		{"int_value:4", "", "cancelled", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("%d spans: %+v", len(got), got)
	}
	for i, w := range want {
		s := got[i]
		if s.Name != "control.connect" || s.ParentID != "" || s.Extras != 0 || s.Attributes["attempt"] != w.attempt ||
			s.Attributes["status"] != w.status || s.Attributes["result"] != w.result || s.Reason != w.reason || s.Failed != (w.reason != "") {
			t.Errorf("%d: %+v, want %+v", i, s, w)
		}
	}
	if raw := observability.Raw(); strings.Contains(raw, planted) || strings.Contains(raw, "127.0.0.1") {
		t.Errorf("%q", raw)
	}
	for _, header := range headers {
		for name := range header {
			if name = strings.ToLower(name); strings.HasPrefix(name, "trace") || name == "baggage" {
				t.Errorf("the host gets the header %s", name)
			}
		}
	}
}

// The client's clock runs for an hour here while the host refuses each connection.
func TestAnHourWithoutAConnectionMakesFewSpans(t *testing.T) {
	for name, c := range map[string]struct {
		connectedBefore bool
		least, most     int
	}{
		"never connected":  {false, 1700, 1800},
		"connected before": {true, 115, 130},
	} {
		t.Run(name, func(t *testing.T) {
			spans, observability, stop := observed(t)
			synctest.Test(t, func(t *testing.T) {
				client := New(Config{URL: "ws://control.test/x", BootDialCap: DefaultBootDialCap, Spans: spans, Logger: slog.New(slog.DiscardHandler)})
				client.transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
				client.everConnected = c.connectedBefore
				client.Start(t.Context())
				time.Sleep(time.Hour)
				_ = client.Close()
			})
			stop()
			n := len(observability.Spans())
			t.Logf("%d spans in an hour", n)
			if n < c.least || n > c.most {
				t.Errorf("%d spans in an hour, want %d to %d", n, c.least, c.most)
			}
		})
	}
}
