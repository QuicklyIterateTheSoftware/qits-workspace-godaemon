package projectmode

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/dial"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/tunnel"
)

const (
	runCmdBufferSize   = 4096
	describeGitTimeout = 10 * time.Second
)

// ControlSocketConfig configures a ControlSocket.
type ControlSocketConfig struct {
	URL                 string
	Token               string
	ProjectID           string
	RepoName            string
	BuildVersion        string
	BuildTime           string
	HeartbeatInterval   time.Duration
	ReconnectMaxBackoff time.Duration
	// APIPort is the loopback port targeted by OpenStream reverse tunnels.
	APIPort int
	// APIPortFunc overrides APIPort dynamically when non-nil (useful for ephemeral test ports).
	APIPortFunc func() int
	// WorkspaceDir is used by the default ProjectDescriber (defaults to DefaultWorkspaceDir).
	WorkspaceDir string

	Logger *slog.Logger

	// Optional collaborators wired into connect/dispatch paths.
	Hooks       *HookWebhook
	Sessions    *SessionKeeper
	Credentials *SessionCredentialStore
	OnSessions  func(Sessions)
	OnConnect   func()

	// Injectable execution seams for tests.
	Describe   func(projectID, repoName string) ProjectInfo
	RunCommand func(cmd RunCommand, emit func(Message))
}

// ControlSocket manages the persistent outbound WebSocket to qits-projects,
// dispatching RunCommand, Describe, OpenStream, SessionCredentials, and Sessions frames,
// and replaying hook activity and session reports on reconnect.
//
// 1:1 port of qits-projects-daemon ControlSocket.java.
type ControlSocket struct {
	cfg          ControlSocketConfig
	logger       *slog.Logger
	client       *dial.Client
	tunnelMgr    *tunnel.Manager
	workspaceDir string

	mu           sync.RWMutex
	lastSessions *Sessions
	runCtx       context.Context
	runCancel    context.CancelFunc
	workers      sync.WaitGroup
}

// NewControlSocket constructs a ControlSocket with dial.Client and tunnel.Manager wired.
func NewControlSocket(cfg ControlSocketConfig) *ControlSocket {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.WorkspaceDir == "" {
		cfg.WorkspaceDir = DefaultWorkspaceDir
	}
	if cfg.Describe == nil {
		wsDir := cfg.WorkspaceDir
		cfg.Describe = func(projectID, repoName string) ProjectInfo {
			return DescribeProjectIn(wsDir, projectID, repoName)
		}
	}
	if cfg.RunCommand == nil {
		cfg.RunCommand = ExecuteRunCommand
	}

	cs := &ControlSocket{
		cfg:          cfg,
		logger:       logger,
		workspaceDir: cfg.WorkspaceDir,
		tunnelMgr: tunnel.New(tunnel.Config{
			ControlURL: cfg.URL,
			Token:      strings.TrimSpace(cfg.Token),
			Logger:     logger,
		}),
	}

	cs.client = dial.New(dial.Config{
		URL:               cfg.URL,
		Token:             strings.TrimSpace(cfg.Token),
		HeartbeatInterval: cfg.HeartbeatInterval,
		MaxBackoff:        cfg.ReconnectMaxBackoff,
		Logger:            logger,
		IsSticky:          isStickyEncodedFrame,
		OnConnect:         cs.onConnect,
		OnMessage:         cs.HandleFrame,
		OnDisconnect: func(err error) {
			logger.Debug("projects-daemon control socket closed; reconnecting", "err", err)
		},
		BuildHeartbeat: func() []byte {
			data, err := Encode(Heartbeat{ProjectID: cfg.ProjectID})
			if err != nil {
				return nil
			}
			return data
		},
	})
	return cs
}

// Hello returns the Hello frame announced on every connect (CapabilityVersion = 4).
func (c *ControlSocket) Hello() Hello {
	return Hello{
		ProjectID:         c.cfg.ProjectID,
		RepoName:          c.cfg.RepoName,
		CapabilityVersion: CapabilityVersion,
		DaemonVersion:     optString(c.cfg.BuildVersion),
		DaemonBuildTime:   optString(c.cfg.BuildTime),
	}
}

// Start launches the control socket reconnect loop in the background.
func (c *ControlSocket) Start(ctx context.Context) {
	c.mu.Lock()
	if c.runCancel == nil {
		c.runCtx, c.runCancel = context.WithCancel(ctx)
	}
	runCtx := c.runCtx
	c.mu.Unlock()
	c.client.Start(runCtx)
}

