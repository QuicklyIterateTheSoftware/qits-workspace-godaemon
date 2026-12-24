package files

import (
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// EntryType identifies the kind of a filesystem entry without following symlinks.
type EntryType int

const (
	EntryMissing EntryType = iota
	EntryFile
	EntryDirectory
	EntrySymlink
	EntryOther
)

// Entry describes one filesystem entry relative to the workspace root.
type Entry struct {
	Path       string
	Type       EntryType
	Size       int64
	ChildCount int
}

// WorkspaceFiles is the read-only filesystem seam over a single workspace checkout.
// All paths are workspace-root-relative.
type WorkspaceFiles interface {
	// Git runs `git <args>` in the workspace root and returns combined stdout+stderr,
	// returning an error on a non-zero exit.
	Git(args ...string) (string, error)

	// Stat returns the type and size of path without following symlinks.
	// Returns EntryMissing (with zero size and childCount) when the path does not exist.
	Stat(path string) Entry

	// List lists a directory one level deep. Immediate subdirectories carry their ChildCount.
	// Symlinked directories are reported as EntrySymlink and never descended into.
	List(dir string) ([]Entry, error)

	// ChildCount returns the immediate-child count of a directory (one level, never recursive).
	ChildCount(dir string) int

	// ResolvesInsideRoot reports whether path resolves — following every intermediate and final
	// symlink — to a location still inside the workspace root. Returns false for missing paths
	// and broken or looping symlinks.
	ResolvesInsideRoot(path string) bool

	// Read returns the raw bytes of a regular file.
	Read(path string) ([]byte, error)
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	LazyDir     = apigen.LazyDir
	FileListing = apigen.FileListing
	FileContent = apigen.FileContent
)

// LazyDirectoryStrategy decides which directories are returned as collapsed lazy stubs.
type LazyDirectoryStrategy interface {
	ID() string
	LazyDirectories(files WorkspaceFiles, scan TreeScan) ([]string, error)
}

// TreeScan is the result of walking the superproject and all initialized submodules.
type TreeScan struct {
	EagerPaths              []string
	InitializedSubmodules   []string
	UninitializedSubmodules []string
}
