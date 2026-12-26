package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/startup"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry/receiver"
)

func TestTheContainerStartTimes(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys/fs/cgroup"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sys/fs/cgroup/io.pressure"), []byte("some total=2000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := startRoot
	startRoot = root
	defer func() { startRoot = before }()

	r := receiver.New(t, nil)
	out := runWith(t, modeWorkspace, "true", map[string]string{startup.Variable: "begin=1 anchors=20"}, "", nil)
	lines := strings.Split(out, "\n")
	if strings.Count(out, "container start times") != 1 || len(lines) < 2 ||
		!strings.Contains(lines[1], `"msg":"container start times","steps":"anchors=20","ioSomeMs":2}`) {
		t.Errorf("the log is\n%s", out)
	}
	if records := r.Records(); len(records) < 2 || records[1].Attributes["steps"] != "anchors=20" || records[1].Attributes["ioSomeMs"] != "int_value:2" {
		t.Errorf("exported %v", records)
	}
	if value, ok := os.LookupEnv(startup.Variable); ok {
		t.Errorf("the variable is still %q", value)
	}
}
