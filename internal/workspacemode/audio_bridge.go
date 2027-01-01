package workspacemode

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	// AudioBridgePathPrefix is the WebSocket path prefix for per-agent audio bridges.
	AudioBridgePathPrefix = "/audio/agent-worktrees/"

	// AntigravityMicEnvVar is the TCP address Antigravity dials for mic capture and speaker playback.
	AntigravityMicEnvVar = "ANTIGRAVITY_MIC"

	// AudioBridgeEnvVar is the TCP address the arecord multicall shim dials for Claude Code /voice capture.
	AudioBridgeEnvVar = "QITS_AUDIO_BRIDGE"

	// Multiplexed binary WebSocket frame types:
	//   [type: 1 byte][streamID: 4 bytes big-endian uint32][payload: 0..32768 bytes]
	AudioFrameOpen  byte = 0x01
	AudioFrameData  byte = 0x02
	AudioFrameClose byte = 0x03
	AudioFrameReset byte = 0x04

	AudioFrameHeaderLen = 5
	AudioMaxPayload     = 32 * 1024
	AudioMaxStreams     = 16

	audioWSReadLimit        = 64 * 1024
	audioWriteQueueSize     = 256
	audioStreamQueueSize    = 64
	audioWSWriteTimeout     = 10 * time.Second
	audioDefaultPingEvery   = 25 * time.Second
	audioDefaultPingTimeout = 10 * time.Second
	audioMaxResetReason     = 256
)

func encodeAudioFrame(kind byte, streamID uint32, payload []byte) []byte {
	frame := make([]byte, AudioFrameHeaderLen+len(payload))
	frame[0] = kind
	binary.BigEndian.PutUint32(frame[1:AudioFrameHeaderLen], streamID)
	copy(frame[AudioFrameHeaderLen:], payload)
	return frame
}

func decodeAudioFrame(raw []byte) (kind byte, streamID uint32, payload []byte, ok bool) {
	if len(raw) < AudioFrameHeaderLen {
		return 0, 0, nil, false
	}
	return raw[0], binary.BigEndian.Uint32(raw[1:AudioFrameHeaderLen]), raw[AudioFrameHeaderLen:], true
}

// AudioBridge manages per-agent loopback TCP listeners (for ANTIGRAVITY_MIC and QITS_AUDIO_BRIDGE)
// and their active multiplexed WebSocket bridge sockets.
type AudioBridge struct {
	logger       *slog.Logger
	maxStreams   int
	pingInterval time.Duration
	pingTimeout  time.Duration

	mu              sync.Mutex
	closed          bool
	agents          map[string]*agentAudio
	afterAcceptHook func(agentID string)
}

// NewAudioBridge constructs an AudioBridge.
func NewAudioBridge(logger *slog.Logger) *AudioBridge {
	if logger == nil {
		logger = slog.Default()
	}
	return &AudioBridge{
		logger:       logger,
		maxStreams:   AudioMaxStreams,
		pingInterval: audioDefaultPingEvery,
		pingTimeout:  audioDefaultPingTimeout,
		agents:       make(map[string]*agentAudio),
	}
}

// EnsureListener allocates a loopback 127.0.0.1:0 TCP listener for agentID if one does not
// already exist, and returns its host:port address.
func (b *AudioBridge) EnsureListener(agentID string) (string, error) {
	if !ValidAgentID(agentID) {
		return "", errors.New("invalid agentId")
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return "", errors.New("audio bridge is closed")
	}
	entry := b.agents[agentID]
	if entry == nil {
		entry = newAgentAudio(agentID, b.maxStreams, b.pingInterval, b.pingTimeout, b.logger)
		b.agents[agentID] = entry
	}
	b.mu.Unlock()
	return entry.ensureListener()
}

// Addr returns the loopback host:port listener address for agentID, if allocated.
func (b *AudioBridge) Addr(agentID string) (string, bool) {
	b.mu.Lock()
	entry := b.agents[agentID]
	b.mu.Unlock()
	if entry == nil {
		return "", false
	}
	return entry.address()
}

// Remove closes and forgets agentID's loopback listener, active WebSocket, and in-flight streams.
func (b *AudioBridge) Remove(agentID string) {
	b.mu.Lock()
	entry := b.agents[agentID]
	delete(b.agents, agentID)
	b.mu.Unlock()
	if entry != nil {
		entry.close()
	}
}

// Close shuts down every agent listener, WebSocket, and proxied stream.
func (b *AudioBridge) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	entries := make([]*agentAudio, 0, len(b.agents))
	for id, entry := range b.agents {
		entries = append(entries, entry)
		delete(b.agents, id)
	}
	b.mu.Unlock()
	for _, entry := range entries {
		entry.close()
	}
}

