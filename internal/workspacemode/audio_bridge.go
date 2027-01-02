package workspacemode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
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
	audioDefaultHoldGrace   = 15 * time.Second
	audioMaxResetReason     = 256

	// JETSKI-AUDIO/1 speaker handshake and 5-byte little-endian micwire frame constants.
	jetskiAudioPrefix     = "JETSKI-AUDIO/1 "
	jetskiAudioOK         = "JETSKI-AUDIO/1 OK"
	jetskiAudioMaxLineLen = 1024
	micwireHeaderLen      = 5
	micwireFrameAudio     = byte('A') // 0x41
	micwireFrameControl   = byte('C') // 0x43
	micwireMaxPayload     = 1 << 20   // 1 MiB
)

type audioStreamProto uint8

const (
	protoUnknown       audioStreamProto = iota // 0 bytes seen from harness TCP so far
	protoPendingHello                          // prefix matches "JETSKI-AUDIO/1 ", awaiting '\n'
	protoJetskiSpeaker                         // captured "JETSKI-AUDIO/1 ...\n" speaker handshake
	protoRaw                                   // raw passthrough (non-JETSKI or invalid micwire framing)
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

func validMicwireHeader(ft byte, fl uint32) bool {
	return (ft == micwireFrameAudio || ft == micwireFrameControl) && fl <= micwireMaxPayload
}

func isDeliberateClientClose(err error) bool {
	var ce websocket.CloseError
	if !errors.As(err, &ce) {
		return false
	}
	if ce.Code != websocket.StatusNormalClosure {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(ce.Reason), "reconnecting")
}

// AudioBridge manages per-agent loopback TCP listeners (for ANTIGRAVITY_MIC and QITS_AUDIO_BRIDGE)
// and their active multiplexed WebSocket bridge sockets.
type AudioBridge struct {
	logger       *slog.Logger
	maxStreams   int
	pingInterval time.Duration
	pingTimeout  time.Duration
	holdGrace    time.Duration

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
		holdGrace:    audioDefaultHoldGrace,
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
		entry = newAgentAudio(agentID, b.maxStreams, b.pingInterval, b.pingTimeout, b.holdGrace, b.logger)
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
// A newly attached socket cleanly supersedes any previous socket for the same agentID and rebinds
// surviving loopback TCP streams onto the new socket.
func (b *AudioBridge) ServeWebSocket(w http.ResponseWriter, r *http.Request, agentID string) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		http.Error(w, "Audio bridge is closed", http.StatusServiceUnavailable)
		return
	}
	entry := b.agents[agentID]
	if entry == nil {
		entry = newAgentAudio(agentID, b.maxStreams, b.pingInterval, b.pingTimeout, b.holdGrace, b.logger)
		b.agents[agentID] = entry
	}
	afterAcceptHook := b.afterAcceptHook
	b.mu.Unlock()

	sess := newAudioSession(entry, entry.maxStreams, entry.pingInterval, entry.pingTimeout, entry.logger)
	var attached bool
	upgradeWriter := &audioUpgradeResponseWriter{
		ResponseWriter: w,
		onSwitchingProtocols: func() {
			var prev *audioSession
			prev, attached = entry.attach(sess)
			if prev != nil {
				prev.closeAsync(websocket.StatusNormalClosure, "superseded", true)
			}
		},
	}

	conn, err := websocket.Accept(upgradeWriter, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		if attached {
			entry.detach(sess, false)
		}
		sess.close(0, "", true)
		return
	}
	conn.SetReadLimit(audioWSReadLimit)

	if !attached {
		sess.close(0, "", true)
		_ = conn.Close(websocket.StatusGoingAway, "agent removed")
		return
	}
	if afterAcceptHook != nil {
		afterAcceptHook(agentID)
	}
	if !sess.bindConn(conn) {
		entry.detach(sess, false)
		return
	}
	deliberate := sess.run(r.Context(), conn)
	entry.detach(sess, deliberate)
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
	holdGrace    time.Duration
	logger       *slog.Logger

	nextStreamID atomic.Uint32

	// Strict lock order: agentAudio.mu -> audioStream.mu (never reversed).
	mu        sync.Mutex
	closed    bool
	listener  net.Listener
	addr      string
	session   *audioSession
	streams   map[uint32]*audioStream
	holding   bool
	holdTimer *time.Timer
	holdGen   uint64
}

