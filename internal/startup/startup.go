// Package startup says where the time went before the daemon began (qits-5438).
package startup

import (
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Variable is where the entrypoint qits-trust-init hands over its step times, as space-separated
// name=milliseconds. begin is the uptime at which it began.
const Variable = "QITS_INIT_TIMES"

const (
	maxSteps = 32
	// ticks of /proc/<pid>/stat are 10 ms, at 100 per second.
	msPerTick = 10
)

var (
	stepName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	digits   = regexp.MustCompile(`^[0-9]+$`)
)

// Times are the attributes of the line, all in whole milliseconds. One that is not known is an empty
// group, which slog leaves out.
type Times struct {
	SinceInit, EntrypointAfter, Steps slog.Value
	IOSome, IOFull                    slog.Value
	CPUSome, CPUFull                  slog.Value
	MemorySome, MemoryFull            slog.Value
	// Known says that there is at least one.
	Known bool
}

// Read takes the times from initTimes and from proc and sys below root. What is missing or malformed
// is left out.
func Read(root, initTimes string) Times {
	var t Times
	for _, v := range []*slog.Value{&t.SinceInit, &t.EntrypointAfter, &t.Steps, &t.IOSome, &t.IOFull,
		&t.CPUSome, &t.CPUFull, &t.MemorySome, &t.MemoryFull} {
		*v = slog.GroupValue()
	}
	set := func(v *slog.Value, ms int64) {
		if ms >= 0 {
			*v, t.Known = slog.Int64Value(ms), true
		}
	}

	begin, hasBegin, steps := parse(initTimes)
	if steps != "" {
		t.Steps, t.Known = slog.StringValue(steps), true
	}
	if start, ok := initStart(root); ok {
		if now, ok := uptime(root); ok {
			set(&t.SinceInit, now-start)
		}
		if hasBegin {
			set(&t.EntrypointAfter, begin-start)
		}
	}
	for _, p := range []struct {
		resource   string
		some, full *slog.Value
	}{{"io", &t.IOSome, &t.IOFull}, {"cpu", &t.CPUSome, &t.CPUFull}, {"memory", &t.MemorySome, &t.MemoryFull}} {
		text, err := os.ReadFile(filepath.Join(root, "sys/fs/cgroup", p.resource+".pressure"))
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(text)) {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			to := map[string]*slog.Value{"some": p.some, "full": p.full}[fields[0]]
			for _, field := range fields[1:] {
				if total, ok := strings.CutPrefix(field, "total="); ok && to != nil {
					if us, err := strconv.ParseInt(total, 10, 64); err == nil && us >= 0 {
						set(to, us/1000)
					}
				}
			}
		}
	}
	return t
}

// parse rebuilds the steps from the pairs that are a plain name and a number, so that nothing else can
// reach the log.
func parse(initTimes string) (begin int64, hasBegin bool, steps string) {
	var kept []string
	for pair := range strings.SplitSeq(initTimes, " ") {
		name, value, _ := strings.Cut(pair, "=")
		if !stepName.MatchString(name) || !digits.MatchString(value) {
			continue
		}
		ms, err := strconv.ParseInt(value, 10, 64)
		switch {
		case err != nil:
		case name == "begin":
			begin, hasBegin = ms, true
		case len(kept) < maxSteps:
			kept = append(kept, name+"="+strconv.FormatInt(ms, 10))
		}
	}
	return begin, hasBegin, strings.Join(kept, " ")
}

// uptime is now, field 1 of /proc/uptime, which is in seconds.
func uptime(root string) (int64, bool) {
	text, err := os.ReadFile(filepath.Join(root, "proc/uptime"))
	if err != nil {
		return 0, false
	}
	first, _, _ := strings.Cut(string(text), " ")
	seconds, err := strconv.ParseFloat(strings.TrimSpace(first), 64)
	if err != nil || !(seconds >= 0 && seconds < math.MaxInt64/1000) {
		return 0, false
	}
	return int64(math.Round(seconds * 1000)), true
}

// initStart is the uptime at which process 1 began, field 22 of /proc/1/stat.
func initStart(root string) (int64, bool) {
	text, err := os.ReadFile(filepath.Join(root, "proc/1/stat"))
	if err != nil {
		return 0, false
	}
	// Field 2, the command's name, may hold spaces and parentheses: the rest begins after the last ")".
	end := strings.LastIndexByte(string(text), ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(string(text[end+1:])) // from field 3 on
	if len(fields) <= 22-3 {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[22-3], 10, 64)
	if err != nil || ticks < 0 || ticks > math.MaxInt64/msPerTick {
		return 0, false
	}
	return ticks * msPerTick, true
}
