package files

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// LocalWorkspaceFiles implements WorkspaceFiles directly against a local directory tree.
// Relative paths are resolved without lexical normalization so callers' escape checks
// are not silently bypassed.
type LocalWorkspaceFiles struct {
	root string
}

// NewLocalWorkspaceFiles creates a LocalWorkspaceFiles rooted at root.
func NewLocalWorkspaceFiles(root string) *LocalWorkspaceFiles {
	return &LocalWorkspaceFiles{root: root}
}

// Root returns the workspace root directory.
func (l *LocalWorkspaceFiles) Root() string {
	return l.root
}

func (l *LocalWorkspaceFiles) resolveRaw(rel string) string {
	if rel == "" {
		return l.root
	}
	return l.root + string(filepath.Separator) + rel
}

// Git executes `git <args>` in the workspace root with stdout and stderr combined.
func (l *LocalWorkspaceFiles) Git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = l.root
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", internalError(
				fmt.Sprintf("git failed [%d]: git %s\n%s", exitErr.ExitCode(), strings.Join(args, " "), string(out)),
				err,
			)
		}
		return "", internalError(
			fmt.Sprintf("Failed to run: git %s: %v", strings.Join(args, " "), err),
			err,
		)
	}
	return string(out), nil
}

// Stat returns the type and size of path without following symlinks.
func (l *LocalWorkspaceFiles) Stat(path string) Entry {
	info, err := os.Lstat(l.resolveRaw(path))
	if err != nil {
		return Entry{Path: path, Type: EntryMissing}
	}
	typ := entryTypeOf(info.Mode())
	var size int64
	if typ == EntryFile {
		size = info.Size()
	}
	return Entry{Path: path, Type: typ, Size: size}
}

// List returns the immediate children of dir without following symlinks.
func (l *LocalWorkspaceFiles) List(dir string) ([]Entry, error) {
	target := l.resolveRaw(dir)
	f, err := os.Open(target)
	if err != nil {
		return nil, internalError("Failed to list directory: "+dir, err)
	}
	defer f.Close()

	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, internalError("Failed to list directory: "+dir, err)
	}

	entries := make([]Entry, 0, len(names))
	for _, name := range names {
		childPath := target + string(filepath.Separator) + name
		info, err := os.Lstat(childPath)
		if err != nil {
			// Entry vanished between readdir and lstat — skip it.
			continue
		}
		typ := entryTypeOf(info.Mode())
		rel := prefixedPath(dir, name)
		if dir == "" {
			rel = name
		}
		// Ensure forward-slash root-relative path even if childPath contained backslashes.
		rel = filepath.ToSlash(rel)
		var size int64
		var children int
		switch typ {
		case EntryFile:
			size = info.Size()
		case EntryDirectory:
			children = countChildren(childPath)
		}
		entries = append(entries, Entry{
			Path:       rel,
			Type:       typ,
			Size:       size,
			ChildCount: children,
		})
	}
	return entries, nil
}

// ChildCount returns the immediate-child count of dir (one level only, 0 if unreadable).
func (l *LocalWorkspaceFiles) ChildCount(dir string) int {
	return countChildren(l.resolveRaw(dir))
}

// ResolvesInsideRoot canonicalizes both root and target (following all symlinks) and
// verifies component-wise that target stays within root.
func (l *LocalWorkspaceFiles) ResolvesInsideRoot(path string) bool {
	absRoot, err := filepath.Abs(l.root)
	if err != nil {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return false
	}
	realTarget, err := filepath.EvalSymlinks(l.resolveRaw(path))
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(realTarget)
	if err != nil {
		return false
	}
	if absTarget == realRoot {
		return true
	}
	if realRoot == string(filepath.Separator) {
		return strings.HasPrefix(absTarget, realRoot)
	}
	return strings.HasPrefix(absTarget, realRoot+string(filepath.Separator))
}

// Read returns the raw bytes of a regular file.
func (l *LocalWorkspaceFiles) Read(path string) ([]byte, error) {
	data, err := os.ReadFile(l.resolveRaw(path))
	if err != nil {
		return nil, internalError("Failed to read file: "+path, err)
	}
	return data, nil
}

func countChildren(dir string) int {
	f, err := os.Open(dir)
	if err != nil {
		return 0
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return 0
	}
	return len(names)
}

func entryTypeOf(mode os.FileMode) EntryType {
	if mode&os.ModeSymlink != 0 {
		return EntrySymlink
	}
	if mode.IsDir() {
		return EntryDirectory
	}
	if mode.IsRegular() {
		return EntryFile
	}
	return EntryOther
}