func newAgentAudio(agentID string, maxStreams int, pingInterval, pingTimeout, holdGrace time.Duration, logger *slog.Logger) *agentAudio {
	if maxStreams <= 0 {
		maxStreams = AudioMaxStreams
	}
	if holdGrace <= 0 {
		holdGrace = audioDefaultHoldGrace
	}
	return &agentAudio{
		agentID:      agentID,
		maxStreams:   maxStreams,
		pingInterval: pingInterval,
		pingTimeout:  pingTimeout,
		holdGrace:    holdGrace,
		logger:       logger,
		streams:      make(map[uint32]*audioStream),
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

func (a *agentAudio) stopHoldTimerLocked() {
	a.holding = false
	a.holdGen++
	if a.holdTimer != nil {
		a.holdTimer.Stop()
		a.holdTimer = nil
	}
}

func (a *agentAudio) startHoldTimerLocked() {
	a.stopHoldTimerLocked()
	a.holding = true
	a.holdGen++
	gen := a.holdGen
	a.holdTimer = time.AfterFunc(a.holdGrace, func() {
		a.onHoldExpired(gen)
	})
}

func (a *agentAudio) takeAllStreamsLocked() []*audioStream {
	if len(a.streams) == 0 {
		return nil
	}
	streams := make([]*audioStream, 0, len(a.streams))
	for id, st := range a.streams {
		streams = append(streams, st)
		delete(a.streams, id)
	}
	return streams
}

func (a *agentAudio) onHoldExpired(gen uint64) {
	a.mu.Lock()
	if a.closed || !a.holding || a.holdGen != gen {
		a.mu.Unlock()
		return
	}
	a.holding = false
	a.holdTimer = nil
	streams := a.takeAllStreamsLocked()
	a.mu.Unlock()

	for _, st := range streams {
		st.abortLocal()
	}
}

func (a *agentAudio) attach(sess *audioSession) (*audioSession, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, false
	}
	a.stopHoldTimerLocked()
	prev := a.session
	a.session = sess

	if len(a.streams) > 0 {
		ids := make([]uint32, 0, len(a.streams))
		for id := range a.streams {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			a.streams[id].rebind(sess)
		}
	}
	return prev, true
}

func (a *agentAudio) detach(sess *audioSession, deliberate bool) {
	a.mu.Lock()
	if a.session != sess {
		a.mu.Unlock()
		return
	}
	a.session = nil
	if a.closed || deliberate || len(a.streams) == 0 {
		a.stopHoldTimerLocked()
		streams := a.takeAllStreamsLocked()
		a.mu.Unlock()
		for _, st := range streams {
			st.abortLocal()
		}
		return
	}

	var toAbort []*audioStream
	for id, st := range a.streams {
		if st.detachSession(sess) {
			delete(a.streams, id)
			toAbort = append(toAbort, st)
		}
	}
	if len(a.streams) > 0 {
		a.startHoldTimerLocked()
	} else {
		a.stopHoldTimerLocked()
	}
	a.mu.Unlock()

	for _, st := range toAbort {
		st.abortLocal()
	}
}

func (a *agentAudio) lookupStream(id uint32) *audioStream {
	a.mu.Lock()
	st := a.streams[id]
	a.mu.Unlock()
	return st
}

func (a *agentAudio) removeStream(id uint32, st *audioStream) {
	a.mu.Lock()
	if a.streams[id] == st {
		delete(a.streams, id)
	}
	if a.holding && len(a.streams) == 0 {
		a.stopHoldTimerLocked()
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
	a.stopHoldTimerLocked()
	ln := a.listener
	a.listener = nil
	a.addr = ""
	sess := a.session
	a.session = nil
	streams := a.takeAllStreamsLocked()
	a.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	if sess != nil {
		sess.closeAsync(websocket.StatusGoingAway, "agent removed", true)
	}
	for _, st := range streams {
		st.abortLocal()
	}
}

func (a *agentAudio) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		a.acceptTCP(conn)
	}
}

