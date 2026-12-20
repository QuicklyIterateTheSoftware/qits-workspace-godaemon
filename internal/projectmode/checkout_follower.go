package projectmode

import (
	"bufio"
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

// CheckoutFollower constants matching qits-projects-daemon CheckoutFollower.
const (
	DefaultCheckoutBinary  = "qits"
	DefaultCheckoutPath    = "/workspace"
	DefaultGitConfigGlobal = "/etc/qits-gitconfig"

	// ExitEnvironment is the exit code indicating a broken environment that retries cannot fix.
	ExitEnvironment = 2

	DefaultFollowerBackoffInitial = 1 * time.Second
	DefaultFollowerBackoffMax     = 30 * time.Second
	DefaultFollowerRunReset       = 60 * time.Second
	DefaultFollowerMaxRuns        = 5
	DefaultFollowerTermGrace      = 5 * time.Second

	checkoutLinePrefix = "checkout-daemon: "
)

// CheckoutFollowerConfig configures a CheckoutFollower.
type CheckoutFollowerConfig struct {
	Enabled        bool
	Binary         string
	CheckoutPath   string
	GitBase        string
	BackoffInitial time.Duration
	BackoffMax     time.Duration
	RunReset       time.Duration
	MaxRuns        int
	TermGrace      time.Duration
	// InheritedEnv overrides os.Environ() when non-nil (useful for tests).
	InheritedEnv []string
	// Emit receives DaemonLog messages for stdout, stderr, and supervision events.
	Emit func(Message)
}

// CheckoutFollower supervises `qits checkout-daemon --path /workspace`.
type CheckoutFollower struct {
	enabled        bool
	binary         string
	checkoutPath   string
	gitBase        string
	backoffInitial time.Duration
	backoffMax     time.Duration
	runReset       time.Duration
	maxRuns        int
	termGrace      time.Duration
	inheritedEnv   []string
	emit           func(Message)

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	active bool
	cmd    *exec.Cmd
	emitMu sync.Mutex
}

// NewCheckoutFollower constructs a CheckoutFollower with defaults filled in for zero values.
func NewCheckoutFollower(cfg CheckoutFollowerConfig) *CheckoutFollower {
	binary := strings.TrimSpace(cfg.Binary)
	if binary == "" {
		binary = DefaultCheckoutBinary
	}
	checkoutPath := strings.TrimSpace(cfg.CheckoutPath)
	if checkoutPath == "" {
		checkoutPath = DefaultCheckoutPath
	}
	backoffInitial := cfg.BackoffInitial
	if backoffInitial <= 0 {
		backoffInitial = DefaultFollowerBackoffInitial
	}
	backoffMax := cfg.BackoffMax
	if backoffMax <= 0 {
		backoffMax = DefaultFollowerBackoffMax
	}
	if backoffMax < backoffInitial {
		backoffMax = backoffInitial
	}
	runReset := cfg.RunReset
	if runReset < 0 {
		runReset = 0
	}
	maxRuns := cfg.MaxRuns
	if maxRuns <= 0 {
		maxRuns = DefaultFollowerMaxRuns
	}
	termGrace := cfg.TermGrace
	if termGrace < 0 {
		termGrace = 0
	}
	emit := cfg.Emit
	if emit == nil {
		emit = func(Message) {}
	}
	var inherited []string
	if cfg.InheritedEnv != nil {
		inherited = append([]string(nil), cfg.InheritedEnv...)
	}
	return &CheckoutFollower{
		enabled:        cfg.Enabled,
		binary:         binary,
		checkoutPath:   checkoutPath,
		gitBase:        strings.TrimSpace(cfg.GitBase),
		backoffInitial: backoffInitial,
		backoffMax:     backoffMax,
		runReset:       runReset,
		maxRuns:        maxRuns,
		termGrace:      termGrace,
		inheritedEnv:   inherited,
		emit:           emit,
	}
}

// Argv returns the exact child command line.
func (f *CheckoutFollower) Argv() []string {
	return []string{f.binary, "checkout-daemon", "--path", f.checkoutPath}
}

// Start begins supervising in a background goroutine. Returns immediately.
// Calling Start while already running is a no-op.
func (f *CheckoutFollower) Start() {
	f.mu.Lock()
	if f.active {
		f.mu.Unlock()
		return
	}
	if !f.enabled {
		done := make(chan struct{})
		close(done)
		f.done = done
		f.mu.Unlock()
		f.safeEmit(DaemonLog{
			Level: "INFO",
			Message: "checkout following is switched off (qits.projects-daemon.checkout-follow=false) —" +
				" /workspace stays at whatever the boot clone left and will not follow what the" +
				" repositories release.",
		})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	f.cancel = cancel
	f.done = done
	f.active = true
	f.mu.Unlock()

	go func() {
		defer func() {
			f.mu.Lock()
			f.active = false
			f.cmd = nil
			f.cancel = nil
			f.mu.Unlock()
			close(done)
		}()
		f.supervise(ctx)
	}()
}

// Run runs the supervision loop synchronously until permanent exit or ctx cancellation.
func (f *CheckoutFollower) Run(ctx context.Context) {
	if !f.enabled {
		f.safeEmit(DaemonLog{
			Level: "INFO",
			Message: "checkout following is switched off (qits.projects-daemon.checkout-follow=false) —" +
				" /workspace stays at whatever the boot clone left and will not follow what the" +
				" repositories release.",
		})
		return
	}
	f.supervise(ctx)
}

// Done returns a channel closed once Start()'s supervisor finishes (or nil if never started).
func (f *CheckoutFollower) Done() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done
}

// Stop cancels supervision and waits for the supervisor goroutine to terminate
// the child process group (SIGTERM, escalating to SIGKILL after TermGrace).
func (f *CheckoutFollower) Stop() {
	f.mu.Lock()
	cancel := f.cancel
	done := f.done
	f.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		_ = cmd.Process.Signal(sig)
	}
}

