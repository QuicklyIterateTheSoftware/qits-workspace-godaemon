package files

import (
	"slices"
	"strings"
)

// GitignoreStrategyID is the default laziness strategy id.
const GitignoreStrategyID = "gitignore"

// GitignoreLazyDirectoryStrategy treats wholly-gitignored directories as lazy stubs
// using `git ls-files --others --ignored --exclude-standard --directory --no-empty-directory`.
type GitignoreLazyDirectoryStrategy struct{}

// NewGitignoreLazyDirectoryStrategy creates a new GitignoreLazyDirectoryStrategy.
func NewGitignoreLazyDirectoryStrategy() GitignoreLazyDirectoryStrategy {
	return GitignoreLazyDirectoryStrategy{}
}

// ID returns "gitignore".
func (GitignoreLazyDirectoryStrategy) ID() string {
	return GitignoreStrategyID
}

// LazyDirectories returns the sorted, deduplicated workspace-root-relative gitignored directories
// across the superproject and all initialized submodules.
func (GitignoreLazyDirectoryStrategy) LazyDirectories(files WorkspaceFiles, scan TreeScan) ([]string, error) {
	dirs, err := ignoredDirectories(files, "")
	if err != nil {
		return nil, internalError("Failed to resolve lazy directories: "+err.Error(), err)
	}
	for _, submodule := range scan.InitializedSubmodules {
		subDirs, subErr := ignoredDirectories(files, submodule)
		if subErr != nil {
			// A failing submodule contributes no stubs rather than failing the listing.
			continue
		}
		dirs = append(dirs, subDirs...)
	}
	if len(dirs) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	slices.Sort(out)
	return out, nil
}

func ignoredDirectories(files WorkspaceFiles, prefix string) ([]string, error) {
	dir := prefix
	if dir == "" {
		dir = "."
	}
	output, err := files.Git(
		"-C", dir,
		"ls-files",
		"--others",
		"--ignored",
		"--exclude-standard",
		"--directory",
		"--no-empty-directory",
	)
	if err != nil {
		return nil, err
	}
	var result []string
	for _, line := range SplitLines(output) {
		if !strings.HasSuffix(line, "/") {
			continue
		}
		trimmed := line[:len(line)-1]
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		result = append(result, prefixedPath(prefix, trimmed))
	}
	return result, nil
}