func (a *agentAudio) acceptTCP(conn net.Conn) {
	a.mu.Lock()
	if a.closed || (a.session == nil && !a.holding) || len(a.streams) >= a.maxStreams {
		a.mu.Unlock()
		// Fail fast when detached (and not in a reconnect hold window) so agy/arecord do not hang.
		_ = conn.Close()
		return
	}
	id := a.nextStreamID.Add(1)
	if id == 0 {
		id = a.nextStreamID.Add(1)
	}
	sess := a.session
	st := newAudioStream(id, conn, a, sess)
	a.streams[id] = st
	a.mu.Unlock()

	if sess != nil {
		if !sess.sendFrame(st.ctx, encodeAudioFrame(AudioFrameOpen, id, nil)) {
			if st.ctx.Err() != nil {
				return
			}
			// Session dropped or was superseded before OPEN could be sent; stay alive on hold/new session.
			st.clearSessionIf(sess)
		}
	}
	go st.readLoop()
	go st.writeLoop()
}

type audioSession struct {
	agent        *agentAudio
	pingInterval time.Duration
	pingTimeout  time.Duration
	logger       *slog.Logger

	ctx     context.Context
	cancel  context.CancelFunc
	writeCh chan []byte

	mu                  sync.Mutex
	conn                *websocket.Conn
	closed              bool
	localFailure        bool
	peerDeliberateClose bool
	closeCode           websocket.StatusCode
	closeReason         string
}

