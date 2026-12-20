package files

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

const maxSubmoduleDepth = 10

// SplitLines splits text into lines matching Java's String.lines() semantics:
// handles \n, \r\n, and \r line terminators, and does not emit a trailing empty
// line for a terminating newline.
func SplitLines(s string) []string {
	if s == "" {
		return []string{}
	}
	lines := make([]string, 0)
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			lines = append(lines, s[start:i])
			start = i + 1
		case '\r':
			lines = append(lines, s[start:i])
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// NormalizeLSFilesOutput normalizes raw `git ls-files` output by dropping blank lines,
// deduplicating, and sorting lexicographically.
func NormalizeLSFilesOutput(lsFilesOutput string) []string {
	return NormalizePaths(SplitLines(lsFilesOutput))
}

// NormalizePaths drops blank paths, deduplicates, and sorts lexicographically.
func NormalizePaths(paths []string) []string {
	if len(paths) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// Fingerprint returns the lowercase hex SHA-256 of the newline-joined normalized sorted path list.
func Fingerprint(normalizedSortedPaths []string) string {
	sum := sha256.Sum256([]byte(strings.Join(normalizedSortedPaths, "\n")))
	return hex.EncodeToString(sum[:])
}

// ComputeFingerprint walks the tree (including initialized submodules) and fingerprints it.
func ComputeFingerprint(files WorkspaceFiles) (string, error) {
	scan, err := ScanTree(files)
	if err != nil {
		return "", err
	}
	return Fingerprint(scan.EagerPaths), nil
}

// ScanTree enumerates the superproject and every initialized submodule recursively.
// Uninitialized, too-deep, or broken submodules degrade into UninitializedSubmodules
// rather than failing the scan; only a superproject git failure propagates.
func ScanTree(files WorkspaceFiles) (TreeScan, error) {
	eager := make([]string, 0)
	initialized := make([]string, 0)
	uninitialized := make([]string, 0)
	if err := walkTree(files, "", 0, &eager, &initialized, &uninitialized); err != nil {
		return TreeScan{}, err
	}
	return TreeScan{
		EagerPaths:              NormalizePaths(eager),
		InitializedSubmodules:   initialized,
		UninitializedSubmodules: uninitialized,
	}, nil
}

func walkTree(files WorkspaceFiles, prefix string, depth int, eager, initialized, uninitialized *[]string) error {
	tracked, err := lsFiles(files, prefix, "--cached", "--stage")
	if err != nil {
		return err
	}
	untracked, err := lsFiles(files, prefix, "--others", "--exclude-standard")
	if err != nil {
		return err
	}

	var gitlinks []string
	for _, line := range SplitLines(tracked) {
		tab := strings.IndexByte(line, '\t')
		if tab < 0 {
			continue
		}
		path := prefixedPath(prefix, line[tab+1:])
		if strings.HasPrefix(line, "160000 ") {
			gitlinks = append(gitlinks, path)
		} else {
			*eager = append(*eager, path)
		}
	}
	for _, line := range SplitLines(untracked) {
		if strings.TrimSpace(line) != "" {
			*eager = append(*eager, prefixedPath(prefix, line))
		}
	}

	for _, sub := range gitlinks {
		if depth+1 > maxSubmoduleDepth || files.Stat(sub+"/.git").Type == EntryMissing {
			*uninitialized = append(*uninitialized, sub)
			continue
		}
		var subEager, subInit, subUninit []string
		if err := walkTree(files, sub, depth+1, &subEager, &subInit, &subUninit); err != nil {
			*uninitialized = append(*uninitialized, sub)
			continue
		}
		*initialized = append(*initialized, sub)
		*eager = append(*eager, subEager...)
		*initialized = append(*initialized, subInit...)
		*uninitialized = append(*uninitialized, subUninit...)
	}
	return nil
}

func lsFiles(files WorkspaceFiles, prefix string, flags ...string) (string, error) {
	dir := prefix
	if dir == "" {
		dir = "."
	}
	args := make([]string, 0, 3+len(flags))
	args = append(args, "-C", dir, "ls-files")
	args = append(args, flags...)
	return files.Git(args...)
}

func prefixedPath(prefix, path string) string {
	if prefix == "" {
		return path
	}
	return prefix + "/" + path
}
