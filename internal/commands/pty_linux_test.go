//go:build linux

package commands

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLinuxPtyOpenResizeAndClose(t *testing.T) {
	pty, err := OpenLinuxPty(80, 24)
	if err != nil {
		t.Fatalf("OpenLinuxPty: %v", err)
	}
	defer pty.Close()

	if !strings.HasPrefix(pty.SlavePath(), "/dev/pts/") {
		t.Fatalf("unexpected slave path: %q", pty.SlavePath())
	}

	ws, err := pty.Winsize()
	if err != nil {
		t.Fatalf("Winsize: %v", err)
	}
	if ws.Col != 80 || ws.Row != 24 {
		t.Fatalf("initial winsize = %dx%d, want 80x24", ws.Col, ws.Row)
	}

	pty.Resize(132, 43)
	ws, err = pty.Winsize()
	if err != nil {
		t.Fatalf("Winsize after resize: %v", err)
	}
	if ws.Col != 132 || ws.Row != 43 {
		t.Fatalf("resized winsize = %dx%d, want 132x43", ws.Col, ws.Row)
	}

	// Non-positive resize is ignored (best-effort contract).
	pty.Resize(0, -1)
	ws, err = pty.Winsize()
	if err != nil {
		t.Fatalf("Winsize after ignored resize: %v", err)
	}
	if ws.Col != 132 || ws.Row != 43 {
		t.Fatalf("winsize changed on invalid resize: %dx%d", ws.Col, ws.Row)
	}

	// Close is idempotent.
	if err := pty.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := pty.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Resize after close is a no-op.
	pty.Resize(100, 30)
}

func TestLinuxPtySpawnControllingTTYAndKillGroup(t *testing.T) {
	pty, err := OpenLinuxPty(80, 24)
	if err != nil {
		t.Fatalf("OpenLinuxPty: %v", err)
	}
	defer pty.Close()

	slave, err := pty.OpenSlave()
	if err != nil {
		t.Fatalf("OpenSlave: %v", err)
	}

	cmd := exec.Command("bash", "-c", "test -t 1 && echo IS-TTY || echo NOT-TTY; sleep 60")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = ptySysProcAttr()
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		t.Fatalf("cmd.Start: %v", err)
	}
	_ = slave.Close()

	outCh := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		tmp := make([]byte, 256)
		for {
			n, rerr := pty.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
				if strings.Contains(buf.String(), "IS-TTY") || strings.Contains(buf.String(), "NOT-TTY") {
					outCh <- buf.String()
					return
				}
			}
			if rerr != nil {
				outCh <- buf.String()
				return
			}
		}
	}()

	select {
	case out := <-outCh:
		if !strings.Contains(out, "IS-TTY") {
			t.Fatalf("expected controlling TTY, got: %q", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out reading PTY output")
	}

	if !KillProcessGroup(cmd.Process.Pid, syscall.SIGTERM) {
		t.Fatalf("KillProcessGroup(%d, SIGTERM) failed", cmd.Process.Pid)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = KillProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
		t.Fatal("process group did not exit after SIGTERM")
	}

	// After child exits and slave closes, Read returns io.EOF (EIO mapped to EOF).
	// Drain first: echo's trailing "\r\n" may still be unread.
	drained := make(chan error, 1)
	go func() {
		tmp := make([]byte, 64)
		for {
			if _, err := pty.Read(tmp); err != nil {
				drained <- err
				return
			}
		}
	}()
	var rerr error
	select {
	case rerr = <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out draining PTY")
	}
	if rerr != io.EOF {
		t.Fatalf("expected io.EOF after slave close, got %v", rerr)
	}
}
