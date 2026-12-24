// Package programs takes the telemetry of programs that run in the workspace and hands it on to
// qits-observability (qits-5126). It listens on this machine only, and not before a program is registered.
// It counts, limits and redacts what comes, and sends it with the daemon's token, which no program sees.
// README.md, "The telemetry of programs", says what it takes and what it leaves out.
package programs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	common "go.opentelemetry.io/proto/otlp/common/v1"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

const (
	// maxLaunches is how many launches are known; the one unused longest goes first.
	maxLaunches = 100
	// maxConnections is far more than programs need, and far less than the daemon may have files.
	maxConnections = 256
	readTimeout    = 5 * time.Second
	stopTimeout    = time.Second

	// IngestPath is where a launch's address ends and an exporter adds /v1/<signal>.
	IngestPath = "/observability/api/otel"
)

// Config says where the records go, and as whose.
type Config struct {
	Domain string
	// Token is asked for every request, as it can change.
	Token func() string
	// Attributes name the workspace. They replace whatever a program says under "qits.".
	Attributes map[string]string
	// Environ is the daemon's environment, whose secrets are masked.
	Environ []string
	// Stdout takes what the relay says about itself, which is not exported.
	Stdout *slog.Logger
}

// Relay is the receiver of the programs. New starts nothing: the first registration does.
type Relay struct {
	cfg    Config
	redact *redact.Redactor
	now    func() time.Time
	// sendEvery is how long records are collected.
	sendEvery time.Duration

	// reading and decoding bound the requests in memory and the work on them.
	reading, decoding chan struct{}
	connections       atomic.Int32
	handlers          sync.WaitGroup

	mu        sync.Mutex
	workspace string
	closed    bool
	address   string
	server    *http.Server
	launches  map[string]*launch // by the random part of its address
	budget    budget
	queue     queue

	full   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}
	served chan struct{} // closed once the server serves no more, and its port with it
}

// launch is one start of a program. All but used is fixed.
type launch struct {
	id         string
	service    string
	attributes []*common.KeyValue
	used       time.Time
}

// New answers a relay that does not listen yet.
func New(cfg Config) *Relay {
	attributes := map[string]string{}
	for key, value := range cfg.Attributes {
		if value = strings.ToValidUTF8(value, ""); value != "" {
			attributes[key] = value
		}
	}
	cfg.Attributes = attributes
	return &Relay{
		cfg: cfg, redact: redact.ForLog(cfg.Environ), now: time.Now, sendEvery: 5 * time.Second,
		reading: make(chan struct{}, 16), decoding: make(chan struct{}, 2),
		launches: map[string]*launch{}, full: make(chan struct{}, 1),
	}
}

// SetWorkspace gives the name by which a reader finds the records, ws-<id>, or empty.
func (r *Relay) SetWorkspace(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workspace = name
}

// LaunchRequest registers a program. Only its form is checked.
type LaunchRequest struct {
	Service string `json:"service"`
	// Program is the base name of what is started, without its arguments.
	Program string `json:"program"`
	AgentID string `json:"agentId"`
	WorkID  string `json:"workId"`
}

// LaunchAnswer is where the program sends to, and how its records are found.
type LaunchAnswer struct {
	// Address is secret within the container: who has it can send as this launch.
	Address   string `json:"address"`
	Launch    string `json:"launch"`
	Workspace string `json:"workspace"`
}

var (
	names = regexp.MustCompile(`^[\w@+][\w .@+:-]{0,99}$`)
	ids   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// Register serves the registration on the daemon's hook port.
func (r *Relay) Register(w http.ResponseWriter, req *http.Request) {
	// A web page can send neither this type nor without an Origin, so it cannot register.
	if req.Header.Get("Origin") != "" || !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		httpapi.WriteError(w, http.StatusUnsupportedMediaType, "a program registers with JSON")
		return
	}
	var asked LaunchRequest
	if err := httpapi.ReadJSON(req, &asked, 4<<10); err != nil {
		httpapi.WriteError(w, http.StatusBadRequest, "no registration")
		return
	}
	answer, err := r.launch(asked)
	if err != nil {
		httpapi.WriteError(w, http.StatusServiceUnavailable, "the relay does not run")
		return
	}
	_ = httpapi.WriteJSON(w, http.StatusOK, answer)
}

