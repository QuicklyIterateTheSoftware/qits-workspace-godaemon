// Package dial implements the outbound control WebSocket client shared by
// workspace-daemon and projects-daemon.
package dial

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

const (
	// DefaultConnectTimeout bounds each TCP+TLS+WebSocket handshake attempt.
	DefaultConnectTimeout = 5 * time.Second
	// DefaultMaxMessageBytes is the 16 MiB inbound message read limit matching the Java daemons.
	DefaultMaxMessageBytes int64 = 16 << 20
	// DefaultHeartbeatInterval is the periodic heartbeat cadence.
	DefaultHeartbeatInterval = 20 * time.Second
	// DefaultMaxBackoff is the steady-state reconnect backoff cap.
	DefaultMaxBackoff = 30 * time.Second
	// DefaultBootDialCap is the recommended BootDialCap for workspace mode before the first connect.
	DefaultBootDialCap = 2 * time.Second
	// DefaultQueueCap is the outbound queue capacity for non-sticky frames.
	DefaultQueueCap = 4096
	// DefaultReceiveErrorLogInterval rate-limits receive-error WARN logs.
	DefaultReceiveErrorLogInterval = 60 * time.Second

	writeTimeout = 15 * time.Second
)

// SendFunc writes a single text message directly onto the active connection.
type SendFunc func(msg []byte) error

// Config configures a control WebSocket Client.
type Config struct {
	// URL is dialed verbatim (ws:// or wss://).
	URL string
	// Token, when non-empty, is sent as "Authorization: Bearer <Token>".
	Token string

	ConnectTimeout    time.Duration
	MaxMessageBytes   int64
	HeartbeatInterval time.Duration
	MaxBackoff        time.Duration
	// BootDialCap, when > 0, caps reconnect delay until the first successful connection.
	BootDialCap time.Duration
	QueueCap    int

	Logger *slog.Logger
	// Spans, when set, gets one span for each attempt to connect.
	Spans *telemetry.Spans

	// IsSticky optionally classifies messages passed to Send as sticky (never dropped,
	// retained across reconnects until written).
	IsSticky func(msg []byte) bool

	// OnConnect is invoked on each successful connection before queued frames are flushed,
	// allowing callers to send Hello and replay state in wire order.
	OnConnect func(ctx context.Context, send SendFunc)
	// OnMessage is invoked for each inbound WebSocket message.
	OnMessage func(msg []byte)
	// OnDisconnect is invoked after a connection closes.
	OnDisconnect func(err error)
	// OnQueueEmpty is invoked by the writer each time all queued frames of a connection are written.
	OnQueueEmpty func()
	// BuildHeartbeat returns the heartbeat payload to send periodically (nil/empty skips).
	BuildHeartbeat func() []byte
}

type outboundItem struct {
	data   []byte
	sticky bool
}

// Client manages a persistent outbound WebSocket connection with reconnect backoff,
// heartbeats, and a bounded outbound queue that preserves sticky frames.
type Client struct {
	cfg        Config
	logger     *slog.Logger
	httpClient *http.Client
	transport  *http.Transport

	mu            sync.Mutex
	started       bool
	running       bool
	closed        bool
	connected     bool
	everConnected bool
	currentConn   *websocket.Conn
	queue         []outboundItem
	cancelRun     context.CancelFunc
	doneCh        chan struct{}

	wakeCh chan struct{}

	recvErrMu       sync.Mutex
	recvErrLoggedAt time.Time
	recvErrSkipped  int
}

// New constructs a Client with defaults filled in for unset Config fields.
func New(cfg Config) *Client {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = DefaultMaxMessageBytes
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = DefaultMaxBackoff
	}
	if cfg.QueueCap <= 0 {
		cfg.QueueCap = DefaultQueueCap
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   cfg.ConnectTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext

	return &Client{
		cfg:        cfg,
		logger:     logger,
		transport:  transport,
		httpClient: &http.Client{Transport: transport},
		wakeCh:     make(chan struct{}, 1),
	}
}

// ParseControlOrigin extracts the lowercase ws/wss scheme and authority (host[:port])
// from a control WebSocket URL.
func ParseControlOrigin(rawURL string) (wsScheme, authority string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", fmt.Errorf("invalid control URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return "", "", fmt.Errorf("unsupported control URL scheme %q (expected ws or wss)", u.Scheme)
	}
	if u.Host == "" {
		return "", "", errors.New("control URL missing host/authority")
	}
	return scheme, u.Host, nil
}

