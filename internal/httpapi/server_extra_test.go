package httpapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReader) Close() error             { return nil }

func TestAPIServerExtra(t *testing.T) {
	if _, err := NewAPIServer(APIConfig{APIToken: "tok"}, nil); err == nil {
		t.Fatal("expected error for nil handler")
	}

	if got := NormalizeBasePath("///"); got != "" {
		t.Fatalf("NormalizeBasePath(///) = %q, want empty", got)
	}

	var gotPath, gotRawPath string
	srv, err := NewAPIServer(APIConfig{
		APIToken: "tok",
		BasePath: "/api/v1",
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawPath = r.URL.RawPath
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if srv.Handler() == nil {
		t.Fatal("expected non-nil Handler")
	}
	if srv.Addr() != "127.0.0.1:13338" {
		t.Fatalf("unexpected pre-start Addr: %s", srv.Addr())
	}
	if srv.Port() != 0 {
		t.Fatalf("expected pre-start Port 0, got %d", srv.Port())
	}

	// Exercise RawPath stripping.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/items/a%2Fb", nil)
	req.URL.RawPath = "/api/v1/items/a%2Fb"
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotPath != "/items/a/b" || gotRawPath != "/items/a%2Fb" {
		t.Fatalf("got path=%q rawPath=%q", gotPath, gotRawPath)
	}

	// Start with ephemeral port via Serve, and double-Serve error.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	if srv.Port() <= 0 {
		t.Fatalf("expected positive Port, got %d", srv.Port())
	}
	if err := srv.Serve(ln); err == nil {
		t.Fatal("expected error on second Serve")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestServerStartAndUnixPort(t *testing.T) {
	// Test Start() success with random available port.
	tmpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := tmpLn.Addr().(*net.TCPAddr).Port
	_ = tmpLn.Close()

	srv, err := NewAPIServer(APIConfig{
		BindAddress: "127.0.0.1",
		Port:        port,
		APIToken:    "tok",
	}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Second Start fails on already-bound address.
	srvDup, _ := NewAPIServer(APIConfig{
		BindAddress: "127.0.0.1",
		Port:        port,
		APIToken:    "tok",
	}, http.NotFoundHandler())
	if err := srvDup.Start(); err == nil {
		t.Fatal("expected listen error for busy port")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Close(ctx)

	// Non-TCP listener -> Port() == 0.
	sockPath := filepath.Join(t.TempDir(), "test.sock")
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	srvUnix, err := NewAPIServer(APIConfig{APIToken: "tok"}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	if err := srvUnix.Serve(unixLn); err != nil {
		t.Fatal(err)
	}
	if srvUnix.Port() != 0 {
		t.Fatalf("expected Port 0 for unix listener, got %d", srvUnix.Port())
	}
	_ = srvUnix.Close(ctx)
}

func TestHooksAndJSONErrors(t *testing.T) {
	srv, err := NewHooksServer(HooksConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, HooksPath+"?commandId=c1", errReader{})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on body read error, got %d", rec.Code)
	}

	// WriteJSON marshal error.
	rec2 := httptest.NewRecorder()
	if err := WriteJSON(rec2, http.StatusOK, make(chan int)); err == nil {
		t.Fatal("expected marshal error")
	}

	// ReadJSON edge cases.
	var dst map[string]any
	reqNil := httptest.NewRequest(http.MethodPost, "/", nil)
	reqNil.Body = nil
	if err := ReadJSON(reqNil, &dst, 0); err == nil {
		t.Fatal("expected error for nil body")
	}

	reqErr := httptest.NewRequest(http.MethodPost, "/", errReader{})
	if err := ReadJSON(reqErr, &dst, 0); err == nil {
		t.Fatal("expected error for failing reader")
	}

	reqEmpty := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	if err := ReadJSON(reqEmpty, &dst, 0); err == nil {
		t.Fatal("expected error for empty body")
	}
}