// ServeWebSocket upgrades r to a WebSocket and attaches it as the active audio bridge for agentID.
// A newly attached socket cleanly supersedes any previous socket for the same agentID.
func (b *AudioBridge) ServeWebSocket(w http.ResponseWriter, r *http.Request, agentID string) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		http.Error(w, "Audio bridge is closed", http.StatusServiceUnavailable)
		return
	}
	entry := b.agents[agentID]
	if entry == nil {
		entry = newAgentAudio(agentID, b.maxStreams, b.pingInterval, b.pingTimeout, b.logger)
		b.agents[agentID] = entry
	}
	afterAcceptHook := b.afterAcceptHook
	b.mu.Unlock()

	sess := newAudioSession(entry.maxStreams, entry.pingInterval, entry.pingTimeout, entry.logger)
	var attached bool
	upgradeWriter := &audioUpgradeResponseWriter{
		ResponseWriter: w,
		onSwitchingProtocols: func() {
			var prev *audioSession
			prev, attached = entry.attach(sess)
			if prev != nil {
				prev.closeAsync(websocket.StatusNormalClosure, "superseded")
			}
		},
	}

	conn, err := websocket.Accept(upgradeWriter, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		if attached {
			entry.detach(sess)
		}
		sess.close(0, "")
		return
	}
	conn.SetReadLimit(audioWSReadLimit)

	if !attached {
		sess.close(0, "")
		_ = conn.Close(websocket.StatusGoingAway, "agent removed")
		return
	}
	defer entry.detach(sess)
	if afterAcceptHook != nil {
		afterAcceptHook(agentID)
	}
	if !sess.bindConn(conn) {
		return
	}
	sess.run(r.Context(), conn)
}

type audioUpgradeResponseWriter struct {
	http.ResponseWriter
	onSwitchingProtocols func()
	fired                bool
}

func (w *audioUpgradeResponseWriter) WriteHeader(statusCode int) {
	if statusCode == http.StatusSwitchingProtocols && !w.fired {
		w.fired = true
		if w.onSwitchingProtocols != nil {
			w.onSwitchingProtocols()
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *audioUpgradeResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type agentAudio struct {
	agentID      string
	maxStreams   int
	pingInterval time.Duration
	pingTimeout  time.Duration
	logger       *slog.Logger

	mu       sync.Mutex
	closed   bool
	listener net.Listener
	addr     string
	session  *audioSession
}

func newAgentAudio(agentID string, maxStreams int, pingInterval, pingTimeout time.Duration, logger *slog.Logger) *agentAudio {
	return &agentAudio{
		agentID:      agentID,
		maxStreams:   maxStreams,
		pingInterval: pingInterval,
		pingTimeout:  pingTimeout,
		logger:       logger,
	}
}

func (a *agentAudio) ensureListener() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return "", errors.New("agent audio bridge closed")
	}
	if a.listener != nil {
		return a.addr, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	a.listener = ln
	a.addr = ln.Addr().String()
	go a.acceptLoop(ln)
	return a.addr, nil
}

func (a *agentAudio) address() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.addr == "" {
		return "", false
	}
	return a.addr, true
}

func (a *agentAudio) attach(sess *audioSession) (*audioSession, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, false
	}
	prev := a.session
	a.session = sess
	return prev, true
}

func (a *agentAudio) detach(sess *audioSession) {
	a.mu.Lock()
	if a.session == sess {
		a.session = nil
	}
	a.mu.Unlock()
}

func (a *agentAudio) close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	ln := a.listener
	a.listener = nil
	a.addr = ""
	sess := a.session
	a.session = nil
	a.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	if sess != nil {
		sess.closeAsync(websocket.StatusGoingAway, "agent removed")
	}
}

func (a *agentAudio) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		a.mu.Lock()
		sess := a.session
		closed := a.closed
		a.mu.Unlock()
		if closed || sess == nil {
			// Fail fast when detached / browser-only / older CLI so agy does not hang.
			_ = conn.Close()
			continue
		}
		sess.acceptTCP(conn)
	}
}

type audioSession struct {
	maxStreams   int
	pingInterval time.Duration
	pingTimeout  time.Duration
	logger       *slog.Logger

	ctx     context.Context
	cancel  context.CancelFunc
	writeCh chan []byte

	nextStreamID atomic.Uint32

	mu          sync.Mutex
	conn        *websocket.Conn
	closed      bool
	closeCode   websocket.StatusCode
	closeReason string
	streams     map[uint32]*audioStream
}

