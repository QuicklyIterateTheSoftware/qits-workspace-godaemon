package arecordshim

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func envMap(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestVersion(t *testing.T) {
	for _, flag := range []string{"--version", "-V"} {
		t.Run(flag, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := Command{
				Args:   []string{flag},
				Stdout: &out,
				Stderr: &errBuf,
			}.Run(context.Background())
			if code != 0 {
				t.Fatalf("expected exit 0, got %d (stderr=%q)", code, errBuf.String())
			}
			if got := strings.TrimSpace(out.String()); got != VersionLine {
				t.Fatalf("expected %q, got %q", VersionLine, got)
			}
			if errBuf.Len() != 0 {
				t.Fatalf("expected empty stderr, got %q", errBuf.String())
			}
		})
	}
}

func TestPreFlightProbeDevNull(t *testing.T) {
	t.Run("valid bridge passes without dialing", func(t *testing.T) {
		var dialed atomic.Bool
		var out, errBuf bytes.Buffer
		code := Command{
			Args:   []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "/dev/null"},
			Getenv: envMap(map[string]string{EnvVar: "127.0.0.1:41234"}),
			Stdout: &out,
			Stderr: &errBuf,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("should not dial during /dev/null probe")
			},
		}.Run(context.Background())
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr=%q)", code, errBuf.String())
		}
		if dialed.Load() {
			t.Fatal("expected /dev/null probe not to dial TCP")
		}
		if out.Len() != 0 || errBuf.Len() != 0 {
			t.Fatalf("expected empty output, got stdout=%q stderr=%q", out.String(), errBuf.String())
		}
	})

	t.Run("unset bridge fails and ignores ANTIGRAVITY_MIC", func(t *testing.T) {
		var dialed atomic.Bool
		var errBuf bytes.Buffer
		code := Command{
			Args:   []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "/dev/null"},
			Getenv: envMap(map[string]string{"ANTIGRAVITY_MIC": "127.0.0.1:41234"}),
			Stderr: &errBuf,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("must not dial")
			},
		}.Run(context.Background())
		if code != 1 {
			t.Fatalf("expected exit 1 when QITS_AUDIO_BRIDGE unset, got %d", code)
		}
		if dialed.Load() {
			t.Fatal("must not dial when QITS_AUDIO_BRIDGE unset")
		}
		if !strings.Contains(errBuf.String(), EnvVar) {
			t.Fatalf("expected stderr to mention %s, got %q", EnvVar, errBuf.String())
		}
	})

	t.Run("malformed bridge fails", func(t *testing.T) {
		for _, bad := range []string{"not-a-host-port", ":1234", "127.0.0.1:0", "127.0.0.1:99999", "127.0.0.1:abc"} {
			var errBuf bytes.Buffer
			code := Command{
				Args:   []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "/dev/null"},
				Getenv: envMap(map[string]string{EnvVar: bad}),
				Stderr: &errBuf,
			}.Run(context.Background())
			if code != 1 {
				t.Fatalf("bad=%q: expected exit 1, got %d", bad, code)
			}
			if !strings.Contains(errBuf.String(), EnvVar) {
				t.Fatalf("bad=%q: expected stderr to mention %s, got %q", bad, EnvVar, errBuf.String())
			}
		}
	})
}

func TestUnsupportedFlagsRejected(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"format S32_LE", []string{"-f", "S32_LE", "-r", "16000", "-c", "1", "-t", "raw", "-"}},
		{"rate 44100", []string{"-f", "S16_LE", "-r", "44100", "-c", "1", "-t", "raw", "-"}},
		{"channels 2", []string{"-f", "S16_LE", "-r", "16000", "-c", "2", "-t", "raw", "-"}},
		{"file type wav", []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "wav", "-"}},
		{"unknown flag", []string{"--bogus", "-"}},
		{"missing value", []string{"-f"}},
		{"bad duration", []string{"-d", "-5", "-"}},
		{"file output", []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "/tmp/out.raw"}},
		{"extra positional", []string{"-", "/dev/null"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			code := Command{
				Args:   tc.args,
				Getenv: envMap(map[string]string{EnvVar: "127.0.0.1:41234"}),
				Stderr: &errBuf,
			}.Run(context.Background())
			if code != 2 {
				t.Fatalf("%s: expected exit 2, got %d (stderr=%q)", tc.name, code, errBuf.String())
			}
			if errBuf.Len() == 0 {
				t.Fatalf("%s: expected stderr message", tc.name)
			}
		})
	}
}