// Run blocks executing the control socket loop until ctx is canceled or Close is called.
func (c *ControlSocket) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.runCancel == nil {
		c.runCtx, c.runCancel = context.WithCancel(ctx)
	}
	runCtx := c.runCtx
	c.mu.Unlock()
	return c.client.Run(runCtx)
}

// Close closes the dial client, terminates active reverse tunnels, and waits for in-flight workers.
func (c *ControlSocket) Close() error {
	c.mu.Lock()
	cancel := c.runCancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.tunnelMgr.CloseAll()
	err := c.client.Close()
	c.workers.Wait()
	return err
}

// Connected reports whether the control socket currently has an active connection.
func (c *ControlSocket) Connected() bool {
	return c.client.Connected()
}

// DialClient returns the underlying dial.Client.
func (c *ControlSocket) DialClient() *dial.Client {
	return c.client
}

// Tunnel returns the underlying reverse tunnel.Manager.
func (c *ControlSocket) Tunnel() *tunnel.Manager {
	return c.tunnelMgr
}

// LastSessions returns a copy of the most recently received Sessions frame, or nil.
func (c *ControlSocket) LastSessions() *Sessions {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastSessions == nil {
		return nil
	}
	cp := Sessions{Sessions: append([]Session(nil), c.lastSessions.Sessions...)}
	return &cp
}

// Send encodes msg and queues it on the control socket.
// Provisioned and ProvisionFailed are automatically sent sticky so they never drop.
func (c *ControlSocket) Send(msg Message) {
	if msg == nil {
		return
	}
	switch msg.(type) {
	case Provisioned, ProvisionFailed:
		c.SendSticky(msg)
		return
	}
	data, err := Encode(msg)
	if err != nil {
		c.logger.Debug("projects-daemon failed to encode outbound frame", "type", msg.MessageType(), "err", err)
		return
	}
	c.client.Send(data)
}

// SendSticky encodes msg and enqueues it as a sticky frame retained across reconnects.
func (c *ControlSocket) SendSticky(msg Message) {
	if msg == nil {
		return
	}
	data, err := Encode(msg)
	if err != nil {
		c.logger.Debug("projects-daemon failed to encode sticky outbound frame", "type", msg.MessageType(), "err", err)
		return
	}
	c.client.SendSticky(data)
}

// HandleFrame decodes and dispatches one inbound JSON control frame from qits.
func (c *ControlSocket) HandleFrame(raw []byte) {
	msg, err := Decode(raw)
	if err != nil {
		c.logger.Debug("projects-daemon dropped an undecodable frame", "err", err)
		return
	}
	switch m := msg.(type) {
	case Ack:
		c.logger.Debug("projects-daemon received ack")
	case RunCommand:
		c.workers.Add(1)
		go func() {
			defer c.workers.Done()
			c.cfg.RunCommand(m, c.Send)
		}()
	case Describe:
		c.workers.Add(1)
		go func() {
			defer c.workers.Done()
			c.Send(c.cfg.Describe(c.cfg.ProjectID, c.cfg.RepoName))
		}()
	case OpenStream:
		port := c.apiPort()
		if port <= 0 {
			c.logger.Warn("projects-daemon refused openStream: no API port configured", "reason", daemonlog.NotConfigured, "nonce", m.Nonce)
			return
		}
		ctx := c.activeContext()
		localAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		if err := c.tunnelMgr.Open(ctx, m.Nonce, m.Path, localAddr); err != nil {
			c.logger.Warn("projects-daemon failed to open stream tunnel", "reason", daemonlog.StreamRefused, "nonce", m.Nonce, "path", m.Path, "err", err)
		}
	case SessionCredentials:
		if c.cfg.Credentials != nil {
			c.cfg.Credentials.Replace(m)
		}
	case Sessions:
		cp := Sessions{Sessions: append([]Session(nil), m.Sessions...)}
		c.mu.Lock()
		c.lastSessions = &cp
		c.mu.Unlock()
		if c.cfg.Sessions != nil {
			c.cfg.Sessions.Apply(m)
		}
		if c.cfg.OnSessions != nil {
			c.cfg.OnSessions(m)
		}
	default:
		c.logger.Debug("projects-daemon received informational frame", "type", msg.MessageType())
	}
}

