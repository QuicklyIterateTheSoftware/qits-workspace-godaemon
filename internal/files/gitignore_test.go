package files_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

func TestGitignoreStrategyReturnsIgnoredDirsSorted(t *testing.T) {
	root := t.TempDir()
	lfs := files.NewLocalWorkspaceFiles(root)
	if _, err := lfs.Git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".gitignore"), "node_modules/\ndist/\n")
	mustWrite(t, filepath.Join(root, "node_modules/pkg/a.js"), "x")
	mustWrite(t, filepath.Join(root, "dist/b.js"), "y")
	mustWrite(t, filepath.Join(root, "keep.ts"), "z")

	scan, err := files.ScanTree(lfs)
	if err != nil {
		t.Fatal(err)
	}
	strat := files.NewGitignoreLazyDirectoryStrategy()
	if strat.ID() != "gitignore" {
		t.Fatalf("ID() = %q, want gitignore", strat.ID())
	}
	dirs, err := strat.LazyDirectories(lfs, scan)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dist", "node_modules"}
	if !slices.Equal(dirs, want) {
		t.Fatalf("LazyDirectories() = %v, want %v", dirs, want)
	}
}

func TestGitignoreStrategyCollapsesWhollyIgnoredDirWithoutRecursing(t *testing.T) {
	root := t.TempDir()
	lfs := files.NewLocalWorkspaceFiles(root)
	if _, err := lfs.Git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".gitignore"), "node_modules/\n")
	mustWrite(t, filepath.Join(root, "node_modules/a/b/c/deep.js"), "x")

	scan, err := files.ScanTree(lfs)
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := files.NewGitignoreLazyDirectoryStrategy().LazyDirectories(lfs, scan)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"node_modules"}
	if !slices.Equal(dirs, want) {
		t.Fatalf("LazyDirectories() = %v, want %v", dirs, want)
	}
	for _, d := range dirs {
		if strings.HasPrefix(d, "node_modules/") {
			t.Fatalf("unexpected nested ignored dir %q", d)
		}
	}
}

func TestGitignoreStrategySkipsIgnoredFilesAndEmptyDirs(t *testing.T) {
	root := t.TempDir()
	lfs := files.NewLocalWorkspaceFiles(root)
	if _, err := lfs.Git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".gitignore"), "*.log\nbuild/\n")
	mustWrite(t, filepath.Join(root, "stray.log"), "l")
	mustMkdir(t, filepath.Join(root, "build"))

	scan, err := files.ScanTree(lfs)
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := files.NewGitignoreLazyDirectoryStrategy().LazyDirectories(lfs, scan)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 0 {
		t.Fatalf("expected no lazy dirs, got %v", dirs)
	}
}
