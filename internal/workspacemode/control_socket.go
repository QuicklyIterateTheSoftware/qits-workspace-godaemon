package workspacemode

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/dial"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/tunnel"
)

// ControlSocketHandlers holds the callbacks ControlSocket invokes on inbound
// frames, connects, and disconnects.
type ControlSocketHandlers struct {
	WorkspaceID  string
	RepoID       string
	BuildVersion string
	BuildTime    string
	LocalAPIAddr func() string
	ConfigState  func() ConfigState
	Describe     func() WorkspaceInfo
	OnPullBranch func(branch string)
	// OnResync, OnShipConnect and OnQueueEmpty are called by the goroutines that read and write the socket, in
	// the order things happen there. So they must not wait.
	OnResync      func(resync TranscriptResync)
	OnUsageLimit  func(limit AgentUsageLimit)
	OnReportHooks func()
	OnShipConnect func()
	OnQueueEmpty  func()
	OnRunCommand  func(cmd RunCommand, emit func(Message))
	Spans         *telemetry.Spans
}

// ControlSocket manages the persistent outbound WebSocket control connection
// (CapabilityVersion = 15) and reverse HTTP tunnel manager.
//
// 1:1 port of Java's ControlSocket's framing, sticky buffering, and dispatch.
type ControlSocket struct {
	cfg      Config
	handlers ControlSocketHandlers
	client   *dial.Client
	tunnels  *tunnel.Manager
	logger   *slog.Logger

	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	// checkoutResult is the last Provisioned or ProvisionFailed frame passed to
	// Send, nil before there is one.
	checkoutResult []byte
	// connectedAt is when the last connection began.
	connectedAt time.Time
}

// NewControlSocket constructs a ControlSocket wired to dial.Client and tunnel.Manager.
func NewControlSocket(cfg Config, handlers ControlSocketHandlers, logger *slog.Logger) *ControlSocket {
	if logger == nil {
		logger = slog.Default()
	}
	if handlers.Describe == nil {
		handlers.Describe = func() WorkspaceInfo {
			return DescribeWorkspace(cfg.WorkspaceID, cfg.RepoID, "", "")
		}
	}
	if handlers.OnRunCommand == nil {
		handlers.OnRunCommand = ExecuteRunCommand
	}
	cs := &ControlSocket{
		cfg:      cfg,
		handlers: handlers,
		logger:   logger,
	}
	cs.tunnels = tunnel.New(tunnel.Config{
		ControlURL: cfg.URL,
		Token:      cfg.Token,
		Logger:     logger,
	})
	hbInterval := time.Duration(cfg.HeartbeatIntervalMS) * time.Millisecond
	if cfg.HeartbeatIntervalMS <= 0 {
		hbInterval = 0
	}
	maxBackoff := time.Duration(cfg.ReconnectMaxBackoffMS) * time.Millisecond
	if maxBackoff <= 0 {
		maxBackoff = dial.DefaultMaxBackoff
	}
	cs.client = dial.New(dial.Config{
		URL:               cfg.URL,
		Token:             cfg.Token,
		HeartbeatInterval: hbInterval,
		MaxBackoff:        maxBackoff,
		BootDialCap:       dial.DefaultBootDialCap,
		Logger:            logger,
		Spans:             handlers.Spans,
		IsSticky:          isStickyFrame,
		OnConnect:         cs.onConnect,
		OnMessage:         cs.onMessage,
		OnDisconnect: func(err error) {
			logger.Debug("workspace-daemon control socket closed; reconnecting", "err", err)
		},
		OnQueueEmpty:   handlers.OnQueueEmpty,
		BuildHeartbeat: cs.buildHeartbeat,
	})
	return cs
}