func TestLiveCaptureStreamsRawPCMAndAcceptsDeviceFlag(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	want := bytes.Repeat([]byte{0x12, 0x34, 0x56, 0x78}, 3200) // 12800 bytes (400 ms)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		for off := 0; off < len(want); off += 1600 {
			end := min(off+1600, len(want))
			_, _ = conn.Write(want[off:end])
		}
	}()

	var out, errBuf bytes.Buffer
	code := Command{
		Args:   []string{"-D", "default", "-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
		Getenv: envMap(map[string]string{EnvVar: ln.Addr().String()}),
		Stdout: &out,
		Stderr: &errBuf,
	}.Run(context.Background())
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, errBuf.String())
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("PCM mismatch: got %d bytes, want %d bytes", out.Len(), len(want))
	}
}

func TestLiveCaptureContextCancelClosesTCPImmediately(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peerClosed := make(chan struct{})
	firstWritten := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write(bytes.Repeat([]byte{0x01, 0x02}, 1600))
		close(firstWritten)
		// Block on Read until the shim closes TCP on SIGTERM/context cancellation.
		buf := make([]byte, 16)
		_, _ = conn.Read(buf)
		close(peerClosed)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	var out, errBuf bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Command{
			Args:   []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
			Getenv: envMap(map[string]string{EnvVar: ln.Addr().String()}),
			Stdout: &out,
			Stderr: &errBuf,
		}.Run(ctx)
	}()

	<-firstWritten
	cancel()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("expected exit 0 on SIGTERM/cancel, got %d (stderr=%q)", code, errBuf.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shim did not exit promptly after context cancel")
	}
	select {
	case <-peerClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("shim did not close TCP connection promptly on cancel")
	}
}

func TestLiveCaptureZeroByteEOFFastFail(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		// Simulate detached AudioBridge closing immediately with 0 bytes.
		_ = conn.Close()
	}()

	var out, errBuf bytes.Buffer
	start := time.Now()
	code := Command{
		Args:   []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
		Getenv: envMap(map[string]string{EnvVar: ln.Addr().String()}),
		Stdout: &out,
		Stderr: &errBuf,
	}.Run(context.Background())
	elapsed := time.Since(start)
	if code != 1 {
		t.Fatalf("expected exit 1 on 0-byte EOF, got %d", code)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected fast-fail, took %v", elapsed)
	}
	if !strings.Contains(errBuf.String(), "no audio received from qits audio bridge") {
		t.Fatalf("expected actionable stderr, got %q", errBuf.String())
	}
}

func TestLiveCaptureDurationFlag(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peerClosed := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(peerClosed)
		chunk := bytes.Repeat([]byte{0x05, 0x06}, 800)
		for {
			if _, err := conn.Write(chunk); err != nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	var out, errBuf bytes.Buffer
	start := time.Now()
	code := Command{
		Args:   []string{"-d", "1", "-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
		Getenv: envMap(map[string]string{EnvVar: ln.Addr().String()}),
		Stdout: &out,
		Stderr: &errBuf,
	}.Run(context.Background())
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("expected exit 0 after -d 1, got %d (stderr=%q)", code, errBuf.String())
	}
	if out.Len() == 0 {
		t.Fatal("expected PCM bytes before -d 1 expired")
	}
	if elapsed < 800*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("unexpected duration %v for -d 1", elapsed)
	}
	select {
	case <-peerClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected TCP peer to close when -d expired")
	}
}

type epipeWriter struct{}

func (epipeWriter) Write([]byte) (int, error) {
	return 0, syscall.EPIPE
}

func TestLiveCaptureBrokenPipeExitsZero(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	peerClosed := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(peerClosed)
		_, _ = conn.Write(bytes.Repeat([]byte{0x77}, 3200))
		buf := make([]byte, 16)
		_, _ = conn.Read(buf)
	}()

	var errBuf bytes.Buffer
	code := Command{
		Args:   []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q", "-"},
		Getenv: envMap(map[string]string{EnvVar: ln.Addr().String()}),
		Stdout: epipeWriter{},
		Stderr: &errBuf,
	}.Run(context.Background())
	if code != 0 {
		t.Fatalf("expected exit 0 on EPIPE, got %d (stderr=%q)", code, errBuf.String())
	}
	select {
	case <-peerClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected TCP peer to close on EPIPE")
	}
}

func TestLiveCaptureDialFailureExitsOne(t *testing.T) {
	var errBuf bytes.Buffer
	code := Command{
		Args:        []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-"},
		Getenv:      envMap(map[string]string{EnvVar: "127.0.0.1:41234"}),
		Stderr:      &errBuf,
		DialTimeout: 200 * time.Millisecond,
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		},
	}.Run(context.Background())
	if code != 1 {
		t.Fatalf("expected exit 1 on dial failure, got %d", code)
	}
	if !strings.Contains(errBuf.String(), "failed to connect to qits audio bridge") {
		t.Fatalf("expected dial error in stderr, got %q", errBuf.String())
	}
}