func newAudioSession(maxStreams int, pingInterval, pingTimeout time.Duration, logger *slog.Logger) *audioSession {
	ctx, cancel := context.WithCancel(context.Background())
	if maxStreams <= 0 {
		maxStreams = AudioMaxStreams
	}
	return &audioSession{
		maxStreams:   maxStreams,
		pingInterval: pingInterval,
		pingTimeout:  pingTimeout,
		logger:       logger,
		ctx:          ctx,
		cancel:       cancel,
		writeCh:      make(chan []byte, audioWriteQueueSize),
		streams:      make(map[uint32]*audioStream),
	}
}

func (s *audioSession) bindConn(conn *websocket.Conn) bool {
	s.mu.Lock()
	if s.closed {
		code := s.closeCode
		reason := s.closeReason
		s.mu.Unlock()
		closeWSConn(conn, code, reason)
		return false
	}
	s.conn = conn
	s.mu.Unlock()
	return true
}

func (s *audioSession) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *audioSession) run(reqCtx context.Context, conn *websocket.Conn) {
	go func() {
		select {
		case <-reqCtx.Done():
			s.closeAsync(websocket.StatusGoingAway, "request ended")
		case <-s.ctx.Done():
		}
	}()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.writeLoop(conn)
	}()
	if s.pingInterval > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.pingLoop(conn)
		}()
	}

	s.readLoop(conn)
	s.close(websocket.StatusNormalClosure, "")
	wg.Wait()
}

func (s *audioSession) writeLoop(conn *websocket.Conn) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case frame := <-s.writeCh:
			if s.isClosed() {
				return
			}
			wctx, cancel := context.WithTimeout(s.ctx, audioWSWriteTimeout)
			err := conn.Write(wctx, websocket.MessageBinary, frame)
			cancel()
			if err != nil {
				s.closeAsync(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}
}

func (s *audioSession) pingLoop(conn *websocket.Conn) {
	ticker := time.NewTicker(s.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(s.ctx, s.pingTimeout)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				s.closeAsync(websocket.StatusGoingAway, "ping timeout")
				return
			}
		}
	}
}