// ControlOrigin returns the lowercase ws/wss scheme and authority from Config.URL,
// or empty strings if Config.URL is missing or invalid.
func (c *Client) ControlOrigin() (wsScheme, authority string) {
	scheme, auth, err := ParseControlOrigin(c.cfg.URL)
	if err != nil {
		return "", ""
	}
	return scheme, auth
}

// DialDelay computes the exponential reconnect backoff:
// 500ms * 2^min(attempt,6), capped at bootDialCap (when > 0 and !everConnected)
// or maxBackoff.
func DialDelay(attempt int, everConnected bool, bootDialCap, maxBackoff time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	delay := 500 * time.Millisecond * (1 << attempt)
	capDur := maxBackoff
	if capDur <= 0 {
		capDur = DefaultMaxBackoff
	}
	if !everConnected && bootDialCap > 0 && bootDialCap < capDur {
		capDur = bootDialCap
	}
	if delay > capDur {
		return capDur
	}
	return delay
}

// Connected reports whether the control socket currently has an established session.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// EverConnected reports whether at least one connection has succeeded.
func (c *Client) EverConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.everConnected
}

// QueueLen returns the number of currently queued outbound messages.
func (c *Client) QueueLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue)
}

// Send enqueues msg for delivery. If the queue is full, the oldest non-sticky frame
// is dropped; sticky frames are never dropped. If Config.IsSticky classifies msg as
// sticky, it is treated identically to SendSticky.
func (c *Client) Send(msg []byte) {
	sticky := c.cfg.IsSticky != nil && c.cfg.IsSticky(msg)
	c.enqueue(msg, sticky)
}

// SendSticky enqueues a terminal/important frame that is never dropped when the queue
// is full and is retained across reconnects until written.
func (c *Client) SendSticky(msg []byte) {
	c.enqueue(msg, true)
}

// SendIfConnected enqueues msg only when connected and the queue is below QueueCap.
// It never buffers while disconnected.
func (c *Client) SendIfConnected(msg []byte) bool {
	c.mu.Lock()
	if c.closed || !c.connected || len(c.queue) >= c.cfg.QueueCap {
		c.mu.Unlock()
		return false
	}
	cp := make([]byte, len(msg))
	copy(cp, msg)
	c.queue = append(c.queue, outboundItem{data: cp, sticky: false})
	c.mu.Unlock()
	c.signalWriter()
	return true
}

func (c *Client) enqueue(msg []byte, sticky bool) {
	cp := make([]byte, len(msg))
	copy(cp, msg)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if sticky {
		c.queue = append(c.queue, outboundItem{data: cp, sticky: true})
	} else {
		if len(c.queue) >= c.cfg.QueueCap {
			idx := -1
			for i := range c.queue {
				if !c.queue[i].sticky {
					idx = i
					break
				}
			}
			if idx < 0 {
				c.mu.Unlock()
				return
			}
			copy(c.queue[idx:], c.queue[idx+1:])
			c.queue[len(c.queue)-1] = outboundItem{}
			c.queue = c.queue[:len(c.queue)-1]
		}
		c.queue = append(c.queue, outboundItem{data: cp, sticky: false})
	}
	c.mu.Unlock()
	c.signalWriter()
}

func (c *Client) signalWriter() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// Start runs the client loop in a background goroutine. Calling Start multiple times
// is a no-op once started or closed.
func (c *Client) Start(ctx context.Context) {
	c.mu.Lock()
	if c.started || c.running || c.closed {
		c.mu.Unlock()
		return
	}
	c.started = true
	c.mu.Unlock()

	go func() {
		_ = c.Run(ctx)
	}()
}