func (r *Relay) launch(asked LaunchRequest) (LaunchAnswer, error) {
	l := &launch{id: randomHex(4), used: r.now()}
	allowed := func(form *regexp.Regexp, value string) string {
		if !form.MatchString(value) {
			return ""
		}
		return r.redact.Strict(value, maxName)
	}
	l.service = allowed(names, asked.Service)
	attributes := map[string]string{
		programAttribute: "true", launchAttribute: l.id, commandAttribute: allowed(names, asked.Program),
		"qits.agent.id": allowed(ids, asked.AgentID), "qits.work.id": allowed(ids, asked.WorkID),
	}
	for key, value := range r.cfg.Attributes {
		attributes[key] = value
	}
	for key, value := range attributes {
		if value != "" {
			l.attributes = append(l.attributes, textAttribute(key, value))
		}
	}
	secret := randomHex(16)

	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.listen(); err != nil {
		return LaunchAnswer{}, err
	}
	if len(r.launches) >= maxLaunches {
		oldest := ""
		for key, other := range r.launches {
			if oldest == "" || other.used.Before(r.launches[oldest].used) {
				oldest = key
			}
		}
		delete(r.launches, oldest)
	}
	r.launches[secret] = l
	answer := LaunchAnswer{Address: "http://" + r.address + "/" + secret + IngestPath, Launch: l.id, Workspace: r.workspace}
	return answer, nil
}

// listen opens the port and starts the sender, once. The caller holds the lock.
func (r *Relay) listen() error {
	if r.closed {
		return errors.New("closed")
	}
	if r.server != nil {
		return nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(httpapi.DefaultBindAddress, "0"))
	if err != nil {
		return err
	}
	r.address = listener.Addr().String()
	r.server = &http.Server{
		Handler:        http.HandlerFunc(r.serve),
		ReadTimeout:    readTimeout,
		WriteTimeout:   2 * readTimeout,
		IdleTimeout:    3 * time.Minute, // longer than the minute between two exports of metrics
		MaxHeaderBytes: 16 << 10,
		// It could quote a request.
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		ConnState: func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				if r.connections.Add(1) > maxConnections {
					_ = conn.Close()
				}
			case http.StateClosed, http.StateHijacked:
				r.connections.Add(-1)
			}
		},
	}
	var ctx context.Context
	ctx, r.cancel = context.WithCancel(context.Background())
	r.done = make(chan struct{})
	r.served = make(chan struct{})
	go func(server *http.Server) {
		defer close(r.served)
		_ = server.Serve(listener)
	}(r.server)
	go r.run(ctx)
	return nil
}

// Close ends the relay. What it still holds gets one attempt, of at most stopTimeout.
func (r *Relay) Close() {
	r.mu.Lock()
	closed, server := r.closed, r.server
	r.closed = true
	r.mu.Unlock()
	if closed || server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	_ = server.Shutdown(ctx)
	_ = server.Close()
	// A server that had not begun to serve knew no port to close: Serve closes it then (qits-5231).
	<-r.served
	r.handlers.Wait()
	r.cancel()
	<-r.done
	r.last()
}

// find answers the launch of a random path, and keeps the relay open until the handler is done with it.
func (r *Relay) find(secret string) *launch {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.launches[secret]
	if l == nil || r.closed {
		return nil
	}
	l.used = r.now()
	r.handlers.Add(1)
	return l
}

func randomHex(bytes int) string {
	b := make([]byte, bytes)
	_, _ = rand.Read(b) // it cannot fail
	return hex.EncodeToString(b)
}
