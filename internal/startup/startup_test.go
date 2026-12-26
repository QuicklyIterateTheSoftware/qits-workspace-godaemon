package startup

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	// Process 1 began at tick 2028787100, 20287871000 ms.
	stat = "1 (qits-trust-init) S 0 1 1 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 1 0 2028787100 1000 100\n"
	now  = "20287903.45 1234.00\n"
)

func files(some, full string) string {
	return "some avg10=0.00 avg60=0.00 avg300=0.00 total=" + some + "\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=" + full + "\n"
}

func all() map[string]string {
	return map[string]string{
		"proc/uptime": now, "proc/1/stat": stat,
		"sys/fs/cgroup/io.pressure":     files("31000999", "29000000"),
		"sys/fs/cgroup/cpu.pressure":    files("1500", "999"),
		"sys/fs/cgroup/memory.pressure": files("0", "0"),
	}
}

// attributes is what a log line holds of t.
func attributes(t *testing.T, times Times) map[string]string {
	t.Helper()
	var out bytes.Buffer
	slog.New(slog.NewJSONHandler(&out, nil)).Info("x", "sinceInitMs", times.SinceInit, "entrypointAfterMs", times.EntrypointAfter,
		"steps", times.Steps, "ioSomeMs", times.IOSome, "ioFullMs", times.IOFull, "cpuSomeMs", times.CPUSome,
		"cpuFullMs", times.CPUFull, "memorySomeMs", times.MemorySome, "memoryFullMs", times.MemoryFull)
	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for key, value := range line {
		switch v := value.(type) {
		case string:
			got[key] = v
		case float64:
			got[key] = strconv.FormatInt(int64(v), 10)
		default:
			t.Errorf("%s is %v", key, v)
		}
	}
	delete(got, "time")
	delete(got, "level")
	delete(got, "msg")
	return got
}

func TestRead(t *testing.T) {
	pressure := map[string]string{"ioSomeMs": "31000", "ioFullMs": "29000", "cpuSomeMs": "1", "cpuFullMs": "0",
		"memorySomeMs": "0", "memoryFullMs": "0"}
	with := func(base map[string]string, more ...string) map[string]string {
		out := maps.Clone(base)
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	since := with(pressure, "sinceInitMs", "32450")
	long := strings.Repeat("a", 65)
	var many, kept []string
	for i := range 40 {
		many = append(many, "s"+strconv.Itoa(i)+"=1")
	}
	kept = many[:maxSteps]

	for name, c := range map[string]struct {
		files map[string]string
		times string
		want  map[string]string
	}{
		"full": {all(), "begin=20287871160 anchors=20 keytool=190 stores=10 40-workload-certificate.sh=20 50-egress.sh=310",
			with(since, "entrypointAfterMs", "160", "steps", "anchors=20 keytool=190 stores=10 40-workload-certificate.sh=20 50-egress.sh=310")},
		"a comm with spaces and parentheses": {with(all(), "proc/1/stat", strings.Replace(stat, "(qits-trust-init)", "(a ) (b 1 2) c)", 1)),
			"", since},
		"no variable":  {all(), "", since},
		"only begin":   {all(), "begin=20287871160", with(since, "entrypointAfterMs", "160")},
		"only a step":  {nil, "anchors=20", map[string]string{"steps": "anchors=20"}},
		"malformed":    {all(), "  a b= =1 c=-1 d=1.5 e=+2 f=2x g=1=2 h=99999999999999999999 i=007 begin=x ", with(since, "steps", "i=7")},
		"hostile":      {nil, "Bearer:abc=1 t=ghp_abcdef a=1\nmsg=2 x\"=1 ü=1 " + long + "=1 ok=2 big=" + strings.Repeat("9", 100000), map[string]string{"steps": "ok=2"}},
		"at most 32":   {nil, strings.Join(many, " "), map[string]string{"steps": strings.Join(kept, " ")}},
		"begin late":   {all(), strings.Join(many, " ") + " begin=20287871160", with(since, "entrypointAfterMs", "160", "steps", strings.Join(kept, " "))},
		"negative":     {with(all(), "proc/uptime", "1.00 1.00\n"), "begin=5", pressure},
		"no pressure":  {map[string]string{"proc/uptime": now, "proc/1/stat": stat}, "", map[string]string{"sinceInitMs": "32450"}},
		"no full line": {map[string]string{"sys/fs/cgroup/cpu.pressure": "some avg10=0.00 total=2000\n"}, "", map[string]string{"cpuSomeMs": "2"}},
		"garbage": {map[string]string{"proc/uptime": "NaN", "proc/1/stat": "1 (x) S 0", "sys/fs/cgroup/io.pressure": "\nsome total=x\nfull total=-1000\nnone total=1\n"},
			"begin=1", map[string]string{}},
		"no stat":        {map[string]string{"proc/uptime": now}, "begin=1", map[string]string{}},
		"nothing at all": {nil, "", map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for path, text := range c.files {
				path = filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			times := Read(root, c.times)
			if got := attributes(t, times); !maps.Equal(got, c.want) {
				t.Errorf("got  %v\nwant %v", got, c.want)
			}
			if times.Known != (len(c.want) > 0) {
				t.Errorf("Known is %t", times.Known)
			}
		})
	}
}