// isStickyFrame matches Java ControlSocket.send's terminal frame classification:
// Provisioned, ProvisionFailed, AgentBranchPushed, AgentHarnessExit, and killed
// AgentActivity (exitCode != nil) are never dropped and survive reconnects.
// So is AgentPushRefused, which Java does not have.
func isStickyFrame(raw []byte) bool {
	msg, err := Decode(raw)
	if err != nil {
		return false
	}
	switch m := msg.(type) {
	case Provisioned, ProvisionFailed, AgentBranchPushed, AgentPushRefused, AgentHarnessExit:
		return true
	case AgentActivity:
		return m.ExitCode != nil
	default:
		return false
	}
}

// Start begins dialing the control socket in a background goroutine.
func (cs *ControlSocket) Start(ctx context.Context) {
	cs.mu.Lock()
	if cs.cancel != nil {
		cs.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	cs.ctx = runCtx
	cs.cancel = cancel
	cs.mu.Unlock()
	cs.client.Start(runCtx)
}

// Send encodes msg and enqueues it on the control socket (sticky frames preserved).
func (cs *ControlSocket) Send(msg Message) {
	raw, err := Encode(msg)
	if err != nil {
		cs.logger.Warn("workspace-daemon failed to encode outbound frame", "reason", daemonlog.BadFrame, "type", msg.Type(), "err", err)
		return
	}
	switch msg.(type) {
	case Provisioned, ProvisionFailed:
		// Remembered before it is enqueued, so that no connection can miss it.
		cs.mu.Lock()
		cs.checkoutResult = raw
		cs.mu.Unlock()
	}
	cs.client.Send(raw)
}

// SendIfConnected encodes msg and writes it only when the socket is connected and
// below QueueCap (never buffered across disconnects).
func (cs *ControlSocket) SendIfConnected(msg Message) bool {
	raw, err := Encode(msg)
	if err != nil {
		cs.logger.Warn("workspace-daemon failed to encode frame", "reason", daemonlog.BadFrame, "type", msg.Type(), "err", err)
		return false
	}
	return cs.client.SendIfConnected(raw)
}

// Connected reports whether the control socket is currently connected.
func (cs *ControlSocket) Connected() bool {
	return cs.client.Connected()
}

// Link reports whether the control socket is connected, and since when.
func (cs *ControlSocket) Link() (up bool, since time.Time) {
	up = cs.client.Connected() // before the time, which is noted first
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return up, cs.connectedAt
}

// QueueLen is the number of frames that wait to be written.
func (cs *ControlSocket) QueueLen() int {
	return cs.client.QueueLen()
}

// TunnelManager returns the underlying reverse tunnel Manager.
func (cs *ControlSocket) TunnelManager() *tunnel.Manager {
	return cs.tunnels
}

// Close closes all active tunnels and stops the control WebSocket client.
func (cs *ControlSocket) Close() {
	cs.mu.Lock()
	cancel := cs.cancel
	cs.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cs.tunnels != nil {
		cs.tunnels.CloseAll()
	}
	if cs.client != nil {
		_ = cs.client.Close()
	}
}

func (cs *ControlSocket) onConnect(_ context.Context, send dial.SendFunc) {
	var versionPtr, buildTimePtr *string
	if cs.handlers.BuildVersion != "" {
		versionPtr = S(cs.handlers.BuildVersion)
	}
	if cs.handlers.BuildTime != "" {
		buildTimePtr = S(cs.handlers.BuildTime)
	}
	hello := Hello{
		WorkspaceID:       S(cs.handlers.WorkspaceID),
		RepoID:            S(cs.handlers.RepoID),
		CapabilityVersion: CapabilityVersion,
		DaemonVersion:     versionPtr,
		DaemonBuildTime:   buildTimePtr,
	}
	if raw, err := Encode(hello); err == nil {
		if err := send(raw); err != nil {
			cs.logger.Warn("failed to send hello frame", "reason", daemonlog.Because(err, daemonlog.ConnectionFailed), "err", err)
			return
		}
	}
	// The checkout result is repeated on every connection (qits-5490): a written
	// frame is still lost when the receiver was not waiting for it or the
	// connection died, and the sticky queue only retries a failed write.
	cs.mu.Lock()
	cs.connectedAt = time.Now()
	result := cs.checkoutResult
	cs.mu.Unlock()
	if result != nil {
		if err := send(result); err != nil {
			cs.logger.Warn("failed to send checkout result frame", "reason", daemonlog.Because(err, daemonlog.ConnectionFailed), "err", err)
			return
		}
	}
	logLine := DaemonLog{
		Level:   S("INFO"),
		Message: S(fmt.Sprintf("workspace-daemon online for workspace %s", cs.handlers.WorkspaceID)),
	}
	if raw, err := Encode(logLine); err == nil {
		_ = send(raw)
	}
	if cs.handlers.OnReportHooks != nil {
		go cs.handlers.OnReportHooks()
	}
	if cs.handlers.OnShipConnect != nil {
		// Not in a goroutine: the answers of this connection come after it.
		cs.handlers.OnShipConnect()
	}
	cs.logger.Info("workspace-daemon control socket established", "workspaceId", cs.handlers.WorkspaceID)
}

func (cs *ControlSocket) buildHeartbeat() []byte {
	raw, err := Encode(Heartbeat{WorkspaceID: S(cs.handlers.WorkspaceID)})
	if err != nil {
		return nil
	}
	return raw
}

func (cs *ControlSocket) onMessage(raw []byte) {
	msg, err := Decode(raw)
	if err != nil {
		cs.logger.Debug("workspace-daemon dropped undecodable control frame", "err", err)
		return
	}
	switch m := msg.(type) {
	case Ack:
		cs.logger.Debug("workspace-daemon received ack")
	case RunCommand:
		go cs.handlers.OnRunCommand(m, cs.Send)
	case Describe:
		go cs.Send(cs.handlers.Describe())
	case DescribeConfig:
		go func() {
			var state ConfigState
			if cs.handlers.ConfigState != nil {
				state = cs.handlers.ConfigState()
			} else {
				state = ConfigState{ConfigJSON: EmptyConfigJSON()}
			}
			cs.Send(ConfigView{
				WorkspaceID:   S(cs.handlers.WorkspaceID),
				CorrelationID: m.CorrelationID,
				ConfigJSON:    S(state.ConfigJSON),
				Warning:       state.Warning,
			})
		}()
	case PullBranch:
		if cs.handlers.OnPullBranch != nil {
			cs.handlers.OnPullBranch(V(m.Branch))
		} else {
			cs.logger.Debug("pullBranch received before base clone is ready", "branch", V(m.Branch))
		}
	case OpenStream:
		if m.Target != "" && m.Target != TargetAPI {
			cs.logger.Warn("refusing openStream with unknown target", "reason", daemonlog.StreamRefused, "target", m.Target)
			return
		}
		localAddr := ""
		if cs.handlers.LocalAPIAddr != nil {
			localAddr = cs.handlers.LocalAPIAddr()
		}
		if localAddr == "" {
			cs.logger.Debug("openStream ignored: local API address not ready", "nonce", V(m.Nonce))
			return
		}
		cs.mu.Lock()
		ctx := cs.ctx
		cs.mu.Unlock()
		if ctx == nil {
			ctx = context.Background()
		}
		if err := cs.tunnels.Open(ctx, V(m.Nonce), V(m.Path), localAddr); err != nil {
			cs.logger.Warn("openStream failed", "reason", daemonlog.StreamRefused, "nonce", V(m.Nonce), "path", V(m.Path), "err", err)
		}
	case TranscriptResync:
		if cs.handlers.OnResync != nil {
			// Not in a goroutine: the shipper needs the answers in their order. It takes them without waiting.
			cs.handlers.OnResync(m)
		}
	case AgentUsageLimit:
		if cs.handlers.OnUsageLimit != nil {
			go cs.handlers.OnUsageLimit(m)
		}
	default:
		cs.logger.Debug("workspace-daemon received unhandled control frame", "type", msg.Type())
	}
}
