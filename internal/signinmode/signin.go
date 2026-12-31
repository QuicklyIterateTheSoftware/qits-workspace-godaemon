package signinmode

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

const (
	// codeMax is the longest code, in bytes: a terminal, from which agy reads, takes no more in one line.
	codeMax = 4095
	// stopTimeout bounds the end of the CLI. A container has about 10 seconds after a SIGTERM.
	stopTimeout = 4 * time.Second
)

// options are the clocks and places that tests change.
type options struct {
	root      string        // where the home is made: not $TMPDIR, which could lie on the credential volume
	connect   time.Duration // how long to dial
	handshake time.Duration // one attempt
	redial    time.Duration // between two
	deadline  time.Duration // for the person
	taken     time.Duration // for the close after the login was sent
	write     time.Duration // one frame, a pong, or the goodbye
	ping      time.Duration
}

var defaults = options{root: "/tmp", connect: 30 * time.Second, handshake: 10 * time.Second, redial: time.Second,
	deadline: 10 * time.Minute, taken: 30 * time.Second, write: 5 * time.Second, ping: 20 * time.Second}

// Run signs in once and answers the exit code: 0 when the service took the login or cancelled, else 1. When it returns,
// the CLI, all that it started and its home are gone.
func Run(ctx context.Context, cfg Config, logger *slog.Logger) int {
	return run(ctx, cfg, logger, defaults)
}

func run(ctx context.Context, cfg Config, logger *slog.Logger, opts options) int {
	s := &signIn{cfg: cfg, opts: opts, logger: logger, secrets: []string{cfg.token}, url: make(chan string, 1)}
	result, code := s.run(ctx)
	if code == 0 {
		logger.Info("the sign-in ended", "harness", cfg.harness, "result", result)
	} else {
		logger.Error("the sign-in ended without a login", "reason", daemonlog.NotSignedIn, "harness", cfg.harness, "result", result)
	}
	return code
}

type signIn struct {
	cfg     Config
	opts    options
	logger  *slog.Logger
	socket  *socket
	home    string
	cli     *cli
	secrets []string // what no detail may hold
	url     chan string

	mu         sync.Mutex
	transcript Transcript
	rawAddress string // what the CLI printed, so Detail cuts behind it
	address    string // where the person signs in, once it is known
}

// run answers how the sign-in ended, a constant word for the log, and the exit code.
func (s *signIn) run(ctx context.Context) (string, int) {
	// The connection comes first: the token is used up before a CLI runs, which could read it in /proc.
	socket, err := connect(ctx, s.cfg, s.opts, s.logger)
	if err != nil {
		return "not connected", 1
	}
	s.socket = socket
	defer socket.close(s.opts)
	defer s.clear()
	deadline := time.NewTimer(s.opts.deadline)
	defer deadline.Stop()

	if !socket.send(progressFrame{Type: "progress", State: "STARTING", Detail: "Starting the " + s.cfg.harness + " sign-in"}, s.opts) {
		select {
		case <-socket.cancelled:
		case <-socket.lost:
		case <-time.After(s.opts.write):
		}
		return s.lost()
	}
	if s.home, err = newHome(s.opts.root); err != nil {
		s.logger.Error("the home of the sign-in could not be made", "reason", daemonlog.IOFailed, "err", err)
		return s.fail("could not make a home for the " + s.cfg.harness + " sign-in")
	}
	if s.cli, err = start(commandOf(s.cfg.harness, s.home, os.Getenv), s.read); err != nil {
		s.logger.Error("the login CLI could not be started", "reason", daemonlog.LaunchFailed, "harness", s.cfg.harness, "err", err)
		return s.fail("could not start the " + s.cfg.harness + " sign-in")
	}

	awaiting, handed := false, false
	for {
		select {
		case <-ctx.Done():
			return s.fail("the daemon was stopped before the sign-in ended")
		case <-socket.cancelled:
			return "cancelled", 0
		case <-socket.lost:
			return s.lost()
		case <-deadline.C:
			return s.fail("nobody finished the sign-in in time")
		case address := <-s.url:
			if !socket.send(progressFrame{Type: "progress", State: "AWAITING_CODE", URL: address}, s.opts) {
				return s.fail("could not send the address of the sign-in")
			}
			awaiting = true
			s.logger.Info("the sign-in waits for its code", "harness", s.cfg.harness)
		case given := <-socket.codes:
			// Each one, for as long as the CLI runs: it may ask again, and nothing it prints says so for sure.
			code, ok := oneLine(given)
			if !awaiting || !ok {
				s.logger.Warn(notTaken, "reason", daemonlog.InputNotTaken)
				continue
			}
			s.secrets = append(s.secrets, formsOf(code)...) // before the CLI can repeat it
			if err := s.cli.write(code+"\n", s.opts.write); err != nil {
				if !handed || errors.Is(err, os.ErrDeadlineExceeded) {
					return s.fail("could not hand the code to the " + s.cfg.harness + " sign-in")
				}
				// It took one before and reads no more, so how it ends says whether that one was right.
				s.logger.Warn("the login CLI takes no further code", "reason", daemonlog.InputNotTaken, "harness", s.cfg.harness)
				continue
			}
			handed = true
			s.logger.Info("the sign-in got its code", "harness", s.cfg.harness)
		case exit := <-s.cli.exited:
			return s.ended(ctx, exit)
		}
	}
}

