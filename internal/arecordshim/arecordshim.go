// Package arecordshim implements the zero-ALSA /usr/local/bin/arecord multicall shim for
// Claude Code /voice dictation inside workspace containers (qits-6047).
package arecordshim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// Name is the multicall binary basename symlinked to qits-workspace-daemon.
	Name = "arecord"

	// EnvVar is the loopback TCP address injected for interactive Claude agents.
	// The shim intentionally never reads ANTIGRAVITY_MIC to avoid any self-dial loop.
	EnvVar = "QITS_AUDIO_BRIDGE"

	// VersionLine is printed for --version / -V.
	VersionLine = "arecord: version 1.2.8 (qits-audio-bridge)"

	defaultDialTimeout = 2 * time.Second
	defaultChunkSize   = 3200 // 100 ms at 16 kHz mono S16_LE
	noAudioMessage     = "arecord: no audio received from qits audio bridge — attach via qits agents adhoc or check workstation audio"
)

// Command executes one invocation of the arecord shim.
type Command struct {
	Args        []string
	Getenv      func(string) string
	Stdout      io.Writer
	Stderr      io.Writer
	DialTimeout time.Duration
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
	ChunkSize   int
}

type parsedOptions struct {
	version  bool
	format   string
	rate     int
	channels int
	fileType string
	duration int
	output   string // "" or "-" => stdout, "/dev/null" => pre-flight probe
}

// Run executes the shim and returns the process exit code.
func (c Command) Run(ctx context.Context) int {
	stdout := c.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := c.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	getenv := c.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	opts, err := parseArgs(c.Args)
	if err != nil {
		fmt.Fprintf(stderr, "arecord: %v\n", err)
		return 2
	}
	if opts.version {
		fmt.Fprintln(stdout, VersionLine)
		return 0
	}

	addr, err := validateBridgeAddr(getenv(EnvVar))
	if err != nil {
		fmt.Fprintf(stderr, "arecord: %v\n", err)
		return 1
	}

	// Pre-flight probe (/dev/null): succeed immediately once QITS_AUDIO_BRIDGE is valid without dialing.
	if opts.output == "/dev/null" {
		return 0
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0
	}

	dialTimeout := c.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	dialFn := c.DialContext
	if dialFn == nil {
		d := &net.Dialer{Timeout: dialTimeout}
		dialFn = d.DialContext
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	conn, err := dialFn(dialCtx, "tcp", addr)
	cancelDial()
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintf(stderr, "arecord: failed to connect to qits audio bridge %s: %v\n", addr, err)
		return 1
	}
	defer conn.Close()

	streamCtx := ctx
	var cancelDuration context.CancelFunc
	if opts.duration > 0 {
		streamCtx, cancelDuration = context.WithTimeout(ctx, time.Duration(opts.duration)*time.Second)
		defer cancelDuration()
	}
	stopClose := context.AfterFunc(streamCtx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	chunkSize := c.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	buf := make([]byte, chunkSize)
	var totalBytes int64
	for {
		n, rerr := conn.Read(buf)
		if n > 0 {
			if werr := writeAll(stdout, buf[:n]); werr != nil {
				_ = conn.Close()
				if isBrokenPipe(werr) || streamCtx.Err() != nil {
					return 0
				}
				fmt.Fprintf(stderr, "arecord: write stdout failed: %v\n", werr)
				return 1
			}
			totalBytes += int64(n)
		}
		if rerr != nil {
			if streamCtx.Err() != nil {
				return 0
			}
			if totalBytes == 0 {
				fmt.Fprintln(stderr, noAudioMessage)
				return 1
			}
			if errors.Is(rerr, io.EOF) {
				return 0
			}
			fmt.Fprintf(stderr, "arecord: audio stream read failed: %v\n", rerr)
			return 1
		}
	}
}

func parseArgs(args []string) (parsedOptions, error) {
	opts := parsedOptions{
		format:   "S16_LE",
		rate:     16000,
		channels: 1,
		fileType: "raw",
	}
	var positionals []string
	flagsDone := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !flagsDone && arg == "--" {
			flagsDone = true
			continue
		}
		if flagsDone || arg == "-" || !strings.HasPrefix(arg, "-") {
			positionals = append(positionals, arg)
			continue
		}

		// Split --flag=value if present.
		flagName := arg
		flagVal := ""
		hasEq := false
		if strings.HasPrefix(arg, "--") {
			if name, val, ok := strings.Cut(arg, "="); ok {
				flagName = name
				flagVal = val
				hasEq = true
			}
		} else if len(arg) > 2 {
			// Support attached short option value such as -fS16_LE or -r16000.
			switch arg[:2] {
			case "-f", "-r", "-c", "-t", "-d", "-D":
				flagName = arg[:2]
				flagVal = arg[2:]
				hasEq = true
			}
		}

		nextVal := func() (string, error) {
			if hasEq {
				return flagVal, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("option %s requires an argument", flagName)
			}
			i++
			return args[i], nil
		}

		switch flagName {
		case "-V", "--version":
			if hasEq {
				return opts, fmt.Errorf("option %s does not accept an argument", flagName)
			}
			opts.version = true
			return opts, nil
		case "-q", "--quiet":
			if hasEq {
				return opts, fmt.Errorf("option %s does not accept an argument", flagName)
			}
		case "-f", "--format":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.format = v
		case "-r", "--rate":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return opts, fmt.Errorf("unsupported sample rate %q (only 16000 is supported)", v)
			}
			opts.rate = n
		case "-c", "--channels":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return opts, fmt.Errorf("unsupported channel count %q (only 1 is supported)", v)
			}
			opts.channels = n
		case "-t", "--file-type":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.fileType = v
		case "-d", "--duration":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return opts, fmt.Errorf("invalid duration %q", v)
			}
			opts.duration = n
		case "-D", "--device":
			if _, err := nextVal(); err != nil {
				return opts, err
			}
		default:
			return opts, fmt.Errorf("unsupported option %q", arg)
		}
	}

	if !strings.EqualFold(opts.format, "S16_LE") {
		return opts, fmt.Errorf("unsupported sample format %q (only S16_LE is supported)", opts.format)
	}
	if opts.rate != 16000 {
		return opts, fmt.Errorf("unsupported sample rate %d (only 16000 is supported)", opts.rate)
	}
	if opts.channels != 1 {
		return opts, fmt.Errorf("unsupported channel count %d (only 1 is supported)", opts.channels)
	}
	if !strings.EqualFold(opts.fileType, "raw") {
		return opts, fmt.Errorf("unsupported file type %q (only raw is supported)", opts.fileType)
	}

	if len(positionals) > 1 {
		return opts, fmt.Errorf("unexpected extra output argument %q", positionals[1])
	}
	if len(positionals) == 1 {
		out := positionals[0]
		if out != "-" && out != "/dev/null" {
			return opts, fmt.Errorf("unsupported output destination %q (only '-' or '/dev/null' is supported)", out)
		}
		opts.output = out
	}
	return opts, nil
}

func validateBridgeAddr(raw string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return "", fmt.Errorf("%s is not set (interactive qits audio bridge unavailable)", EnvVar)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil || strings.TrimSpace(host) == "" {
		return "", fmt.Errorf("invalid %s address %q", EnvVar, addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid %s port in %q", EnvVar, addr)
	}
	return addr, nil
}

func writeAll(w io.Writer, data []byte) error {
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

func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe)
}
