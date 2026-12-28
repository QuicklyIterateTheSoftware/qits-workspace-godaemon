// Package httpapi provides the loopback-bound API server, the Claude Code hook
// webhook listener, and JSON helpers shared by workspace-daemon and projects-daemon.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultBindAddress restricts listeners to loopback.
	DefaultBindAddress = "127.0.0.1"
	// DefaultAPIPort is the default loopback API port.
	DefaultAPIPort = 13338
	// DefaultHooksPort is the default loopback hook webhook port.
	DefaultHooksPort = 13337
	// HooksPath is the path served by the coding-agent lifecycle hook webhook.
	HooksPath = "/hooks/claude-code"
	// LaunchesPath is where a program registers for telemetry (qits-5126), on the hook port too.
	LaunchesPath = "/telemetry/launches"
	// DefaultMaxBodyBytes is the default cap on inbound JSON and hook request bodies (4 MiB).
	DefaultMaxBodyBytes int64 = 4 << 20

	bearerPrefix = "Bearer "
)

// ErrMissingAPIToken is returned by NewAPIServer when APIToken is empty or blank
// (fail-closed: the API server never binds unauthenticated).
var ErrMissingAPIToken = errors.New("httpapi: API token is required (fail-closed)")

// APIConfig configures the loopback bearer-authenticated API server.
type APIConfig struct {
	// BindAddress defaults to "127.0.0.1".
	BindAddress string
	// Port defaults to 13338.
	Port int
	// APIToken is required; requests must present "Authorization: Bearer <APIToken>".
	APIToken string
	// BasePath is an optional public mount prefix stripped before routing
	// (e.g. "/workspaces/container/123" or "/projects/container/abc").
	BasePath string
}

// HooksConfig configures the loopback hook webhook server.
type HooksConfig struct {
	// Port defaults to 13337. The hooks server always binds strictly to 127.0.0.1.
	Port int
	// MaxBodyBytes caps hook request body size (defaults to 4 MiB).
	MaxBodyBytes int64
	// Launches serves POST LaunchesPath. Without it that path is unknown, like any other.
	Launches http.HandlerFunc
}

// Server wraps an http.Server bound to a local TCP listener with clean lifecycle methods.
type Server struct {
	addr       string
	httpServer *http.Server

	mu       sync.Mutex
	listener net.Listener
	started  bool
	doneCh   chan struct{}
}

// NewAPIServer constructs a fail-closed, bearer-authenticated HTTP server bound to
// cfg.BindAddress (default 127.0.0.1) and cfg.Port (default 13338). It does not wrap
// http.ResponseWriter so WebSocket upgrades via http.Hijacker work unchanged.
func NewAPIServer(cfg APIConfig, handler http.Handler) (*Server, error) {
	token := strings.TrimSpace(cfg.APIToken)
	if token == "" {
		return nil, ErrMissingAPIToken
	}
	if handler == nil {
		return nil, errors.New("httpapi: handler is required")
	}

	bindAddr := strings.TrimSpace(cfg.BindAddress)
	if bindAddr == "" {
		bindAddr = DefaultBindAddress
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultAPIPort
	}
	basePath := NormalizeBasePath(cfg.BasePath)
	expectedToken := []byte(token)

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never emit CORS headers; mark responses nosniff directly on the raw
		// ResponseWriter so http.Hijacker remains intact for WebSocket upgrades.
		w.Header().Set("X-Content-Type-Options", "nosniff")

		if !authorized(r.Header.Get("Authorization"), expectedToken) {
			WriteError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}

		strippedPath, ok := StripBasePath(basePath, r.URL.Path)
		if !ok {
			WriteError(w, http.StatusNotFound, "No such endpoint")
			return
		}

		if basePath != "" {
			r2 := r.Clone(r.Context())
			r2.URL.Path = strippedPath
			if r2.URL.RawPath != "" {
				if strippedRaw, rawOK := StripBasePath(basePath, r2.URL.RawPath); rawOK {
					r2.URL.RawPath = strippedRaw
				}
			}
			r = r2
		}

		handler.ServeHTTP(w, r)
	})

	addr := net.JoinHostPort(bindAddr, strconv.Itoa(port))
	return &Server{
		addr: addr,
		httpServer: &http.Server{
			Addr:              addr,
			Handler:           wrapped,
			ReadHeaderTimeout: 10 * time.Second,
		},
	}, nil
}

