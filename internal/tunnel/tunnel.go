// Package tunnel implements the daemon's reverse TCP-over-WebSocket stream tunnel,
// matching the Java DaemonStreamTunnel wire behavior.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/dial"
)

const (
	// DefaultMaxTunnels is the maximum number of concurrent reverse tunnels.
	DefaultMaxTunnels = 256
	// DefaultMaxFrameBytes caps each outbound WebSocket binary frame at 32 KiB so
	// peers enforcing 64 KiB frame limits (e.g. Vert.x) never close the tunnel.
	DefaultMaxFrameBytes = 32 * 1024
	// DefaultConnectTimeout bounds both the local TCP dial and outbound WS handshake.
	DefaultConnectTimeout = 5 * time.Second
)

var (
	// ErrInvalidPath is returned when an OpenStream path is not host-relative.
	ErrInvalidPath = errors.New("tunnel path is not host-relative")
	// ErrMaxTunnels is returned when MaxTunnels concurrent streams are already open.
	ErrMaxTunnels = errors.New("maximum concurrent tunnels reached")
	// ErrClosed is returned when Open is called after CloseAll.
	ErrClosed = errors.New("tunnel manager is closed")
)

// Config configures a Manager.
type Config struct {
	// ControlURL is the daemon's control socket URL; only its ws/wss scheme and
	// authority are used when dialing back.
	ControlURL string
	// Token is used as "Authorization: Bearer <Token>" when TokenFunc is nil.
	Token string
	// TokenFunc, when non-nil, supplies the bearer token at each dial-back time.
	TokenFunc func() string

	ConnectTimeout time.Duration
	MaxTunnels     int
	MaxFrameBytes  int
	Logger         *slog.Logger
}

type activeTunnel struct {
	id     uint64
	cancel context.CancelFunc

	mu    sync.Mutex
	local net.Conn
	ws    *websocket.Conn
	dead  bool
}

func (a *activeTunnel) setLocal(c net.Conn) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dead {
		return false
	}
	a.local = c
	return true
}

func (a *activeTunnel) setWS(c *websocket.Conn) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dead {
		return false
	}
	a.ws = c
	return true
}

func (a *activeTunnel) forceClose() {
	a.mu.Lock()
	a.dead = true
	local := a.local
	ws := a.ws
	a.mu.Unlock()

	a.cancel()
	if local != nil {
		_ = local.Close()
	}
	if ws != nil {
		_ = ws.CloseNow()
	}
}

// Manager opens and tracks reverse TCP-over-WebSocket tunnels back to the control
// socket's origin.
type Manager struct {
	cfg        Config
	wsScheme   string
	authority  string
	originErr  error
	logger     *slog.Logger
	httpClient *http.Client
	transport  *http.Transport

	nextID atomic.Uint64

	mu     sync.Mutex
	closed bool
	active map[uint64]*activeTunnel
	wg     sync.WaitGroup
}