func newAudioSession(agent *agentAudio, maxStreams int, pingInterval, pingTimeout time.Duration, logger *slog.Logger) *audioSession {
	ctx, cancel := context.WithCancel(context.Background())
	queueCap := max(audioWriteQueueSize, 2*maxStreams+32)
	return &audioSession{
		agent:        agent,
		pingInterval: pingInterval,
		pingTimeout:  pingTimeout,
		logger:       logger,
		ctx:          ctx,
		cancel:       cancel,
		writeCh:      make(chan []byte, queueCap),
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

// run drives the WebSocket session until it closes and reports whether the peer
// initiated a deliberate normal hangup (1000 with reason != "reconnecting").
func (s *audioSession) run(reqCtx context.Context, conn *websocket.Conn) bool {
	go func() {
		select {
		case <-reqCtx.Done():
			s.closeAsync(websocket.StatusGoingAway, "request ended", true)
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

	readErr := s.readLoop(conn)

	s.mu.Lock()
	localFailure := s.localFailure
	peerDeliberate := s.peerDeliberateClose
	s.mu.Unlock()

	deliberate := peerDeliberate || (!localFailure && isDeliberateClientClose(readErr))
	var ce websocket.CloseError
	if deliberate || errors.As(readErr, &ce) {
		s.close(websocket.StatusNormalClosure, "", false)
	} else {
		s.close(0, "", true)
	}
	wg.Wait()
	return deliberate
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
				if isDeliberateClientClose(err) {
					s.mu.Lock()
					if !s.localFailure {
						s.peerDeliberateClose = true
					}
					s.mu.Unlock()
					s.closeAsync(websocket.StatusNormalClosure, "", false)
				} else {
					s.closeAsync(websocket.StatusGoingAway, "write failed", true)
				}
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
				s.closeAsync(websocket.StatusGoingAway, "ping timeout", true)
				return
			}
		}
	}
}

func (s *audioSession) readLoop(conn *websocket.Conn) error {
	for {
		msgType, raw, err := conn.Read(s.ctx)
		if err != nil {
			return err
		}
		if msgType != websocket.MessageBinary {
			continue
		}
		kind, streamID, payload, ok := decodeAudioFrame(raw)
		if !ok || streamID == 0 {
			continue
		}
		st := s.agent.lookupStream(streamID)
		if st == nil || st.activeSession() != s {
			continue
		}
		switch kind {
		case AudioFrameData:
			if len(payload) == 0 {
				continue
			}
			if len(payload) > AudioMaxPayload {
				st.abortAndResetFromSession(s, "frame exceeds maximum payload")
				continue
			}
			st.deliverData(s, payload)
		case AudioFrameClose:
			st.deliverClose(s)
		case AudioFrameReset:
			st.abortFromSession(s)
		}
	}
}

func (s *audioSession) enqueueRebindFrame(frame []byte) {
	select {
	case s.writeCh <- frame:
	case <-s.ctx.Done():
	default:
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

func (s *audioSession) beginClose(code websocket.StatusCode, reason string, localFailure bool) (*websocket.Conn, bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false
	}
	s.closed = true
	if localFailure {
		s.localFailure = true
	}
	s.closeCode = code
	s.closeReason = reason
	conn := s.conn
	s.mu.Unlock()
	return conn, true
}

func (s *audioSession) close(code websocket.StatusCode, reason string, localFailure bool) {
	conn, transitioned := s.beginClose(code, reason, localFailure)
	if !transitioned {
		return
	}
	closeWSConn(conn, code, reason)
	s.cancel()
}

func (s *audioSession) closeAsync(code websocket.StatusCode, reason string, localFailure bool) {
	conn, transitioned := s.beginClose(code, reason, localFailure)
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
	id    uint32
	tcp   net.Conn
	agent *agentAudio

	ctx    context.Context
	cancel context.CancelFunc

	// toTCP carries non-empty PCM/data slices and a nil sentinel for remote CloseWrite.
	// It is never closed, avoiding send-on-closed-channel races across live supersedes.
	toTCP chan []byte

	mu           sync.Mutex
	sess         *audioSession
	toTCPClosed  bool
	localClosed  bool
	remoteClosed bool
	aborted      bool

	// Protocol sniffing & JETSKI-AUDIO/1 speaker handshake state (guarded by mu).
	proto                 audioStreamProto
	helloBuf              []byte
	capturedHello         []byte
	harnessReplyForwarded bool
	absorbReply           bool
	replyBuf              []byte

	// Continuous 5-byte LE micwire frame tracker (valid when proto == protoJetskiSpeaker).
	frameHdr     [micwireHeaderLen]byte
	frameHdrLen  int
	frameRem     uint32
	resyncNeeded bool
}

func newAudioStream(id uint32, tcp net.Conn, agent *agentAudio, sess *audioSession) *audioStream {
	// Derive from context.Background() (agent/stream lifetime), never sess.ctx,
	// so unexpected WebSocket teardown keeps the TCP stream alive across hold grace.
	ctx, cancel := context.WithCancel(context.Background())
	return &audioStream{
		id:     id,
		tcp:    tcp,
		agent:  agent,
		sess:   sess,
		ctx:    ctx,
		cancel: cancel,
		toTCP:  make(chan []byte, audioStreamQueueSize),
	}
}

func (st *audioStream) activeSession() *audioSession {
	st.mu.Lock()
	sess := st.sess
	st.mu.Unlock()
	return sess
}

func (st *audioStream) clearSessionIf(sess *audioSession) {
	st.mu.Lock()
	if st.sess == sess {
		st.sess = nil
	}
	if st.proto == protoJetskiSpeaker && (st.frameHdrLen > 0 || st.frameRem > 0) {
		st.resyncNeeded = true
	}
	st.mu.Unlock()
}

// detachSession detaches st from sess during an unexpected WebSocket drop.
// Returns true if the stream is already half-closed locally or aborted and should be torn down immediately.
func (st *audioStream) detachSession(sess *audioSession) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sess == sess {
		st.sess = nil
	}
	if st.aborted || st.localClosed {
		return true
	}
	if st.proto == protoJetskiSpeaker && (st.frameHdrLen > 0 || st.frameRem > 0) {
		st.resyncNeeded = true
	}
	return false
}

// rebind atomically binds st to newSess and enqueues OPEN + any captured/partial speaker hello
// onto newSess.writeCh before publishing st.sess so no live DATA/CLOSE frame can overtake them.
func (st *audioStream) rebind(newSess *audioSession) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.aborted || st.localClosed {
		return
	}
	if st.proto == protoJetskiSpeaker {
		st.resyncNeeded = st.frameHdrLen > 0 || st.frameRem > 0
		st.absorbReply = st.harnessReplyForwarded
	} else {
		st.resyncNeeded = false
		st.absorbReply = false
	}
	st.replyBuf = nil

	newSess.enqueueRebindFrame(encodeAudioFrame(AudioFrameOpen, st.id, nil))
	switch st.proto {
	case protoJetskiSpeaker:
		if len(st.capturedHello) > 0 {
			newSess.enqueueRebindFrame(encodeAudioFrame(AudioFrameData, st.id, st.capturedHello))
		}
	case protoPendingHello:
		if len(st.helloBuf) > 0 {
			newSess.enqueueRebindFrame(encodeAudioFrame(AudioFrameData, st.id, st.helloBuf))
		}
	}
	st.sess = newSess
}

