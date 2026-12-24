package daemonlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const secret = "hunter2-fake-secret-value"

func TestEveryValueIsRedacted(t *testing.T) {
	var logs bytes.Buffer
	logger := New(&logs, []string{"QITS_TOKEN=" + secret})
	logger.With("a", secret).WithGroup("g").Info("said "+secret,
		"text", secret, "err", errors.New(secret), "list", []string{secret}, "struct", struct{ A string }{secret},
		"count", 3, "for", time.Second, "reason", Timeout, "none", nil)
	got := logs.String()
	if strings.Contains(got, secret) {
		t.Fatal(got)
	}
	for _, want := range []string{`"count":3`, `"for":1000000000`, `"reason":"timeout"`, `"none":null`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	logs.Reset()
	logger.Debug("a")
	if logs.Len() != 0 {
		t.Error("DEBUG is on")
	}
}

func TestALibrarysPanicKeepsItsValueOut(t *testing.T) {
	var logs bytes.Buffer
	std := log.New(LibraryWriter(New(&logs, nil)), "", 0)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("the prompt:\n" + secret)
	}))
	server.Config.ErrorLog = std
	server.Start()
	if _, err := http.Get(server.URL); err == nil {
		t.Fatal("answered")
	}
	server.Close()
	std.Print("http: TLS handshake error")
	got := logs.String()
	if strings.Contains(got, secret) || !strings.Contains(got, `"reason":"panic"`) ||
		!strings.Contains(got, "daemonlog_test.go") || !strings.Contains(got, "TLS handshake error") {
		t.Fatal(got)
	}
}

func TestPanicAndBecause(t *testing.T) {
	func() {
		defer func() {
			if got := Panic(recover()); !strings.Contains(got, "index out of range") {
				t.Error(got)
			}
		}()
		var none []int
		_ = none[len(none)]
	}()
	if got := Panic(errors.New(secret)); got != "*errors.errorString" {
		t.Error(got)
	}
	if Because(fmt.Errorf("x: %w", context.DeadlineExceeded), GitFailed) != Timeout || Because(errors.New("x"), GitFailed) != GitFailed {
		t.Error("wrong reason")
	}
}
