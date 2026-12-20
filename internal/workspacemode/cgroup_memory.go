package workspacemode

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ContainerCgroupDir is the default cgroup v2 mount inside a container.
const ContainerCgroupDir = "/sys/fs/cgroup"

// CgroupMemory inspects cgroup v2 memory.events (oom_kill) and memory.max.
type CgroupMemory struct {
	dir string
}

// NewCgroupMemory returns a CgroupMemory reading from dir.
func NewCgroupMemory(dir string) *CgroupMemory {
	return &CgroupMemory{dir: dir}
}

// OOMKills returns the oom_kill count from memory.events, or (0, false) when unreadable/absent.
func (c *CgroupMemory) OOMKills() (int64, bool) {
	data, err := os.ReadFile(filepath.Join(c.dir, "memory.events"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 && parts[0] == "oom_kill" {
			n, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				return 0, false
			}
			return n, true
		}
	}
	return 0, false
}

// LimitBytes returns memory.max in bytes, or (0, false) when unlimited ("max") or unreadable.
func (c *CgroupMemory) LimitBytes() (int64, bool) {
	data, err := os.ReadFile(filepath.Join(c.dir, "memory.max"))
	if err != nil {
		return 0, false
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "max" || trimmed == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// DescribeMemoryBytes formats a byte cap as "4 GiB", "1.5 GiB", "512 MiB", or "<n> bytes".
func DescribeMemoryBytes(bytes int64) string {
	const (
		gib = int64(1) << 30
		mib = int64(1) << 20
	)
	if bytes >= gib && bytes%gib == 0 {
		return fmt.Sprintf("%d GiB", bytes/gib)
	}
	if bytes >= gib {
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(gib))
	}
	if bytes >= mib && bytes%mib == 0 {
		return fmt.Sprintf("%d MiB", bytes/mib)
	}
	return fmt.Sprintf("%d bytes", bytes)
}