// Run blocks executing the dial/reconnect loop until ctx is canceled or Close is called.
func (c *Client) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})

	c.mu.Lock()
	if c.closed || c.running {
		c.mu.Unlock()
		cancel()
		return nil
	}
	c.running = true
	c.started = true
	c.cancelRun = cancel
	c.doneCh = doneCh
	c.mu.Unlock()

	defer func() {
		cancel()
		c.mu.Lock()
		c.running = false
		c.connected = false
		c.currentConn = nil
		c.cancelRun = nil
		c.mu.Unlock()
		close(doneCh)
		c.transport.CloseIdleConnections()
	}()

	if strings.TrimSpace(c.cfg.URL) == "" {
		c.logger.Warn("no control socket URL configured; dial client idle", "reason", daemonlog.NotConfigured)
		<-runCtx.Done()
		return nil
	}

	attempt := 0
	for {
		if runCtx.Err() != nil {
			return nil
		}
		succeeded, err := c.dialAndServe(runCtx, attempt)
		if runCtx.Err() != nil {
			return nil
		}
		if succeeded {
			attempt = 0
		} else {
			c.mu.Lock()
			ever := c.everConnected
			c.mu.Unlock()
			if ever {
				c.logger.Warn("control socket dial failed; will retry", "attempt", attempt, "reason", daemonlog.Because(err, daemonlog.ConnectionFailed), "err", err)
			} else {
				c.logger.Info("control socket initial dial failed; will retry", "attempt", attempt, "reason", daemonlog.Because(err, daemonlog.ConnectionFailed), "err", err)
			}
			attempt++
		}

		c.mu.Lock()
		ever := c.everConnected
		c.mu.Unlock()
		delay := DialDelay(attempt-1, ever, c.cfg.BootDialCap, c.cfg.MaxBackoff)
		if succeeded {
			delay = DialDelay(0, ever, c.cfg.BootDialCap, c.cfg.MaxBackoff)
		}

		timer := time.NewTimer(delay)
		select {
		case <-runCtx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// Close cancels the dial loop, closes any active WebSocket connection, and waits
// for the Run loop to exit.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	cancel := c.cancelRun
	conn := c.currentConn
	doneCh := c.doneCh
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "shutdown")
	}
	if doneCh != nil {
		<-doneCh
	}
	c.transport.CloseIdleConnections()
	return nil
}

func (c *Client) dialOptions() *websocket.DialOptions {
	opts := &websocket.DialOptions{
		HTTPClient: c.httpClient,
	}
	if c.cfg.Token != "" {
		opts.HTTPHeader = http.Header{
			"Authorization": {"Bearer " + c.cfg.Token},
		}
	}
	return opts
}

func (c *Client) connect(runCtx context.Context, attempt int) (*websocket.Conn, error) {
	_, span := c.cfg.Spans.Start(runCtx, telemetry.ControlConnect, "attempt", attempt)
	defer span.End()
	dialCtx, dialCancel := context.WithTimeout(runCtx, c.cfg.ConnectTimeout)
	defer dialCancel()
	conn, answer, err := websocket.Dial(dialCtx, c.cfg.URL, c.dialOptions())
	if answer != nil {
		span.Set("status", answer.StatusCode)
	}
	switch {
	case err == nil:
		span.Succeed()
	case runCtx.Err() != nil:
		span.Cancel()
	default:
		span.Fail(daemonlog.Because(err, daemonlog.ConnectionFailed))
	}
	return conn, err
}

func (c *Client) dialAndServe(runCtx context.Context, attempt int) (bool, error) {
	conn, err := c.connect(runCtx, attempt)
	if err != nil {
		return false, err
	}
	conn.SetReadLimit(c.cfg.MaxMessageBytes)

	connCtx, connCancel := context.WithCancel(runCtx)
	var writeMu sync.Mutex

	directSend := func(msg []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, wCancel := context.WithTimeout(connCtx, writeTimeout)
		defer wCancel()
		return conn.Write(wCtx, websocket.MessageText, msg)
	}

	c.mu.Lock()
	if c.closed || runCtx.Err() != nil {
		c.mu.Unlock()
		connCancel()
		_ = conn.Close(websocket.StatusNormalClosure, "shutdown")
		return false, runCtx.Err()
	}
	c.currentConn = conn
	c.everConnected = true
	c.mu.Unlock()

	// Run OnConnect before publishing connected=true and draining queued frames
	// so Hello/replay frames strictly precede buffered outbound messages.
	if c.cfg.OnConnect != nil {
		c.cfg.OnConnect(connCtx, directSend)
		if connCtx.Err() != nil {
			c.cleanupConn(conn, connCancel, nil)
			return true, connCtx.Err()
		}
	}

	c.mu.Lock()
	if c.closed || runCtx.Err() != nil {
		c.mu.Unlock()
		c.cleanupConn(conn, connCancel, nil)
		return true, runCtx.Err()
	}
	c.connected = true
	c.mu.Unlock()

	// Start writer loop for queued frames + heartbeats.
	writerDone := make(chan struct{})
	c.signalWriter()
	go func() {
		defer close(writerDone)
		c.writeLoop(connCtx, connCancel, conn, &writeMu)
	}()

	// Reader loop on the session goroutine.
	var readErr error
	for {
		_, msg, err := conn.Read(connCtx)
		if err != nil {
			readErr = err
			if connCtx.Err() == nil {
				c.handleReceiveError(conn, err)
			}
			break
		}
		if c.cfg.OnMessage != nil {
			c.cfg.OnMessage(msg)
		}
	}

	connCancel()
	<-writerDone
	c.cleanupConn(conn, connCancel, readErr)
	return true, readErr
}

