//go:build linux

package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Pty is a pseudo-terminal: the master side this process reads and writes, plus
// the slave device path a child is given as its controlling terminal.
//
// Kept as an interface so CommandSession can be tested against a plain pipe
// pair without a real terminal.
type Pty interface {
	io.ReadWriteCloser
	SlavePath() string
	Resize(cols, rows int)
}

// LinuxPty is a pure-Go Linux PTY backed by /dev/ptmx and TIOCGPTN/TIOCSPTLCK/TIOCSWINSZ.
type LinuxPty struct {
	master    *os.File
	slavePath string
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// OpenLinuxPty allocates a new pseudo-terminal pair on Linux, unlocks the slave
// device, and sets the initial window size.
func OpenLinuxPty(cols, rows int) (*LinuxPty, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open(/dev/ptmx): %w", err)
	}

	ptyNum, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TIOCGPTN: %w", err)
	}

	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("TIOCSPTLCK: %w", err)
	}

	// Non-blocking master fd lets os.NewFile integrate with Go's netpoller so
	// Close reliably unblocks any concurrent Read.
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("setnonblock(/dev/ptmx): %w", err)
	}

	p := &LinuxPty{
		master:    os.NewFile(uintptr(fd), "/dev/ptmx"),
		slavePath: fmt.Sprintf("/dev/pts/%d", ptyNum),
	}
	p.Resize(cols, rows)
	return p, nil
}

// OpenSlave opens the slave device (/dev/pts/<n>) with O_RDWR|O_NOCTTY for
// handing to a child process as its stdin/stdout/stderr. The caller must close
// the returned file in the parent after cmd.Start succeeds so the master sees
// EOF/EIO when the child exits.
func (p *LinuxPty) OpenSlave() (*os.File, error) {
	fd, err := unix.Open(p.slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open(%s): %w", p.slavePath, err)
	}
	return os.NewFile(uintptr(fd), p.slavePath), nil
}

// Read reads output produced by the slave end. A PTY master reports EIO (rather
// than EOF) once the last slave descriptor closes; this maps EIO and closed-file
// errors to io.EOF so reader loops terminate cleanly.
func (p *LinuxPty) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if p.closed.Load() {
		return 0, io.EOF
	}
	n, err := p.master.Read(b)
	if err != nil {
		if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed) || p.closed.Load() {
			return n, io.EOF
		}
		return n, err
	}
	return n, nil
}

// Write writes keystrokes to the master end, looping on short writes.
func (p *LinuxPty) Write(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, os.ErrClosed
	}
	written := 0
	for written < len(b) {
		n, err := p.master.Write(b[written:])
		written += n
		if err != nil {
			return written, err
		}
		if n <= 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// SlavePath returns the /dev/pts/<n> path. Valid until Close.
func (p *LinuxPty) SlavePath() string {
	return p.slavePath
}

// Resize sets the terminal window size via TIOCSWINSZ, causing the kernel to
// deliver SIGWINCH to the foreground process group. Best-effort: ignored if
// closed or if dimensions are non-positive.
func (p *LinuxPty) Resize(cols, rows int) {
	if p.closed.Load() || cols <= 0 || rows <= 0 {
		return
	}
	raw, err := p.master.SyscallConn()
	if err != nil {
		return
	}
	ws := &unix.Winsize{
		Row: uint16(rows),
		Col: uint16(cols),
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	})
}

// Winsize reads the current terminal window size via TIOCGWINSZ (used by tests
// and diagnostics).
func (p *LinuxPty) Winsize() (*unix.Winsize, error) {
	if p.closed.Load() {
		return nil, os.ErrClosed
	}
	raw, err := p.master.SyscallConn()
	if err != nil {
		return nil, err
	}
	var (
		ws      *unix.Winsize
		ctrlErr error
	)
	if err := raw.Control(func(fd uintptr) {
		ws, ctrlErr = unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
	}); err != nil {
		return nil, err
	}
	return ws, ctrlErr
}

// Close closes the master PTY descriptor. Safe to call multiple times and
// concurrently with Read/Resize.
func (p *LinuxPty) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		p.closeErr = p.master.Close()
	})
	return p.closeErr
}

// ptySysProcAttr configures a child process to start a new session and claim
// fd 0 (the PTY slave) as its controlling terminal.
func ptySysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}
}

// pipeSysProcAttr configures a chat child process to start a new session/group
// leader so kill(-pgid, sig) reaches the entire process tree.
func pipeSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setsid: true,
	}
}

// KillProcessGroup sends sig to the process group identified by pgid.
func KillProcessGroup(pgid int, sig syscall.Signal) bool {
	if pgid <= 0 {
		return false
	}
	return syscall.Kill(-pgid, sig) == nil
}

// resolveProcessGroup reads the digits-only pgid from the command's pid file,
// falling back to cmd.Process.Pid (valid because commands start with Setsid: true).
func resolveProcessGroup(commandID string, cmd *exec.Cmd) int {
	if data, err := os.ReadFile(pidFile(commandID)); err == nil {
		text := strings.TrimSpace(string(data))
		if isDigits(text) {
			if pgid, err := strconv.Atoi(text); err == nil && pgid > 0 {
				return pgid
			}
		}
	}
	if cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		return cmd.Process.Pid
	}
	return 0
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// signalGroupByName delivers a named signal (e.g. "TERM", "INT", "KILL") to a
// command's process group.
func signalGroupByName(commandID string, cmd *exec.Cmd, signalName string) bool {
	sig, ok := parseSignalName(signalName)
	if !ok {
		return false
	}
	pgid := resolveProcessGroup(commandID, cmd)
	return KillProcessGroup(pgid, sig)
}

func parseSignalName(name string) (syscall.Signal, bool) {
	upper := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(name)), "SIG")
	switch upper {
	case "HUP":
		return syscall.SIGHUP, true
	case "INT":
		return syscall.SIGINT, true
	case "QUIT":
		return syscall.SIGQUIT, true
	case "KILL":
		return syscall.SIGKILL, true
	case "TERM":
		return syscall.SIGTERM, true
	case "USR1":
		return syscall.SIGUSR1, true
	case "USR2":
		return syscall.SIGUSR2, true
	case "WINCH":
		return syscall.SIGWINCH, true
	case "CONT":
		return syscall.SIGCONT, true
	case "STOP":
		return syscall.SIGSTOP, true
	default:
		return 0, false
	}
}

// remainingDuration returns the duration remaining until deadline, clamped to zero.
func remainingDuration(deadline time.Time) time.Duration {
	if d := time.Until(deadline); d > 0 {
		return d
	}
	return 0
}