func (st *audioStream) fallbackToRawLocked() {
	st.proto = protoRaw
	st.helloBuf = nil
	st.frameHdrLen = 0
	st.frameRem = 0
	st.resyncNeeded = false
}

func (st *audioStream) advanceMicwireLocked(data []byte) {
	off := 0
	for off < len(data) {
		if st.frameRem > 0 {
			skip := len(data) - off
			if uint64(skip) > uint64(st.frameRem) {
				skip = int(st.frameRem)
			}
			off += skip
			st.frameRem -= uint32(skip)
			continue
		}
		if st.frameHdrLen > 0 {
			need := micwireHeaderLen - st.frameHdrLen
			take := min(need, len(data)-off)
			copy(st.frameHdr[st.frameHdrLen:], data[off:off+take])
			st.frameHdrLen += take
			off += take
			if st.frameHdrLen < micwireHeaderLen {
				return
			}
			ft := st.frameHdr[0]
			fl := binary.LittleEndian.Uint32(st.frameHdr[1:micwireHeaderLen])
			st.frameHdrLen = 0
			if !validMicwireHeader(ft, fl) {
				st.fallbackToRawLocked()
				return
			}
			st.frameRem = fl
			continue
		}
		if len(data)-off < micwireHeaderLen {
			copy(st.frameHdr[:], data[off:])
			st.frameHdrLen = len(data) - off
			return
		}
		ft := data[off]
		fl := binary.LittleEndian.Uint32(data[off+1 : off+micwireHeaderLen])
		off += micwireHeaderLen
		if !validMicwireHeader(ft, fl) {
			st.fallbackToRawLocked()
			return
		}
		st.frameRem = fl
	}
}

func (st *audioStream) processMicwireLocked(data []byte, attached bool) []byte {
	if !attached {
		st.advanceMicwireLocked(data)
		if st.proto == protoJetskiSpeaker && (st.frameHdrLen > 0 || st.frameRem > 0) {
			st.resyncNeeded = true
		} else {
			st.resyncNeeded = false
		}
		return nil
	}

	if !st.resyncNeeded {
		st.advanceMicwireLocked(data)
		return append([]byte(nil), data...)
	}

	off := 0
	for off < len(data) && st.resyncNeeded {
		if st.frameHdrLen == 0 && st.frameRem == 0 {
			st.resyncNeeded = false
			break
		}
		if st.frameHdrLen > 0 {
			need := micwireHeaderLen - st.frameHdrLen
			take := min(need, len(data)-off)
			copy(st.frameHdr[st.frameHdrLen:], data[off:off+take])
			st.frameHdrLen += take
			off += take
			if st.frameHdrLen < micwireHeaderLen {
				return nil
			}
			ft := st.frameHdr[0]
			fl := binary.LittleEndian.Uint32(st.frameHdr[1:micwireHeaderLen])
			st.frameHdrLen = 0
			if !validMicwireHeader(ft, fl) {
				st.fallbackToRawLocked()
				if off < len(data) {
					return append([]byte(nil), data[off:]...)
				}
				return nil
			}
			st.frameRem = fl
			if st.frameRem == 0 {
				st.resyncNeeded = false
				break
			}
			continue
		}
		skip := len(data) - off
		if uint64(skip) > uint64(st.frameRem) {
			skip = int(st.frameRem)
		}
		off += skip
		st.frameRem -= uint32(skip)
		if st.frameRem == 0 {
			st.resyncNeeded = false
			break
		}
	}

	if st.resyncNeeded || off >= len(data) {
		return nil
	}
	rest := data[off:]
	st.advanceMicwireLocked(rest)
	return append([]byte(nil), rest...)
}