// ended: the CLI is gone. Exit code 0 is a login.
func (s *signIn) ended(ctx context.Context, exit int) (string, int) {
	login := readLogin(s.cfg.harness, s.home)
	s.clear()
	s.logger.Info("the login CLI ended", "harness", s.cfg.harness, "exitCode", exit, "kind", string(login.Kind))
	if exit != 0 {
		s.mu.Lock()
		urlSecrets := secretsOfURL(s.rawAddress)
		if s.address != s.rawAddress {
			urlSecrets = append(urlSecrets, secretsOfURL(s.address)...)
		}
		detail := s.transcript.Detail(s.rawAddress, slices.Concat(s.secrets, login.secrets, urlSecrets))
		s.mu.Unlock()
		if detail == "" {
			detail = "the " + s.cfg.harness + " sign-in failed without a word"
		}
		return s.fail(detail)
	}
	if login.Kind != KindReal {
		return s.fail("the " + s.cfg.harness + " sign-in left no login (" + strings.ToLower(string(login.Kind)) + ")")
	}
	// What came while the CLI ended counts before the login, and a cancel before all else.
	if s.socket.isCancelled() {
		return "cancelled", 0
	}
	select {
	case <-ctx.Done():
		return s.fail("the daemon was stopped before the sign-in ended")
	case <-s.socket.lost:
		return s.lost()
	default:
	}
	if !s.socket.send(credentialFrame{Type: "credential", Harness: s.cfg.harness, Credential: login.body}, s.opts) {
		return s.fail("could not send the login")
	}
	select { // the login is out, so nothing can be cancelled
	case <-ctx.Done():
		return "stopped before the login was taken", 1
	case <-time.After(s.opts.taken):
		return "no answer to the login", 1
	case <-s.socket.lost:
		if s.socket.status == websocket.StatusNormalClosure {
			return "login taken", 0
		}
		return "login not taken", 1
	}
}

// lost: the connection is over. A service may close right behind its cancel.
func (s *signIn) lost() (string, int) {
	if s.socket.isCancelled() {
		return "cancelled", 0
	}
	return "connection lost", 1
}

// fail ends the CLI, then tells the service why, unless it has cancelled by then: that may come while the daemon waits for
// a CLI that does not read. detail is a constant text, or one of Transcript.Detail.
func (s *signIn) fail(detail string) (string, int) {
	s.clear()
	if s.socket.isCancelled() {
		return "cancelled", 0
	}
	s.socket.send(failedFrame{Type: "failed", Detail: detail}, s.opts)
	return "failed", 1
}

// clear ends the CLI with all that it started and removes its home. More than once does nothing more.
func (s *signIn) clear() {
	if s.cli != nil && !s.cli.stop() {
		s.logger.Error("processes of the login CLI could not be ended", "reason", daemonlog.Timeout)
	}
	s.cli = nil
	if s.home != "" {
		if err := removeHome(s.home); err != nil {
			s.logger.Error("the home of the sign-in could not be removed", "reason", daemonlog.IOFailed, "path", s.home, "err", cause(err))
		}
		s.home = ""
	}
}

// cause is an error of the file system without its path: the CLI chose the names below the home.
func cause(err error) error {
	if of, ok := errors.AsType[*fs.PathError](err); ok {
		return of.Err
	}
	return errors.New("not a file error")
}

// read takes a chunk of the CLI's output and relays the address once, when it is whole.
func (s *signIn) read(chunk []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transcript.Append(chunk)
	if s.address != "" {
		return
	}
	if raw, ok := s.transcript.SignInURL(s.cfg.harness); ok {
		s.rawAddress = raw
		s.address = withClaudeVoiceScope(s.cfg.harness, raw)
		s.url <- s.address
	}
}

// oneLine is a code that can be typed: no control character, as agy reads from a terminal.
func oneLine(code *string) (string, bool) {
	if code == nil {
		return "", false
	}
	line := strings.TrimSpace(*code)
	return line, line != "" && len(line) <= codeMax && !strings.ContainsFunc(line, unicode.IsControl)
}