func (c *Client) writeLoop(connCtx context.Context, connCancel context.CancelFunc, conn *websocket.Conn, writeMu *sync.Mutex) {
	var hbCh <-chan time.Time
	var ticker *time.Ticker
	if c.cfg.HeartbeatInterval > 0 && c.cfg.BuildHeartbeat != nil {
		ticker = time.NewTicker(c.cfg.HeartbeatInterval)
		defer ticker.Stop()
		hbCh = ticker.C
	}

	writeFrame := func(payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, wCancel := context.WithTimeout(connCtx, writeTimeout)
		defer wCancel()
		return conn.Write(wCtx, websocket.MessageText, payload)
	}

	drainQueue := func() bool {
		for {
			if connCtx.Err() != nil {
				return false
			}
			c.mu.Lock()
			if len(c.queue) == 0 {
				c.mu.Unlock()
				return true
			}
			item := c.queue[0]
			copy(c.queue[0:], c.queue[1:])
			c.queue[len(c.queue)-1] = outboundItem{}
			c.queue = c.queue[:len(c.queue)-1]
			c.mu.Unlock()

			if err := writeFrame(item.data); err != nil {
				if item.sticky {
					c.mu.Lock()
					c.queue = append([]outboundItem{item}, c.queue...)
					c.mu.Unlock()
				}
				connCancel()
				return false
			}
		}
	}

	for {
		if !drainQueue() {
			return
		}
		if c.cfg.OnQueueEmpty != nil {
			c.cfg.OnQueueEmpty()
		}
		select {
		case <-connCtx.Done():
			return
		case <-c.wakeCh:
		case <-hbCh:
			if c.cfg.BuildHeartbeat != nil {
				if hb := c.cfg.BuildHeartbeat(); len(hb) > 0 {
					if err := writeFrame(hb); err != nil {
						connCancel()
						return
					}
				}
			}
		}
	}
}

func (c *Client) logReceiveError(err error, tooBig bool) {
	now := time.Now()
	c.recvErrMu.Lock()
	due := c.recvErrLoggedAt.IsZero() || now.Sub(c.recvErrLoggedAt) >= DefaultReceiveErrorLogInterval
	skipped := c.recvErrSkipped
	if due {
		c.recvErrLoggedAt = now
		c.recvErrSkipped = 0
	} else {
		c.recvErrSkipped++
	}
	c.recvErrMu.Unlock()

	if due {
		reason := daemonlog.ConnectionFailed
		if tooBig {
			reason = daemonlog.MessageTooBig
		}
		c.logger.Warn("control socket receive error; closing to reconnect",
			"reason", reason,
			"err", err,
			"maxMessageBytes", c.cfg.MaxMessageBytes,
			"tooBig", tooBig,
			"suppressedSinceLastLog", skipped,
		)
	}
}

func (c *Client) handleReceiveError(conn *websocket.Conn, err error) {
	tooBig := errors.Is(err, websocket.ErrMessageTooBig) ||
		strings.Contains(strings.ToLower(err.Error()), "message too big")

	c.logReceiveError(err, tooBig)

	if tooBig {
		_ = conn.Close(websocket.StatusMessageTooBig, "message too big")
	} else {
		_ = conn.Close(websocket.StatusInternalError, "error")
	}
}

func (c *Client) cleanupConn(conn *websocket.Conn, connCancel context.CancelFunc, err error) {
	connCancel()
	c.mu.Lock()
	c.connected = false
	if c.currentConn == conn {
		c.currentConn = nil
	}
	c.mu.Unlock()

	_ = conn.Close(websocket.StatusNormalClosure, "")
	if c.cfg.OnDisconnect != nil {
		c.cfg.OnDisconnect(err)
	}
}