func (c *ControlSocket) onConnect(_ context.Context, send dial.SendFunc) {
	if data, err := Encode(c.Hello()); err == nil {
		_ = send(data)
	}
	if data, err := Encode(DaemonLog{Level: "INFO", Message: "projects-daemon online for project " + c.cfg.ProjectID}); err == nil {
		_ = send(data)
	}
	if c.cfg.Credentials != nil {
		c.cfg.Credentials.ConnectionOpened()
	}
	if c.cfg.Hooks != nil {
		c.cfg.Hooks.ReportCurrent()
	}
	if c.cfg.Sessions != nil {
		c.cfg.Sessions.ReportCurrent()
	}
	if c.cfg.OnConnect != nil {
		c.cfg.OnConnect()
	}
	c.logger.Info("projects-daemon control socket established", "projectId", c.cfg.ProjectID)
}

func (c *ControlSocket) apiPort() int {
	if c.cfg.APIPortFunc != nil {
		return c.cfg.APIPortFunc()
	}
	return c.cfg.APIPort
}

func (c *ControlSocket) activeContext() context.Context {
	c.mu.RLock()
	ctx := c.runCtx
	c.mu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isStickyEncodedFrame(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"type":"`+TypeProvisioned+`"`)) ||
		bytes.Contains(raw, []byte(`"type":"`+TypeProvisionFailed+`"`))
}

// --- CommandExecutor & ProjectDescriber (CommandExecutor.java, ProjectDescriber.java) ---

// ExecuteRunCommand runs cmd in a child process with daemon secrets scrubbed, streaming
// stdout/stderr CommandChunks and always terminating with exactly one CommandExit.
func ExecuteRunCommand(command RunCommand, emit func(Message)) {
	if emit == nil {
		emit = func(Message) {}
	}
	corrID := command.CorrelationID
	if len(command.Argv) == 0 {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: "empty argv"})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}

	cmd := exec.Command(command.Argv[0], command.Argv[1:]...)
	if command.Cwd != nil && strings.TrimSpace(*command.Cwd) != "" {
		cmd.Dir = *command.Cwd
	}
	// Scrub all daemon secrets (including QITS_TOKEN) before applying explicit command env.
	cmd.Env = secrets.ChildEnv(os.Environ(), command.Env, true)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: err.Error()})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: err.Error()})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}
	if err := cmd.Start(); err != nil {
		emit(CommandChunk{CorrelationID: corrID, Stream: StreamStderr, Text: err.Error()})
		emit(CommandExit{CorrelationID: corrID, ExitCode: 127})
		return
	}

	var emitMu sync.Mutex
	safeEmit := func(msg Message) {
		emitMu.Lock()
		defer emitMu.Unlock()
		emit(msg)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		pumpRunCmd(stderr, corrID, StreamStderr, safeEmit)
	}()
	pumpRunCmd(stdout, corrID, StreamStdout, safeEmit)
	wg.Wait()

	exitCode := 0
	if err := cmd.Wait(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 127
		}
	}
	safeEmit(CommandExit{CorrelationID: corrID, ExitCode: exitCode})
}

func pumpRunCmd(r io.Reader, corrID string, stream Stream, emit func(Message)) {
	buf := make([]byte, runCmdBufferSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			emit(CommandChunk{CorrelationID: corrID, Stream: stream, Text: string(buf[:n])})
		}
		if err != nil {
			return
		}
	}
}

// DescribeProjectIn answers a Describe request from git status --porcelain=v2 --branch in dir.
func DescribeProjectIn(dir, projectID, repoName string) ProjectInfo {
	return ParseProjectStatus(projectID, repoName, captureGit(dir, "git", "status", "--porcelain=v2", "--branch"))
}

// HeadIn returns the current git HEAD of dir, or "" if unreadable.
func HeadIn(dir string) string {
	return strings.TrimSpace(captureGit(dir, "git", "rev-parse", "HEAD"))
}

// ParseProjectStatus parses git status --porcelain=v2 --branch output into a ProjectInfo.
func ParseProjectStatus(projectID, repoName, statusV2 string) ProjectInfo {
	head := ""
	dirty := false
	for _, line := range strings.Split(statusV2, "\n") {
		if strings.HasPrefix(line, "# branch.oid ") {
			oid := strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			if oid == "(initial)" {
				head = ""
			} else {
				head = oid
			}
		} else if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "#") {
			dirty = true
		}
	}
	return ProjectInfo{
		ProjectID: projectID,
		RepoName:  repoName,
		Head:      head,
		Dirty:     dirty,
	}
}

func captureGit(dir string, argv ...string) string {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), describeGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = secrets.ScrubDaemon(os.Environ())
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return ""
	}
	return stdout.String()
}
