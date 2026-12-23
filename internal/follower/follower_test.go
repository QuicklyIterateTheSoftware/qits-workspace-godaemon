package follower

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// line is one emitted log line.
type line struct{ Level, Message string }

func writeFakeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-qits")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake script: %v", err)
	}
	return path
}

func TestCheckoutFollowerHelpers(t *testing.T) {
	cases := map[string]string{
		"http://dev-qits-githost:8080/git":  "dev-qits-githost:8080",
		"https://githost.example.com/git":   "githost.example.com",
		"http://user:pass@githost:8080/git": "githost:8080",
		"http://[::1]:8080/git":             "[::1]:8080",
		"":                                  "",
		"   ":                               "",
		"/git":                              "",
		"not a url":                         "",
		"http://:8080/git":                  "",
	}
	for in, want := range cases {
		if got := AuthorityOf(in); got != want {
			t.Errorf("AuthorityOf(%q) = %q, want %q", in, got, want)
		}
	}

	derived := AdditionalEnvironment(map[string]string{}, "http://dev-qits-githost:8080/git")
	want := map[string]string{
		"GIT_CONFIG_GLOBAL":  DefaultGitConfigGlobal,
		"QITS_GIT_AUTH_HOST": "dev-qits-githost:8080",
	}
	if !reflect.DeepEqual(derived, want) {
		t.Fatalf("AdditionalEnvironment = %v, want %v", derived, want)
	}

	injected := AdditionalEnvironment(map[string]string{
		"GIT_CONFIG_GLOBAL":  "/custom/gitconfig",
		"QITS_GIT_AUTH_HOST": "custom:9000",
	}, "http://dev-qits-githost:8080/git")
	if len(injected) != 0 {
		t.Fatalf("injected env should win, got %v", injected)
	}

	f := NewCheckoutFollower(CheckoutFollowerConfig{Enabled: true})
	if !reflect.DeepEqual(f.Argv(), []string{"qits", "checkout-daemon", "--path", "/workspace"}) {
		t.Fatalf("Argv = %v", f.Argv())
	}
}

func TestCheckoutFollowerDisabled(t *testing.T) {
	var msgs []line
	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled: false,
		Binary:  "/does/not/exist",
		Emit:    func(level, message string) { m := line{level, message}; msgs = append(msgs, m) },
	})
	f.Start()
	<-f.Done()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 INFO message, got %#v", msgs)
	}
	log, ok := msgs[0], true
	if !ok || log.Level != "INFO" || !strings.Contains(log.Message, "checkout-follow=false") {
		t.Fatalf("unexpected log: %#v", msgs[0])
	}
}

func TestCheckoutFollowerExit2StopsPermanentlyWithStderrAndEnv(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env.txt")
	script := writeFakeScript(t, `
env > "`+envFile+`"
echo "starting up"
echo "first err" >&2
echo "missing QITS_GIT_AUTH_HOST" >&2
exit 2
`)

	var mu sync.Mutex
	var msgs []line
	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled:        true,
		Binary:         script,
		GitBase:        "http://dev-qits-githost:8080/git",
		BackoffInitial: 5 * time.Millisecond,
		BackoffMax:     20 * time.Millisecond,
		RunReset:       100 * time.Millisecond,
		MaxRuns:        5,
		TermGrace:      100 * time.Millisecond,
		InheritedEnv: []string{
			"PATH=/usr/bin:/bin",
			"QITS_TOKEN=keep-tok",
			"QITS_DELIVERY_TOKEN=drop-del",
			"QITS_PROJECTS_DAEMON_API_TOKEN=drop-api",
		},
		Emit: func(level, message string) {
			m := line{level, message}
			mu.Lock()
			msgs = append(msgs, m)
			mu.Unlock()
		},
	})
	f.Start()
	select {
	case <-f.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for exit 2 stop")
	}

	envBytes, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	envText := string(envBytes)
	for _, want := range []string{
		"GIT_CONFIG_GLOBAL=/etc/qits-gitconfig",
		"QITS_GIT_AUTH_HOST=dev-qits-githost:8080",
		"QITS_TOKEN=keep-tok",
	} {
		if !strings.Contains(envText, want) {
			t.Errorf("child env missing %q:\n%s", want, envText)
		}
	}
	for _, drop := range []string{"QITS_DELIVERY_TOKEN=", "QITS_PROJECTS_DAEMON_API_TOKEN="} {
		if strings.Contains(envText, drop) {
			t.Errorf("child env leaked %q:\n%s", drop, envText)
		}
	}

	var errLogs []line
	for _, m := range msgs {
		if l, ok := m, true; ok && l.Level == "ERROR" {
			errLogs = append(errLogs, l)
		}
	}
	if len(errLogs) != 1 || !strings.Contains(errLogs[0].Message, "missing QITS_GIT_AUTH_HOST") {
		t.Fatalf("expected single ERROR log quoting last stderr line, got %#v", errLogs)
	}
}