func (st *audioStream) processOutboundLocked(chunk []byte) (*audioSession, []byte) {
	sess := st.sess
	attached := sess != nil

	switch st.proto {
	case protoUnknown, protoPendingHello:
		for i, b := range chunk {
			pos := len(st.helloBuf) + i
			if pos < len(jetskiAudioPrefix) {
				if b != jetskiAudioPrefix[pos] {
					st.fallbackToRawLocked()
					if !attached {
						return nil, nil
					}
					return sess, append([]byte(nil), chunk...)
				}
				continue
			}
			if pos >= jetskiAudioMaxLineLen {
				st.fallbackToRawLocked()
				if !attached {
					return nil, nil
				}
				return sess, append([]byte(nil), chunk...)
			}
			if b == '\n' {
				st.capturedHello = make([]byte, 0, len(st.helloBuf)+i+1)
				st.capturedHello = append(st.capturedHello, st.helloBuf...)
				st.capturedHello = append(st.capturedHello, chunk[:i+1]...)
				st.helloBuf = nil
				st.proto = protoJetskiSpeaker
				rest := chunk[i+1:]
				if len(rest) > 0 {
					if !attached {
						st.processMicwireLocked(rest, false)
					} else {
						st.advanceMicwireLocked(rest)
					}
				}
				if !attached {
					return nil, nil
				}
				return sess, append([]byte(nil), chunk...)
			}
		}
		if len(st.helloBuf)+len(chunk) >= jetskiAudioMaxLineLen {
			st.fallbackToRawLocked()
			if !attached {
				return nil, nil
			}
			return sess, append([]byte(nil), chunk...)
		}
		st.proto = protoPendingHello
		st.helloBuf = append(st.helloBuf, chunk...)
		if !attached {
			return nil, nil
		}
		return sess, append([]byte(nil), chunk...)

	case protoJetskiSpeaker:
		toSend := st.processMicwireLocked(chunk, attached)
		return sess, toSend

	default:
		if !attached {
			return nil, nil
		}
		return sess, append([]byte(nil), chunk...)
	}
}

