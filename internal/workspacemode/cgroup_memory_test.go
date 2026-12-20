package workspacemode

import (
	"testing"
)

func TestCgroupMemoryParsing(t *testing.T) {
	dir := t.TempDir()
	cm := NewCgroupMemory(dir)
	if _, ok := cm.OOMKills(); ok {
		t.Error("expected missing memory.events to return false")
	}
	if _, ok := cm.LimitBytes(); ok {
		t.Error("expected missing memory.max to return false")
	}

	writeTestFile(t, dir+"/memory.events", "low 0\nhigh 1\nmax 2\noom 3\noom_kill 7\noom_group_kill 0\n")
	kills, ok := cm.OOMKills()
	if !ok || kills != 7 {
		t.Errorf("OOMKills = (%d, %v), want (7, true)", kills, ok)
	}

	writeTestFile(t, dir+"/memory.max", "max\n")
	if _, ok := cm.LimitBytes(); ok {
		t.Error("expected 'max' to return false")
	}

	writeTestFile(t, dir+"/memory.max", "4294967296\n")
	limit, ok := cm.LimitBytes()
	if !ok || limit != 4294967296 {
		t.Errorf("LimitBytes = (%d, %v), want (4294967296, true)", limit, ok)
	}

	writeTestFile(t, dir+"/memory.max", "not-a-number\n")
	if _, ok := cm.LimitBytes(); ok {
		t.Error("expected invalid memory.max to return false")
	}
}

func TestDescribeMemoryBytes(t *testing.T) {
	cases := map[int64]string{
		4 << 30:                 "4 GiB",
		(1 << 30) + (512 << 20): "1.5 GiB",
		512 << 20:               "512 MiB",
		12345:                   "12345 bytes",
	}
	for in, want := range cases {
		if got := DescribeMemoryBytes(in); got != want {
			t.Errorf("DescribeMemoryBytes(%d) = %q, want %q", in, got, want)
		}
	}
}
