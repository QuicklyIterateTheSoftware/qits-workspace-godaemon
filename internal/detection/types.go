package detection

import (
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

// The shapes of the API, as docs/openapi.yml has them.
type (
	Detection           = apigen.Detection
	DetectionProject    = apigen.DetectionProject
	FrameworkMembership = apigen.FrameworkMembership
	FileLink            = apigen.FileLink
	TestLink            = apigen.TestLink
	ComponentMap        = apigen.ComponentMap
	ComponentMapEntry   = apigen.ComponentMapEntry
	ComponentSelector   = apigen.ComponentSelector
)

// DeclaredFramework represents one frameworks[] hint declared in repository config.
type DeclaredFramework struct {
	Kind string
	Root string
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
