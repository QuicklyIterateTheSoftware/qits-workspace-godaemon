package detection

import (
	"strings"
	"sync/atomic"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

type cachedComponentMap struct {
	marker string
	cm     ComponentMap
}

// ComponentMapService scans the working tree for Angular @Component declarations
// across the superproject and initialized submodules, cached behind a working-tree marker.
type ComponentMapService struct {
	files  files.WorkspaceFiles
	cached atomic.Pointer[cachedComponentMap]
}

// NewComponentMapService creates a ComponentMapService over f.
func NewComponentMapService(f files.WorkspaceFiles) *ComponentMapService {
	return &ComponentMapService{files: f}
}

// ComponentMap returns the workspace's component map, served from cache while marker is unchanged.
// A tree without components (or a non-Angular repository) yields an empty map, never an error.
func (s *ComponentMapService) ComponentMap(marker string) ComponentMap {
	if hit := s.cached.Load(); hit != nil && hit.marker == marker {
		return hit.cm
	}
	cm := s.scan()
	s.cached.Store(&cachedComponentMap{marker: marker, cm: cm})
	return cm
}

// Invalidate drops the cached scan so the next ComponentMap call rescans.
func (s *ComponentMapService) Invalidate() {
	s.cached.Store(nil)
}

func (s *ComponentMapService) scan() ComponentMap {
	components := make([]ComponentMapEntry, 0)
	for _, path := range s.candidateFiles() {
		if !s.files.ResolvesInsideRoot(path) {
			continue
		}
		data, err := s.files.Read(path)
		if err != nil {
			continue
		}
		components = append(components, ParseAngularComponents(path, string(data))...)
	}
	return ComponentMap{
		Framework:  "angular",
		Components: components,
	}
}

func (s *ComponentMapService) candidateFiles() []string {
	candidates := s.grepComponents("")
	tree, err := files.ScanTree(s.files)
	if err == nil {
		for _, sub := range tree.InitializedSubmodules {
			candidates = append(candidates, s.grepComponents(sub)...)
		}
	}
	return candidates
}

func (s *ComponentMapService) grepComponents(prefix string) []string {
	dir := prefix
	if dir == "" {
		dir = "."
	}
	output, err := s.files.Git("-C", dir, "grep", "-l", "--untracked", "-e", "@Component", "--", "*.ts")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range files.SplitLines(output) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasSuffix(trimmed, ".spec.ts") {
			continue
		}
		if prefix != "" {
			trimmed = prefix + "/" + trimmed
		}
		out = append(out, trimmed)
	}
	return out
}
