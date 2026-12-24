package detection

import (
	"encoding/json"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
	"regexp"
	"strings"
	"sync/atomic"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

var (
	quarkusRe = regexp.MustCompile(`(?i)quarkus`)
	litDepRe  = regexp.MustCompile(`"lit"\s*:`)
	jsExts    = []string{"ts", "mts", "cts", "js", "mjs", "cjs"}
)

type cachedDetection struct {
	marker    string
	detection Detection
}

// DetectionService produces framework/project/test-link metadata over a WorkspaceFiles checkout,
// cached behind a caller-supplied working-tree marker.
type DetectionService struct {
	files              files.WorkspaceFiles
	declaredFrameworks func() []DeclaredFramework
	cached             atomic.Pointer[cachedDetection]
}

// NewDetectionService constructs a DetectionService using marker-based detection only.
func NewDetectionService(f files.WorkspaceFiles) *DetectionService {
	return NewDetectionServiceWithDeclared(f, nil)
}

// NewDetectionServiceWithDeclared constructs a DetectionService that merges declared frameworks
// from declaredFn (may be nil) ahead of marker-detected projects.
func NewDetectionServiceWithDeclared(f files.WorkspaceFiles, declaredFn func() []DeclaredFramework) *DetectionService {
	if declaredFn == nil {
		declaredFn = func() []DeclaredFramework { return nil }
	}
	return &DetectionService{
		files:              f,
		declaredFrameworks: declaredFn,
	}
}

// Detect returns the workspace detection metadata, served from cache while marker is unchanged.
func (s *DetectionService) Detect(marker string) (Detection, error) {
	if hit := s.cached.Load(); hit != nil && hit.marker == marker {
		return hit.detection, nil
	}
	det, err := s.scan()
	if err != nil {
		return Detection{}, err
	}
	s.cached.Store(&cachedDetection{marker: marker, detection: det})
	return det, nil
}

// Invalidate drops the cached scan so the next Detect call rescans.
func (s *DetectionService) Invalidate() {
	s.cached.Store(nil)
}

func (s *DetectionService) scan() (Detection, error) {
	tree, err := files.ScanTree(s.files)
	if err != nil {
		return Detection{}, err
	}
	paths := tree.EagerPaths

	projects := s.mergeDeclaredFrameworks(s.filterLitCandidates(Detect(paths)))

	labelByRoot := make(map[string]string)
	runnerByRoot := make(map[string]string)

	projectViews := make([]DetectionProject, 0, len(projects))
	frameworks := make([]FrameworkMembership, 0, len(projects))
	for _, project := range projects {
		id := project.Descriptor.ID()
		label := s.label(project, labelByRoot)
		projectViews = append(projectViews, DetectionProject{
			Root:        project.Root,
			FrameworkID: id,
			Label:       label,
		})
		frameworks = append(frameworks, FrameworkMembership{
			FrameworkID: id,
			Root:        project.Root,
			Label:       label,
			MemberPaths: MemberPaths(project, paths),
		})
	}

	links := make([]FileLink, 0)
	for _, path := range paths {
		tests := LinkedTestsOf(path, projects, paths)
		if len(tests) == 0 {
			continue
		}
		owner := OwningProject(path, projects)
		var projectRoot json.RawMessage
		if owner != nil {
			projectRoot = enum.JSON(owner.Root)
		}
		testLinks := make([]TestLink, 0, len(tests))
		for _, t := range tests {
			testLinks = append(testLinks, TestLink{
				Path:  t,
				Kinds: s.testKinds(t, projects, runnerByRoot),
			})
		}
		links = append(links, FileLink{
			Path:        path,
			Tests:       testLinks,
			ProjectRoot: projectRoot,
		})
	}

	return Detection{
		Projects:   projectViews,
		Frameworks: frameworks,
		Links:      links,
		Generation: TreeGenerationOf(paths),
	}, nil
}

func (s *DetectionService) filterLitCandidates(detected []DetectedProject) []DetectedProject {
	kept := make([]DetectedProject, 0, len(detected))
	for _, project := range detected {
		if project.Descriptor.ID() == "ts-lit" {
			content, ok := s.readIfPresent(rooted(project.Root, "package.json"))
			if !ok || !litDepRe.MatchString(content) {
				continue
			}
		}
		kept = append(kept, project)
	}
	return kept
}

func (s *DetectionService) mergeDeclaredFrameworks(detected []DetectedProject) []DetectedProject {
	declared := s.safeDeclared()
	if len(declared) == 0 {
		return detected
	}
	merged := make([]DetectedProject, 0, len(declared)+len(detected))
	seen := make(map[string]struct{}, len(declared)+len(detected))
	for _, decl := range declared {
		desc := DescriptorByID(decl.Kind)
		if desc == nil {
			continue
		}
		root := normalizeRoot(decl.Root)
		key := desc.ID() + " " + root
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		merged = append(merged, DetectedProject{Root: root, Descriptor: desc})
	}
	for _, p := range detected {
		key := p.Descriptor.ID() + " " + p.Root
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		merged = append(merged, p)
	}
	return merged
}

func (s *DetectionService) safeDeclared() (res []DeclaredFramework) {
	defer func() {
		if recover() != nil {
			res = nil
		}
	}()
	return s.declaredFrameworks()
}

func normalizeRoot(root string) string {
	r := strings.TrimSpace(root)
	if r == "" || r == "." || r == "/" {
		return ""
	}
	r = strings.TrimLeft(r, "/")
	r = strings.TrimRight(r, "/")
	return r
}

func (s *DetectionService) label(project DetectedProject, memo map[string]string) string {
	if project.Descriptor.ID() != "java-quarkus" {
		return project.Descriptor.Label()
	}
	if cached, ok := memo[project.Root]; ok {
		return cached
	}
	lbl := project.Descriptor.Label()
	if content, ok := s.readIfPresent(rooted(project.Root, "pom.xml")); ok && quarkusRe.MatchString(content) {
		lbl = "Java / Quarkus"
	}
	memo[project.Root] = lbl
	return lbl
}

func (s *DetectionService) testKinds(testPath string, projects []DetectedProject, runnerByRoot map[string]string) []string {
	owner := OwningProject(testPath, projects)
	if owner != nil && owner.Descriptor.ID() == "java-quarkus" {
		return []string{"junit"}
	}
	if owner != nil && (owner.Descriptor.ID() == "ts-angular" || owner.Descriptor.ID() == "ts-lit") {
		if runner, ok := runnerByRoot[owner.Root]; ok {
			return []string{runner}
		}
		runner := s.detectRunner(owner.Root)
		runnerByRoot[owner.Root] = runner
		return []string{runner}
	}
	return []string{"unspecified"}
}

func (s *DetectionService) detectRunner(root string) string {
	if content, ok := s.readIfPresent(rooted(root, "angular.json")); ok {
		lower := strings.ToLower(content)
		if strings.Contains(content, "@angular/build:unit-test") || strings.Contains(lower, "vitest") {
			return "vitest"
		}
		if strings.Contains(content, ":karma") || strings.Contains(lower, "karma") {
			return "karma-jasmine"
		}
	}
	if s.configPresent(root, "vitest.config") {
		return "vitest"
	}
	if s.configPresent(root, "playwright.config") {
		return "playwright"
	}
	if s.configPresent(root, "cypress.config") {
		return "cypress"
	}
	if s.configPresent(root, "karma.conf") {
		return "karma-jasmine"
	}
	return "unspecified"
}

func (s *DetectionService) configPresent(root, base string) bool {
	for _, ext := range jsExts {
		if s.files.Stat(rooted(root, base+"."+ext)).Type == files.EntryFile {
			return true
		}
	}
	return false
}

func rooted(root, name string) string {
	if root == "" {
		return name
	}
	return root + "/" + name
}

func (s *DetectionService) readIfPresent(path string) (string, bool) {
	entry := s.files.Stat(path)
	if entry.Type != files.EntryFile || !s.files.ResolvesInsideRoot(path) {
		return "", false
	}
	data, err := s.files.Read(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}
