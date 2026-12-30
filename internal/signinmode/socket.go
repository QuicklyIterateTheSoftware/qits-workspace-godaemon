package signinmode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// maxFrame is the most bytes of a frame, either way.
const maxFrame = 64 * 1024

type progressFrame struct {
	Type   string `json:"type"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url,omitempty"`
}

type credentialFrame struct {
	Type       string          `json:"type"`
	Harness    string          `json:"harness"`
	Credential json.RawMessage `json:"credential"`
}

func (f credentialFrame) String() string   { return "credentialFrame[" + f.Harness + "]" }
func (f credentialFrame) GoString() string { return f.String() }

type failedFrame struct {
	Type   string `json:"type"`
	Detail string `json:"detail"`
}

// codesWaiting is how many codes may wait to be taken. Reading never waits for that, so a cancel behind them is seen.
const codesWaiting = 16

// notTaken is the log line of a code that did not reach the CLI.
const notTaken = "a code was not taken: none is awaited, or it is not one line, or too many wait"

// socket is the one connection of a sign-in.
type socket struct {
	conn   *websocket.Conn
	logger *slog.Logger
	// codes gets each code; nil is one that cannot be handed over.
	codes     chan *string
	cancelled chan struct{} // closed with the first cancel, and before lost
	// lost is closed when the connection is over; status is then the service's close status, or -1.
	lost   chan struct{}
	status websocket.StatusCode
	stop   context.CancelFunc
}

var errRefused = errors.New("the service refused the connection")

// connect dials until the service answers, for at most opts.connect. The token is good for one connection, so any
// answer is the last one, but for a gateway that says the service is not there.
func connect(ctx context.Context, cfg Config, opts options, logger *slog.Logger) (*socket, error) {
	ctx, cancel := context.WithTimeout(ctx, opts.connect)
	defer cancel()
	client := &http.Client{
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
		// The token goes to the service or nowhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for attempt := 1; ; attempt++ {
		once, done := context.WithTimeout(ctx, opts.handshake)
		conn, answer, err := websocket.Dial(once, cfg.address, &websocket.DialOptions{HTTPClient: client,
			HTTPHeader: http.Header{"Authorization": {"Bearer " + cfg.token}}})
		done()
		if err == nil {
			return newSocket(conn, opts, logger), nil
		}
		// Never the error: it quotes the address, and can quote a proxy with its password.
		status := 0
		if answer != nil {
			status = answer.StatusCode
			if status != http.StatusBadGateway && status != http.StatusServiceUnavailable && status != http.StatusGatewayTimeout {
				logger.Error("the service refused the sign-in socket", "reason", daemonlog.ConnectionFailed, "status", status)
				return nil, errRefused
			}
		}
		logger.Warn("the service does not answer at the sign-in socket",
			"reason", daemonlog.Because(err, daemonlog.ConnectionFailed), "attempt", attempt, "status", status)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(opts.redial):
		}
	}
}

func newSocket(conn *websocket.Conn, opts options, logger *slog.Logger) *socket {
	ctx, stop := context.WithCancel(context.Background())
	s := &socket{conn: conn, logger: logger, codes: make(chan *string, codesWaiting),
		cancelled: make(chan struct{}), lost: make(chan struct{}), stop: stop}
	conn.SetReadLimit(maxFrame)
	go s.read(ctx)
	go s.ping(ctx, opts)
	return s
}

func (s *socket) read(ctx context.Context) {
	defer close(s.lost)
	for {
		kind, data, err := s.conn.Read(ctx)
		if err != nil {
			s.status = websocket.CloseStatus(err)
			return
		}
		s.take(kind, data)
	}
}

// take passes one frame on, or ignores it, and never waits. A log line never says what was in it.
func (s *socket) take(kind websocket.MessageType, data []byte) {
	var frame struct {
		Type *string         `json:"type"`
		Code json.RawMessage `json:"code"`
	}
	if kind != websocket.MessageText || json.Unmarshal(data, &frame) != nil || frame.Type == nil {
		s.logger.Warn("a frame of the sign-in socket is malformed; it is ignored", "reason", daemonlog.BadFrame, "bytes", len(data))
		return
	}
	switch *frame.Type {
	case "cancel":
		if !s.isCancelled() {
			close(s.cancelled)
		}
	case "code":
		var code *string
		if json.Unmarshal(frame.Code, &code) != nil {
			code = nil
		}
		select {
		case s.codes <- code:
		default:
			s.logger.Warn(notTaken, "reason", daemonlog.InputNotTaken)
		}
	}
}

func (s *socket) isCancelled() bool {
	select {
	case <-s.cancelled:
		return true
	default:
		return false
	}
}

// ping keeps the connection open through what stands between, while a person signs in, and notices when it is dead.
func (s *socket) ping(ctx context.Context, opts options) {
	ticker := time.NewTicker(opts.ping)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.lost:
			return
		case <-ticker.C:
			once, done := context.WithTimeout(ctx, opts.write)
			err := s.conn.Ping(once)
			done()
			if err != nil {
				_ = s.conn.CloseNow()
				return
			}
		}
	}
}

// send writes one frame, and reports whether it could.
func (s *socket) send(frame any, opts options) bool {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(frame) != nil {
		return false
	}
	data := bytes.TrimSuffix(b.Bytes(), []byte("\n"))
	if len(data) > maxFrame {
		s.logger.Error("a frame for the sign-in socket is too big", "reason", daemonlog.MessageTooBig, "bytes", len(data))
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.write)
	defer cancel()
	return s.conn.Write(ctx, websocket.MessageText, data) == nil
}

// close says goodbye, which also waits until the service has read what was sent, but not for long.
func (s *socket) close(opts options) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.conn.Close(websocket.StatusNormalClosure, "")
	}()
	select {
	case <-done:
	case <-time.After(opts.write):
	}
	s.stop()
	_ = s.conn.CloseNow()
}
