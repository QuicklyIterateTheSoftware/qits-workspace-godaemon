package detection

import "qits.wohlben.eu/qits-workspace-godaemon/internal/files"

// Detection is the full framework/project/test-link metadata returned by GET .../detection.
type Detection struct {
	Projects   []DetectionProject    `json:"projects"`
	Frameworks []FrameworkMembership `json:"frameworks"`
	Links      []FileLink            `json:"links"`
	Generation string                `json:"generation"`
}

// DetectionProject represents one detected project root.
type DetectionProject struct {
	Root        string `json:"root"`
	FrameworkID string `json:"frameworkId"`
	Label       string `json:"label"`
}

// FrameworkMembership holds the resolved member path set for one detected project root.
type FrameworkMembership struct {
	FrameworkID string   `json:"frameworkId"`
	Root        string   `json:"root"`
	Label       string   `json:"label"`
	MemberPaths []string `json:"memberPaths"`
}

// FileLink maps a source file to its detected test files and owning project root.
// ProjectRoot is nil (omitted in JSON) when no project owns the file; empty string "" is preserved for repo root.
type FileLink struct {
	Path        string     `json:"path"`
	Tests       []TestLink `json:"tests"`
	ProjectRoot *string    `json:"projectRoot,omitempty"`
}

// TestLink identifies a linked test file and its detected runner kind(s).
type TestLink struct {
	Path  string   `json:"path"`
	Kinds []string `json:"kinds"`
}

// DeclaredFramework represents one frameworks[] hint declared in repository config.
type DeclaredFramework struct {
	Kind string
	Root string
}

// ComponentMap is the envelope returned by GET .../component-map.
type ComponentMap struct {
	Framework  string              `json:"framework"`
	Components []ComponentMapEntry `json:"components"`
}

// ComponentMapEntry represents one UI component with its source files and pre-parsed selectors.
type ComponentMapEntry struct {
	ClassName     string              `json:"className"`
	ComponentFile string              `json:"componentFile"`
	TemplateFile  *string             `json:"templateFile,omitempty"`
	StyleFiles    []string            `json:"styleFiles"`
	Selectors     []ComponentSelector `json:"selectors"`
}

// ComponentSelector is one pre-parsed alternative of a component selector.
type ComponentSelector struct {
	Element   *string `json:"element,omitempty"`
	Attribute *string `json:"attribute,omitempty"`
}

// TreeGenerationOf returns the structural generation token for an already-normalized sorted path list.
// It delegates to files.Fingerprint so /files and /detection are guaranteed byte-identical.
func TreeGenerationOf(normalizedSortedPaths []string) string {
	return files.Fingerprint(normalizedSortedPaths)
}

// NormalizeTreePaths drops blank lines, deduplicates, and sorts raw `git ls-files` output.
func NormalizeTreePaths(lsFilesOutput string) []string {
	return files.NormalizeLSFilesOutput(lsFilesOutput)
}
