package files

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

// LazyDir is a collapsed directory stub whose contents are fetched on demand.
type LazyDir struct {
	Path       string `json:"path"`
	ChildCount int    `json:"childCount"`
}

// FileListing represents one level of the workspace file tree alongside the whole-tree generation token.
type FileListing struct {
	Paths      []string  `json:"paths"`
	LazyDirs   []LazyDir `json:"lazyDirs"`
	Generation string    `json:"generation"`
}

// FileContent represents the contents of a single file in the workspace working tree.
// Content is nil (omitted in JSON) when Binary is true (NUL bytes or over MaxContentBytes).
type FileContent struct {
	Path    string  `json:"path"`
	Binary  bool    `json:"binary"`
	Content *string `json:"content,omitempty"`
}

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