// New constructs a tunnel Manager. If ControlURL cannot be parsed into a ws/wss
// scheme and authority, Open will return that error (keeping the daemon alive).
func New(cfg Config) *Manager {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	if cfg.MaxTunnels <= 0 {
		cfg.MaxTunnels = DefaultMaxTunnels
	}
	if cfg.MaxFrameBytes <= 0 {
		cfg.MaxFrameBytes = DefaultMaxFrameBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	wsScheme, authority, err := dial.ParseControlOrigin(cfg.ControlURL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   cfg.ConnectTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext

	return &Manager{
		cfg:        cfg,
		wsScheme:   wsScheme,
		authority:  authority,
		originErr:  err,
		logger:     logger,
		transport:  transport,
		httpClient: &http.Client{Transport: transport},
		active:     make(map[uint64]*activeTunnel),
	}
}

// ValidatePath verifies that path is strictly host-relative (starts with "/",
// does not start with "//", does not contain "://", and contains no CR/LF).
func ValidatePath(path string) error {
	if path == "" ||
		!strings.HasPrefix(path, "/") ||
		strings.HasPrefix(path, "//") ||
		strings.Contains(path, "://") ||
		strings.ContainsAny(path, "\r\n") {
		return fmt.Errorf("%w: %q", ErrInvalidPath, path)
	}
	return nil
}

// ActiveCount returns the number of currently open or dialing tunnels.
func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

// Open validates path, enforces MaxTunnels, and asynchronously dials localAddr
// followed by <wsScheme>://<authority><path>, piping raw TCP bytes and WebSocket
// binary frames bidirectionally until either side closes or CloseAll is called.
func (m *Manager) Open(ctx context.Context, nonce, path, localAddr string) error {
	if err := ValidatePath(path); err != nil {
		m.logger.Warn("refusing stream dial-back path", "reason", daemonlog.StreamRefused, "nonce", nonce, "path", path, "err", err)
		return err
	}
	if m.originErr != nil {
		return m.originErr
	}
	if strings.TrimSpace(localAddr) == "" {
		return errors.New("tunnel localAddr is empty")
	}

	tCtx, cancel := context.WithCancel(ctx)
	at := &activeTunnel{
		id:     m.nextID.Add(1),
		cancel: cancel,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		return ErrClosed
	}
	if len(m.active) >= m.cfg.MaxTunnels {
		m.mu.Unlock()
		cancel()
		m.logger.Warn("refusing stream: max tunnels reached", "reason", daemonlog.StreamRefused, "nonce", nonce, "maxTunnels", m.cfg.MaxTunnels)
		return ErrMaxTunnels
	}
	m.active[at.id] = at
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer func() {
			at.forceClose()
			m.mu.Lock()
			delete(m.active, at.id)
			m.mu.Unlock()
		}()
		m.runTunnel(tCtx, at, nonce, path, localAddr)
	}()

	return nil
}

func (m *Manager) runTunnel(ctx context.Context, at *activeTunnel, nonce, path, localAddr string) {
	// Dial local TCP first so the peer cannot write the request line before
	// we have somewhere to deliver it.
	dialLocalCtx, cancelLocal := context.WithTimeout(ctx, m.cfg.ConnectTimeout)
	localConn, err := (&net.Dialer{Timeout: m.cfg.ConnectTimeout}).DialContext(dialLocalCtx, "tcp", localAddr)
	cancelLocal()
	if err != nil {
		m.logger.Debug("stream could not reach local listener", "nonce", nonce, "localAddr", localAddr, "err", err)
		return
	}
	if !at.setLocal(localConn) {
		_ = localConn.Close()
		return
	}

	dialURL := m.wsScheme + "://" + m.authority + path
	opts := &websocket.DialOptions{
		HTTPClient: m.httpClient,
	}
	token := m.cfg.Token
	if m.cfg.TokenFunc != nil {
		token = m.cfg.TokenFunc()
	}
	if token != "" {
		opts.HTTPHeader = http.Header{
			"Authorization": {"Bearer " + token},
		}
	}

	dialWSCtx, cancelWS := context.WithTimeout(ctx, m.cfg.ConnectTimeout)
	wsConn, _, err := websocket.Dial(dialWSCtx, dialURL, opts)
	cancelWS()
	if err != nil {
		m.logger.Debug("stream could not dial home", "nonce", nonce, "path", path, "err", err)
		return
	}
	// A raw byte stream has no message size limit.
	wsConn.SetReadLimit(-1)
	if !at.setWS(wsConn) {
		_ = wsConn.CloseNow()
		return
	}

	m.pipe(ctx, localConn, wsConn)
}

func (m *Manager) pipe(ctx context.Context, local net.Conn, ws *websocket.Conn) {
	pipeCtx, pipeCancel := context.WithCancel(ctx)
	defer pipeCancel()

	// Ensure blocked reads unblock immediately when pipeCtx is canceled.
	stopWatch := context.AfterFunc(pipeCtx, func() {
		_ = local.Close()
		_ = ws.CloseNow()
	})
	defer stopWatch()

	var wg sync.WaitGroup
	wg.Add(2)

	// TCP -> WS: every write is capped at MaxFrameBytes (default 32 KiB) so no
	// binary frame exceeds peer limits.
	go func() {
		defer wg.Done()
		buf := make([]byte, m.cfg.MaxFrameBytes)
		for {
			n, err := local.Read(buf)
			if n > 0 {
				if wErr := ws.Write(pipeCtx, websocket.MessageBinary, buf[:n]); wErr != nil {
					pipeCancel()
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = ws.Close(websocket.StatusNormalClosure, "")
				}
				pipeCancel()
				return
			}
		}
	}()

	// WS -> TCP: stream frames via Reader so fragmented messages are not buffered whole.
	go func() {
		defer wg.Done()
		buf := make([]byte, m.cfg.MaxFrameBytes)
		for {
			_, r, err := ws.Reader(pipeCtx)
			if err != nil {
				pipeCancel()
				return
			}
			if _, err := io.CopyBuffer(local, r, buf); err != nil {
				pipeCancel()
				return
			}
		}
	}()

	wg.Wait()
}

// CloseAll cancels and closes all active tunnels and waits for their goroutines to exit.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	tunnels := make([]*activeTunnel, 0, len(m.active))
	for _, at := range m.active {
		tunnels = append(tunnels, at)
	}
	m.mu.Unlock()

	for _, at := range tunnels {
		at.forceClose()
	}
	m.wg.Wait()
	m.transport.CloseIdleConnections()
}
