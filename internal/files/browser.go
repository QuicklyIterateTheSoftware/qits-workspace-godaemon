package files

import (
	"bytes"
	"cmp"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/enum"
	"slices"
	"strings"
)

// MaxContentBytes is the viewer size cap. Files larger than this degrade to Binary: true with nil Content.
const MaxContentBytes int64 = 2_000_000

// Browser provides read-only file tree browsing and content reading over a WorkspaceFiles checkout.
type Browser struct {
	files              WorkspaceFiles
	lazyStrategies     []LazyDirectoryStrategy
	lazinessStrategyID string
}

// NewBrowser constructs a Browser with the default GitignoreLazyDirectoryStrategy.
func NewBrowser(files WorkspaceFiles) *Browser {
	return NewBrowserWithStrategies(
		files,
		[]LazyDirectoryStrategy{NewGitignoreLazyDirectoryStrategy()},
		GitignoreStrategyID,
	)
}

// NewBrowserWithStrategies constructs a Browser with explicit laziness strategies and selected id.
func NewBrowserWithStrategies(files WorkspaceFiles, strategies []LazyDirectoryStrategy, strategyID string) *Browser {
	copied := make([]LazyDirectoryStrategy, len(strategies))
	copy(copied, strategies)
	return &Browser{
		files:              files,
		lazyStrategies:     copied,
		lazinessStrategyID: strategyID,
	}
}

// ListFiles lists one level of the workspace tree. An empty or blank path lists the root;
// a non-empty path lists that single directory level.
func (b *Browser) ListFiles(path string) (FileListing, error) {
	if strings.TrimSpace(path) == "" {
		return b.listRoot()
	}
	return b.listDirectory(path)
}

func (b *Browser) listRoot() (FileListing, error) {
	scan, err := ScanTree(b.files)
	if err != nil {
		return FileListing{}, err
	}
	strat, err := b.strategy()
	if err != nil {
		return FileListing{}, err
	}
	dirs, err := strat.LazyDirectories(b.files, scan)
	if err != nil {
		return FileListing{}, err
	}

	lazyDirs := make([]LazyDir, 0, len(dirs)+len(scan.UninitializedSubmodules))
	for _, dir := range dirs {
		lazyDirs = append(lazyDirs, LazyDir{
			Path:       dir,
			ChildCount: int64(b.files.ChildCount(dir)),
		})
	}
	for _, sub := range scan.UninitializedSubmodules {
		lazyDirs = append(lazyDirs, LazyDir{
			Path:       sub,
			ChildCount: int64(b.files.ChildCount(sub)),
		})
	}
	slices.SortFunc(lazyDirs, func(a, b LazyDir) int {
		return cmp.Compare(a.Path, b.Path)
	})
	paths := scan.EagerPaths
	if paths == nil {
		paths = []string{}
	}
	return FileListing{
		Paths:      paths,
		LazyDirs:   lazyDirs,
		Generation: Fingerprint(paths),
	}, nil
}

func (b *Browser) listDirectory(path string) (FileListing, error) {
	if path == ".git" || strings.HasPrefix(path, ".git/") {
		return FileListing{}, invalidPathError("Cannot list the .git directory")
	}
	if err := requireSafeRelativePath(path); err != nil {
		return FileListing{}, err
	}
	stat := b.files.Stat(path)
	switch stat.Type {
	case EntryMissing:
		return FileListing{}, notFoundError("Directory not found: " + path)
	case EntrySymlink:
		return FileListing{}, invalidPathError("Invalid directory path: " + path)
	case EntryFile, EntryOther:
		return FileListing{}, invalidPathError("Not a directory: " + path)
	case EntryDirectory:
	}
	if !b.files.ResolvesInsideRoot(path) {
		return FileListing{}, invalidPathError("Invalid directory path: " + path)
	}

	children, err := b.files.List(path)
	if err != nil {
		return FileListing{}, err
	}
	eager := make([]string, 0)
	dirs := make([]LazyDir, 0)
	for _, child := range children {
		switch child.Type {
		case EntryFile:
			eager = append(eager, child.Path)
		case EntryDirectory:
			dirs = append(dirs, LazyDir{Path: child.Path, ChildCount: int64(child.ChildCount)})
		default:
			// SYMLINK and OTHER skipped — never followed or surfaced.
		}
	}
	slices.Sort(eager)
	slices.SortFunc(dirs, func(a, b LazyDir) int {
		return cmp.Compare(a.Path, b.Path)
	})
	gen, err := ComputeFingerprint(b.files)
	if err != nil {
		return FileListing{}, err
	}
	return FileListing{
		Paths:      eager,
		LazyDirs:   dirs,
		Generation: gen,
	}, nil
}

func (b *Browser) strategy() (LazyDirectoryStrategy, error) {
	for _, s := range b.lazyStrategies {
		if s.ID() == b.lazinessStrategyID {
			return s, nil
		}
	}
	return nil, internalError("Unknown file-tree laziness strategy: "+b.lazinessStrategyID, nil)
}

// ReadFile reads a single file's working-tree content with strict guard ordering:
// lexical check -> lstat type check -> symlink containment -> size cap -> binary sniff.
func (b *Browser) ReadFile(path string) (FileContent, error) {
	if strings.TrimSpace(path) == "" {
		return FileContent{}, invalidPathError("File path is required")
	}
	if err := requireSafeRelativePath(path); err != nil {
		return FileContent{}, err
	}
	stat := b.files.Stat(path)
	switch stat.Type {
	case EntryMissing, EntryDirectory, EntryOther:
		return FileContent{}, notFoundError("File not found: " + path)
	case EntrySymlink:
		return FileContent{}, invalidPathError("Invalid file path: " + path)
	case EntryFile:
	}
	if !b.files.ResolvesInsideRoot(path) {
		return FileContent{}, invalidPathError("Invalid file path: " + path)
	}
	if stat.Size > MaxContentBytes {
		return FileContent{Path: path, Binary: true}, nil
	}
	data, err := b.files.Read(path)
	if err != nil {
		return FileContent{}, err
	}
	if isBinary(data) {
		return FileContent{Path: path, Binary: true}, nil
	}
	text := string(data)
	return FileContent{Path: path, Binary: false, Content: enum.JSON(text)}, nil
}

func requireSafeRelativePath(path string) error {
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, "\\") || strings.IndexByte(path, 0) >= 0 {
		return invalidPathError("Invalid file path: " + path)
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." {
			return invalidPathError("Invalid file path: " + path)
		}
	}
	return nil
}

func isBinary(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0
}