// AdditionalEnvironment derives GIT_CONFIG_GLOBAL and QITS_GIT_AUTH_HOST when absent or blank in
// inherited. Injected non-blank values always win.
func AdditionalEnvironment(inherited map[string]string, gitBase string) map[string]string {
	out := make(map[string]string)
	deriveIfAbsent(out, inherited, "GIT_CONFIG_GLOBAL", DefaultGitConfigGlobal)
	deriveIfAbsent(out, inherited, "QITS_GIT_AUTH_HOST", AuthorityOf(gitBase))
	return out
}

func deriveIfAbsent(out, inherited map[string]string, name, derived string) {
	if strings.TrimSpace(derived) == "" {
		return
	}
	if inherited != nil && strings.TrimSpace(inherited[name]) != "" {
		return
	}
	out[name] = derived
}

// AuthorityOf extracts the authority (host or host:port, without scheme, userinfo, or path) from
// gitBase. Returns "" when gitBase is blank, invalid, or has no host.
func AuthorityOf(gitBase string) string {
	trimmed := strings.TrimSpace(gitBase)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" {
		return ""
	}
	host := u.Hostname()
	if strings.TrimSpace(host) == "" {
		return ""
	}
	return u.Host
}

func (f *CheckoutFollower) childEnv() []string {
	base := f.inheritedEnv
	if base == nil {
		base = os.Environ()
	}
	scrubbed := scrubDaemonEnv(base)
	inherited := make(map[string]string, len(scrubbed))
	for _, entry := range scrubbed {
		if k, v, ok := strings.Cut(entry, "="); ok {
			inherited[k] = v
		}
	}
	overrides := AdditionalEnvironment(inherited, f.gitBase)
	return secrets.ChildEnv(scrubbed, overrides, false)
}