func (st *audioStream) deliverData(sess *audioSession, payload []byte) {
	st.mu.Lock()
	if st.sess != sess || st.aborted || st.toTCPClosed {
		st.mu.Unlock()
		return
	}

	var toForward []byte
	abort := false

	if st.absorbReply {
		if idx := bytes.IndexByte(payload, '\n'); idx < 0 {
			if len(st.replyBuf)+len(payload) > jetskiAudioMaxLineLen {
				abort = true
			} else {
				st.replyBuf = append(st.replyBuf, payload...)
			}
		} else if len(st.replyBuf)+idx+1 > jetskiAudioMaxLineLen {
			abort = true
		} else {
			line := make([]byte, 0, len(st.replyBuf)+idx+1)
			line = append(line, st.replyBuf...)
			line = append(line, payload[:idx+1]...)
			st.replyBuf = nil
			if strings.TrimSpace(string(line)) != jetskiAudioOK {
				abort = true
			} else {
				st.absorbReply = false
				if trailing := payload[idx+1:]; len(trailing) > 0 {
					toForward = append([]byte(nil), trailing...)
				}
			}
		}
	} else {
		if st.proto == protoJetskiSpeaker && !st.harnessReplyForwarded {
			if idx := bytes.IndexByte(payload, '\n'); idx < 0 {
				if len(st.replyBuf)+len(payload) <= jetskiAudioMaxLineLen {
					st.replyBuf = append(st.replyBuf, payload...)
				} else {
					st.replyBuf = nil
				}
			} else {
				if len(st.replyBuf)+idx+1 <= jetskiAudioMaxLineLen {
					line := make([]byte, 0, len(st.replyBuf)+idx+1)
					line = append(line, st.replyBuf...)
					line = append(line, payload[:idx+1]...)
					if strings.TrimSpace(string(line)) == jetskiAudioOK {
						st.harnessReplyForwarded = true
					}
				}
				st.replyBuf = nil
			}
		}
		toForward = append([]byte(nil), payload...)
	}
	st.mu.Unlock()

	if abort {
		st.abortLocal()
		return
	}
	if len(toForward) == 0 {
		return
	}
	select {
	case st.toTCP <- toForward:
	case <-st.ctx.Done():
	}
}

func (st *audioStream) deliverClose(sess *audioSession) {
	st.mu.Lock()
	if st.sess != sess || st.aborted || st.toTCPClosed {
		st.mu.Unlock()
		return
	}
	st.toTCPClosed = true
	st.mu.Unlock()

	select {
	case st.toTCP <- nil:
	case <-st.ctx.Done():
	}
}

func (st *audioStream) readLoop() {
	buf := make([]byte, AudioMaxPayload)
	for {
		n, err := st.tcp.Read(buf)
		if n > 0 {
			st.mu.Lock()
			sess, toSend := st.processOutboundLocked(buf[:n])
			st.mu.Unlock()
			if sess != nil && len(toSend) > 0 {
				if !sess.sendFrame(st.ctx, encodeAudioFrame(AudioFrameData, st.id, toSend)) {
					if st.ctx.Err() != nil {
						return
					}
					// WebSocket closed unexpectedly; detach from dead session and keep draining on hold.
					st.clearSessionIf(sess)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				sess := st.activeSession()
				if sess == nil {
					st.abortLocal()
					return
				}
				if !sess.sendFrame(st.ctx, encodeAudioFrame(AudioFrameClose, st.id, nil)) {
					st.abortLocal()
					return
				}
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
		case chunk := <-st.toTCP:
			if len(chunk) == 0 {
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
	st.sess = nil
	st.mu.Unlock()
	if already {
		return
	}
	st.cleanup()
}

func (st *audioStream) abortFromSession(sess *audioSession) {
	st.mu.Lock()
	if st.sess != sess || st.aborted {
		st.mu.Unlock()
		return
	}
	st.aborted = true
	st.sess = nil
	st.mu.Unlock()
	st.cleanup()
}

func (st *audioStream) abortAndReset(reason string) {
	st.mu.Lock()
	already := st.aborted
	st.aborted = true
	sess := st.sess
	st.sess = nil
	st.mu.Unlock()
	if already {
		return
	}
	if sess != nil {
		if len(reason) > audioMaxResetReason {
			reason = reason[:audioMaxResetReason]
		}
		sess.trySendFrame(encodeAudioFrame(AudioFrameReset, st.id, []byte(reason)))
	}
	st.cleanup()
}

func (st *audioStream) abortAndResetFromSession(sess *audioSession, reason string) {
	st.mu.Lock()
	if st.sess != sess || st.aborted {
		st.mu.Unlock()
		return
	}
	st.aborted = true
	st.sess = nil
	st.mu.Unlock()
	if len(reason) > audioMaxResetReason {
		reason = reason[:audioMaxResetReason]
	}
	sess.trySendFrame(encodeAudioFrame(AudioFrameReset, st.id, []byte(reason)))
	st.cleanup()
}

func (st *audioStream) cleanup() {
	st.cancel()
	_ = st.tcp.Close()
	st.agent.removeStream(st.id, st)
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