func (s *audioSession) readLoop(conn *websocket.Conn) {
	for {
		msgType, raw, err := conn.Read(s.ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageBinary {
			continue
		}
		kind, streamID, payload, ok := decodeAudioFrame(raw)
		if !ok || streamID == 0 {
			continue
		}
		s.mu.Lock()
		st := s.streams[streamID]
		s.mu.Unlock()
		if st == nil {
			continue
		}
		switch kind {
		case AudioFrameData:
			if len(payload) == 0 {
				continue
			}
			if len(payload) > AudioMaxPayload {
				st.abortAndReset("frame exceeds maximum payload")
				continue
			}
			st.deliverData(payload)
		case AudioFrameClose:
			st.deliverClose()
		case AudioFrameReset:
			st.abortLocal()
		}
	}
}

func (s *audioSession) sendFrame(ctx context.Context, frame []byte) bool {
	select {
	case s.writeCh <- frame:
		return true
	case <-s.ctx.Done():
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *audioSession) trySendFrame(frame []byte) {
	select {
	case s.writeCh <- frame:
	case <-s.ctx.Done():
	default:
	}
}

func (s *audioSession) acceptTCP(conn net.Conn) {
	s.mu.Lock()
	if s.closed || len(s.streams) >= s.maxStreams {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	id := s.nextStreamID.Add(1)
	if id == 0 {
		id = s.nextStreamID.Add(1)
	}
	st := newAudioStream(id, conn, s)
	s.streams[id] = st
	s.mu.Unlock()

	if !s.sendFrame(st.ctx, encodeAudioFrame(AudioFrameOpen, id, nil)) {
		st.abortLocal()
		return
	}
	go st.readLoop()
	go st.writeLoop()
}

func (s *audioSession) removeStream(id uint32, st *audioStream) {
	s.mu.Lock()
	if s.streams[id] == st {
		delete(s.streams, id)
	}
	s.mu.Unlock()
}

func (s *audioSession) beginClose(code websocket.StatusCode, reason string) (*websocket.Conn, bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false
	}
	s.closed = true
	s.closeCode = code
	s.closeReason = reason
	conn := s.conn
	streams := make([]*audioStream, 0, len(s.streams))
	for id, st := range s.streams {
		streams = append(streams, st)
		delete(s.streams, id)
	}
	s.mu.Unlock()

	for _, st := range streams {
		st.abortLocal()
	}
	return conn, true
}

func (s *audioSession) close(code websocket.StatusCode, reason string) {
	conn, transitioned := s.beginClose(code, reason)
	if !transitioned {
		return
	}
	closeWSConn(conn, code, reason)
	s.cancel()
}

func (s *audioSession) closeAsync(code websocket.StatusCode, reason string) {
	conn, transitioned := s.beginClose(code, reason)
	if !transitioned {
		return
	}
	if conn == nil {
		s.cancel()
		return
	}
	go func() {
		closeWSConn(conn, code, reason)
		s.cancel()
	}()
}

func closeWSConn(conn *websocket.Conn, code websocket.StatusCode, reason string) {
	if conn == nil {
		return
	}
	if code != 0 {
		_ = conn.Close(code, reason)
	} else {
		_ = conn.CloseNow()
	}
}

type audioStream struct {
	id   uint32
	tcp  net.Conn
	sess *audioSession

	ctx    context.Context
	cancel context.CancelFunc

	// toTCP is written and closed exclusively by audioSession.readLoop.
	toTCP       chan []byte
	toTCPClosed bool

	mu           sync.Mutex
	localClosed  bool
	remoteClosed bool
	aborted      bool
}

func newAudioStream(id uint32, tcp net.Conn, sess *audioSession) *audioStream {
	ctx, cancel := context.WithCancel(sess.ctx)
	return &audioStream{
		id:     id,
		tcp:    tcp,
		sess:   sess,
		ctx:    ctx,
		cancel: cancel,
		toTCP:  make(chan []byte, audioStreamQueueSize),
	}
}

// deliverData is called only by audioSession.readLoop.
func (st *audioStream) deliverData(payload []byte) {
	if st.toTCPClosed {
		return
	}
	buf := append([]byte(nil), payload...)
	select {
	case st.toTCP <- buf:
	case <-st.ctx.Done():
	}
}

// deliverClose is called only by audioSession.readLoop.
func (st *audioStream) deliverClose() {
	if st.toTCPClosed {
		return
	}
	st.toTCPClosed = true
	close(st.toTCP)
}

func (st *audioStream) readLoop() {
	buf := make([]byte, AudioMaxPayload)
	for {
		n, err := st.tcp.Read(buf)
		if n > 0 {
			if !st.sess.sendFrame(st.ctx, encodeAudioFrame(AudioFrameData, st.id, buf[:n])) {
				st.abortLocal()
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				st.sess.sendFrame(st.ctx, encodeAudioFrame(AudioFrameClose, st.id, nil))
				st.markLocalClosed()
				return
			}
			if !st.isAborted() {
				st.abortAndReset("tcp read failed")
			}
			return
		}
	}
}

func (st *audioStream) writeLoop() {
	for {
		select {
		case <-st.ctx.Done():
			return
		case chunk, ok := <-st.toTCP:
			if !ok {
				closeTCPWrite(st.tcp)
				st.markRemoteClosed()
				return
			}
			if err := writeAllTCP(st.tcp, chunk); err != nil {
				if !st.isAborted() {
					st.abortAndReset("tcp write failed")
				}
				return
			}
		}
	}
}

func (st *audioStream) isAborted() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.aborted
}

func (st *audioStream) markLocalClosed() {
	st.mu.Lock()
	st.localClosed = true
	done := st.remoteClosed && !st.aborted
	if done {
		st.aborted = true
	}
	st.mu.Unlock()
	if done {
		st.cleanup()
	}
}

func (st *audioStream) markRemoteClosed() {
	st.mu.Lock()
	st.remoteClosed = true
	done := st.localClosed && !st.aborted
	if done {
		st.aborted = true
	}
	st.mu.Unlock()
	if done {
		st.cleanup()
	}
}

func (st *audioStream) abortLocal() {
	st.mu.Lock()
	already := st.aborted
	st.aborted = true
	st.mu.Unlock()
	if already {
		return
	}
	st.cleanup()
}

func (st *audioStream) abortAndReset(reason string) {
	st.mu.Lock()
	already := st.aborted
	st.aborted = true
	st.mu.Unlock()
	if already {
		return
	}
	if len(reason) > audioMaxResetReason {
		reason = reason[:audioMaxResetReason]
	}
	st.sess.trySendFrame(encodeAudioFrame(AudioFrameReset, st.id, []byte(reason)))
	st.cleanup()
}

func (st *audioStream) cleanup() {
	st.cancel()
	_ = st.tcp.Close()
	st.sess.removeStream(st.id, st)
}

type tcpCloseWriter interface {
	CloseWrite() error
}

func closeTCPWrite(c net.Conn) {
	if cw, ok := c.(tcpCloseWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func writeAllTCP(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