func TestCheckoutFollowerSpawnErrorStopsPermanently(t *testing.T) {
	var msgs []line
	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled: true,
		Binary:  filepath.Join(t.TempDir(), "nonexistent-binary"),
		Emit:    func(level, message string) { m := line{level, message}; msgs = append(msgs, m) },
	})
	f.Run(context.Background())
	if len(msgs) != 1 {
		t.Fatalf("expected 1 ERROR log, got %#v", msgs)
	}
	if log, ok := msgs[0], true; !ok || log.Level != "ERROR" {
		t.Fatalf("expected ERROR log, got %#v", msgs[0])
	}
}

func TestCheckoutFollowerExit1BackoffAnd5RapidFailureCap(t *testing.T) {
	stampFile := filepath.Join(t.TempDir(), "runs.txt")
	script := writeFakeScript(t, `
echo x >> "`+stampFile+`"
exit 1
`)

	var mu sync.Mutex
	var msgs []line
	start := time.Now()
	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled:        true,
		Binary:         script,
		GitBase:        "http://git:8080/git",
		BackoffInitial: 20 * time.Millisecond,
		BackoffMax:     100 * time.Millisecond,
		RunReset:       10 * time.Second,
		MaxRuns:        5,
		TermGrace:      100 * time.Millisecond,
		Emit: func(level, message string) {
			m := line{level, message}
			mu.Lock()
			msgs = append(msgs, m)
			mu.Unlock()
		},
	})
	f.Run(context.Background())
	elapsed := time.Since(start)

	data, err := os.ReadFile(stampFile)
	if err != nil {
		t.Fatalf("read stampFile: %v", err)
	}
	runs := strings.Count(string(data), "x")
	if runs != 5 {
		t.Fatalf("expected exactly 5 runs, got %d", runs)
	}
	// Backoffs: 20ms + 40ms + 80ms + 100ms = 240ms. Allow generous scheduling slack.
	if elapsed < 180*time.Millisecond {
		t.Fatalf("expected doubling backoff delay >= 180ms, got %v", elapsed)
	}

	last, ok := msgs[len(msgs)-1], true
	if !ok || last.Level != "ERROR" || !strings.Contains(last.Message, "5 consecutive runs") {
		t.Fatalf("expected give-up ERROR log, got %#v", msgs[len(msgs)-1])
	}
}

func TestCheckoutFollowerCleanCancel(t *testing.T) {
	script := writeFakeScript(t, `
echo "alive"
sleep 30
`)

	started := make(chan struct{}, 1)
	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled:        true,
		Binary:         script,
		GitBase:        "http://git:8080/git",
		BackoffInitial: 10 * time.Millisecond,
		BackoffMax:     50 * time.Millisecond,
		RunReset:       100 * time.Millisecond,
		MaxRuns:        5,
		TermGrace:      300 * time.Millisecond,
		Emit: func(level, message string) {
			m := line{level, message}
			if l, ok := m, true; ok && strings.Contains(l.Message, "alive") {
				select {
				case started <- struct{}{}:
				default:
				}
			}
		},
	})

	f.Start()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("child never started")
	}

	stopStart := time.Now()
	done := f.Done()
	f.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not stop cleanly")
	}
	if elapsed := time.Since(stopStart); elapsed > 2*time.Second {
		t.Fatalf("expected fast process-group stop, took %v", elapsed)
	}
}