// NewHooksServer constructs the loopback-only (127.0.0.1) hook webhook server
// serving POST /hooks/claude-code?commandId=<id>. What handler returns is the answer, as JSON; nil is an
// empty one.
func NewHooksServer(cfg HooksConfig, handler func(commandID string, body []byte) []byte) (*Server, error) {
	port := cfg.Port
	if port == 0 {
		port = DefaultHooksPort
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}

	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.Launches != nil && r.Method == http.MethodPost && r.URL.Path == LaunchesPath {
			cfg.Launches(w, r)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != HooksPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		commandID := r.URL.Query().Get("commandId")

		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				WriteError(w, http.StatusRequestEntityTooLarge, "Request body too large")
				return
			}
			WriteError(w, http.StatusBadRequest, "Failed to read request body")
			return
		}

		var answer []byte
		if handler != nil {
			answer = handler(commandID, body)
		}
		if len(answer) > 0 {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(answer)
	})

	addr := net.JoinHostPort(DefaultBindAddress, strconv.Itoa(port))
	return &Server{
		addr: addr,
		httpServer: &http.Server{
			Addr:              addr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		},
	}, nil
}

// Handler returns the configured http.Handler.
func (s *Server) Handler() http.Handler {
	return s.httpServer.Handler
}

// Start binds the configured TCP address and begins serving in a background goroutine.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	if err := s.Serve(ln); err != nil {
		_ = ln.Close()
		return err
	}
	return nil
}

// Serve begins serving on an already-bound net.Listener in a background goroutine.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("httpapi: server already started")
	}
	s.listener = ln
	s.started = true
	doneCh := make(chan struct{})
	s.doneCh = doneCh
	s.mu.Unlock()

	go func() {
		defer close(doneCh)
		_ = s.httpServer.Serve(ln)
	}()
	return nil
}

// Addr returns the bound listener address, or the configured address before Start.
func (s *Server) Addr() string {
	s.mu.Lock()
	ln := s.listener
	s.mu.Unlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return s.addr
}

// Port returns the bound TCP port, or 0 if not yet bound or not a TCP listener.
func (s *Server) Port() int {
	s.mu.Lock()
	ln := s.listener
	s.mu.Unlock()
	if ln == nil {
		return 0
	}
	if tc, ok := ln.Addr().(*net.TCPAddr); ok {
		return tc.Port
	}
	return 0
}

// Close gracefully shuts down the server and waits for its serve goroutine to exit.
func (s *Server) Close(ctx context.Context) error {
	err := s.httpServer.Shutdown(ctx)
	s.mu.Lock()
	doneCh := s.doneCh
	s.mu.Unlock()
	if doneCh != nil {
		<-doneCh
	}
	return err
}

// NormalizeBasePath normalizes a configured base path: leading slash, no trailing
// slash, and empty for nil/blank/"/".
func NormalizeBasePath(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || v == "/" {
		return ""
	}
	if !strings.HasPrefix(v, "/") {
		v = "/" + v
	}
	v = strings.TrimRight(v, "/")
	if v == "" {
		return ""
	}
	return v
}

// StripBasePath removes a normalized base prefix from path on a segment boundary.
// It prevents "/workspaces/container/12/x" from matching "/workspaces/container/1".
func StripBasePath(base, path string) (string, bool) {
	if base == "" {
		return path, true
	}
	if !strings.HasPrefix(path, base) {
		return "", false
	}
	rest := path[len(base):]
	if rest == "" {
		return "/", true
	}
	if strings.HasPrefix(rest, "/") {
		return rest, true
	}
	return "", false
}

func authorized(header string, expected []byte) bool {
	if !strings.HasPrefix(header, bearerPrefix) {
		return false
	}
	got := []byte(header[len(bearerPrefix):])
	return subtle.ConstantTimeCompare(got, expected) == 1
}

// WriteJSON encodes v as JSON with Content-Type: application/json and
// X-Content-Type-Options: nosniff.
func WriteJSON(w http.ResponseWriter, status int, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, err = w.Write(data)
	return err
}

// WriteError writes a standard {"message": msg} JSON error response.
func WriteError(w http.ResponseWriter, status int, msg string) {
	_ = WriteJSON(w, status, struct {
		Message string `json:"message"`
	}{Message: msg})
}

// WriteErrorCode writes {"code":"...","message":"..."} with the given HTTP status: a refusal a caller
// acts on by its code, not by its sentence (qits-4385).
func WriteErrorCode(w http.ResponseWriter, status int, code, msg string) {
	_ = WriteJSON(w, status, struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: msg})
}

// ReadJSON decodes a JSON request body into dst, enforcing maxBytes (default 4 MiB).
func ReadJSON(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBodyBytes
	}
	if r.Body == nil {
		return errors.New("httpapi: request body is empty")
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("httpapi: read body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("httpapi: request body exceeds %d bytes", maxBytes)
	}
	if len(data) == 0 {
		return errors.New("httpapi: request body is empty")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("httpapi: invalid JSON: %w", err)
	}
	return nil
}