func (f *CheckoutFollower) supervise(ctx context.Context) {
	backoff := f.backoffInitial
	consecutiveFailures := 0

	for {
		if ctx.Err() != nil {
			return
		}

		argv := f.Argv()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = f.childEnv()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			f.safeEmit(DaemonLog{
				Level: "ERROR",
				Message: "checkout-daemon could not be started (" + f.binary + ": " + err.Error() +
					") — /workspace will not follow what the repositories release. Not retried.",
			})
			return
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			f.safeEmit(DaemonLog{
				Level: "ERROR",
				Message: "checkout-daemon could not be started (" + f.binary + ": " + err.Error() +
					") — /workspace will not follow what the repositories release. Not retried.",
			})
			return
		}

		f.mu.Lock()
		if ctx.Err() != nil {
			f.mu.Unlock()
			return
		}
		if err := cmd.Start(); err != nil {
			f.mu.Unlock()
			f.safeEmit(DaemonLog{
				Level: "ERROR",
				Message: "checkout-daemon could not be started (" + f.binary + ": " + err.Error() +
					") — /workspace will not follow what the repositories release. Not" +
					" retried: a binary that is not in this image will not appear, and a retry" +
					" loop would only repeat the fact.",
			})
			return
		}
		f.cmd = cmd
		f.mu.Unlock()

		startedAt := time.Now()
		var lastErrMu sync.Mutex
		lastStderrLine := ""

		var pumpWG sync.WaitGroup
		pumpWG.Add(2)
		go func() {
			defer pumpWG.Done()
			f.pumpLines(stdout, nil)
		}()
		go func() {
			defer pumpWG.Done()
			f.pumpLines(stderr, func(line string) {
				if strings.TrimSpace(line) != "" {
					lastErrMu.Lock()
					lastStderrLine = line
					lastErrMu.Unlock()
				}
			})
		}()

		waitCh := make(chan error, 1)
		go func() {
			pumpWG.Wait()
			waitCh <- cmd.Wait()
		}()

		var waitErr error
		select {
		case waitErr = <-waitCh:
		case <-ctx.Done():
			signalProcessGroup(cmd, syscall.SIGTERM)
			timer := time.NewTimer(f.termGrace)
			select {
			case <-waitCh:
				timer.Stop()
			case <-timer.C:
				signalProcessGroup(cmd, syscall.SIGKILL)
				<-waitCh
			}
			f.mu.Lock()
			f.cmd = nil
			f.mu.Unlock()
			return
		}

		f.mu.Lock()
		f.cmd = nil
		f.mu.Unlock()

		if ctx.Err() != nil {
			return
		}

		exitCode := 0
		if waitErr != nil {
			if exitErr, ok := waitErr.(*exec.ExitError); ok {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
		}

		if exitCode == ExitEnvironment {
			lastErrMu.Lock()
			reason := lastStderrLine
			lastErrMu.Unlock()
			if strings.TrimSpace(reason) == "" {
				reason = "(no output)"
			}
			f.safeEmit(DaemonLog{
				Level: "ERROR",
				Message: "checkout-daemon exited 2 — its environment is wrong and a retry cannot fix it, so" +
					" supervision stops. Last output: " + reason,
			})
			return
		}

		if time.Since(startedAt) > f.runReset {
			consecutiveFailures = 0
			backoff = f.backoffInitial
		}
		consecutiveFailures++
		if consecutiveFailures >= f.maxRuns {
			f.safeEmit(DaemonLog{
				Level: "ERROR",
				Message: "checkout-daemon exited " + itoa(exitCode) + " on " + itoa(consecutiveFailures) +
					" consecutive runs, none of which stayed up for " + itoa(int(f.runReset.Milliseconds())) +
					"ms — giving up. /workspace no longer follows what the repositories release.",
			})
			return
		}

		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		backoff *= 2
		if backoff > f.backoffMax {
			backoff = f.backoffMax
		}
	}
}

func (f *CheckoutFollower) pumpLines(r io.Reader, record func(string)) {
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			if record != nil {
				record(line)
			}
			f.safeEmit(DaemonLog{Level: "INFO", Message: checkoutLinePrefix + line})
		}
		if err != nil {
			return
		}
	}
}

func (f *CheckoutFollower) safeEmit(msg Message) {
	f.emitMu.Lock()
	defer f.emitMu.Unlock()
	f.emit(msg)
}