func TestCheckoutFollowerRunResetClearsFailureCount(t *testing.T) {
	countFile := filepath.Join(t.TempDir(), "count.txt")
	// Matches Java CheckoutFollower: a run longer than RunReset resets the counter to 0 before
	// incrementing to 1 (that exit is the first incident). Runs 1..2 outlast RunReset then exit 1
	// (each ends with consecutiveFailures=1); runs 3..6 exit 1 immediately (2, 3, 4, 5 -> give up).
	// Without reset it would have given up after run 5.
	//
	// The test owns the clock, so a rapid run that the machine makes slow stays a rapid run. It moves
	// only on a healthy run's output line, which the follower emits after it noted that run's start
	// and before it looks at that run's end.
	var mu sync.Mutex
	clock := time.Unix(0, 0)
	script := writeFakeScript(t, `
echo x >> "`+countFile+`"
n=$(wc -l < "`+countFile+`" | tr -d ' ')
if [ "$n" -le 2 ]; then
  echo healthy
fi
exit 1
`)

	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled:        true,
		Binary:         script,
		GitBase:        "http://git:8080/git",
		BackoffInitial: 5 * time.Millisecond,
		BackoffMax:     20 * time.Millisecond,
		RunReset:       DefaultFollowerRunReset,
		MaxRuns:        5,
		TermGrace:      100 * time.Millisecond,
		Emit: func(_, message string) {
			if message == checkoutLinePrefix+"healthy" {
				mu.Lock()
				clock = clock.Add(DefaultFollowerRunReset + time.Second)
				mu.Unlock()
			}
		},
	})
	f.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	f.Run(context.Background())

	data, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read countFile: %v", err)
	}
	if runs := strings.Count(string(data), "x"); runs != 6 {
		t.Fatalf("expected 6 runs (2 healthy + 4 rapid failures after reset to 1), got %d", runs)
	}
}

func TestCheckoutFollowerDefaultsAndSIGKILL(t *testing.T) {
	// Default fill-ins and InheritedEnv copy.
	f := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled:      true,
		BackoffMax:   1 * time.Millisecond,
		RunReset:     -1,
		TermGrace:    -1,
		InheritedEnv: []string{"FOO=bar"},
	})
	if f.binary != DefaultCheckoutBinary || f.checkoutPath != DefaultCheckoutPath || f.maxRuns != DefaultFollowerMaxRuns {
		t.Fatalf("unexpected defaults: %+v", f)
	}
	// Calling Start twice while active is a no-op; Stop terminates cleanly.
	script := writeFakeScript(t, `
trap '' TERM
echo "stubborn"
sleep 30
`)
	started := make(chan struct{}, 1)
	stubborn := NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled:        true,
		Binary:         script,
		BackoffInitial: 5 * time.Millisecond,
		BackoffMax:     10 * time.Millisecond,
		TermGrace:      40 * time.Millisecond,
		Emit: func(level, message string) {
			m := line{level, message}
			if l, ok := m, true; ok && strings.Contains(l.Message, "stubborn") {
				select {
				case started <- struct{}{}:
				default:
				}
			}
		},
	})
	stubborn.Start()
	stubborn.Start() // idempotent while active
	<-started
	stubborn.Stop() // escalates SIGTERM -> SIGKILL
	// Disabled Run emits INFO and returns immediately.
	var msgs []line
	dis := NewCheckoutFollower(CheckoutFollowerConfig{Enabled: false, Emit: func(level, message string) { m := line{level, message}; msgs = append(msgs, m) }})
	dis.Run(context.Background())
	if len(msgs) != 1 {
		t.Fatalf("expected 1 disabled log, got %d", len(msgs))
	}
	// Canceled ctx returns immediately without launching.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	stubborn.Run(canceled)
	// signalProcessGroup nil safe.
	signalProcessGroup(nil, 15)
	// Exit 2 with no stderr output reports "(no output)".
	quiet2 := writeFakeScript(t, `exit 2`)
	msgs = nil
	NewCheckoutFollower(CheckoutFollowerConfig{
		Enabled: true,
		Binary:  quiet2,
		Emit:    func(level, message string) { m := line{level, message}; msgs = append(msgs, m) },
	}).Run(context.Background())
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Message, "(no output)") {
		t.Fatalf("expected (no output) on quiet exit 2, got %#v", msgs)
	}
}
