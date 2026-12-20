package files_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

func findEntry(entries []files.Entry, path string) (files.Entry, bool) {
	for _, e := range entries {
		if e.Path == path {
			return e, true
		}
	}
	return files.Entry{}, false
}

func TestLocalStatTypesWithoutFollowingSymlinks(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "a.txt"), "hello")
	mustMkdir(t, filepath.Join(root, "sub"))
	if err := os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}

	lfs := files.NewLocalWorkspaceFiles(root)
	if lfs.Root() != root {
		t.Fatalf("Root() = %q, want %q", lfs.Root(), root)
	}

	f := lfs.Stat("a.txt")
	if f.Type != files.EntryFile || f.Size != 5 {
		t.Fatalf("stat(a.txt) = %+v, want FILE size 5", f)
	}
	if got := lfs.Stat("sub").Type; got != files.EntryDirectory {
		t.Fatalf("stat(sub).Type = %v, want DIRECTORY", got)
	}
	if got := lfs.Stat("link.txt").Type; got != files.EntrySymlink {
		t.Fatalf("stat(link.txt).Type = %v, want SYMLINK", got)
	}
	missing := lfs.Stat("nope.txt")
	if missing.Type != files.EntryMissing || missing.Size != 0 {
		t.Fatalf("stat(nope.txt) = %+v, want MISSING size 0", missing)
	}
}

func TestLocalListImmediateChildrenWithCounts(t *testing.T) {
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "node_modules/pkg"))
	mustWrite(t, filepath.Join(root, "node_modules/top.js"), "x\n")
	mustWrite(t, filepath.Join(root, "node_modules/pkg/index.js"), "y\n")

	entries, err := files.NewLocalWorkspaceFiles(root).List("node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2: %+v", len(entries), entries)
	}

	fileEntry, ok := findEntry(entries, "node_modules/top.js")
	if !ok || fileEntry.Type != files.EntryFile || fileEntry.Size != 2 || fileEntry.ChildCount != 0 {
		t.Fatalf("unexpected file entry: %+v (ok=%v)", fileEntry, ok)
	}
	dirEntry, ok := findEntry(entries, "node_modules/pkg")
	if !ok || dirEntry.Type != files.EntryDirectory || dirEntry.ChildCount != 1 {
		t.Fatalf("unexpected dir entry: %+v (ok=%v)", dirEntry, ok)
	}
}

func TestLocalListReportsSymlinkedDirAsLinkWithoutCounting(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	mustMkdir(t, filepath.Join(root, "dir"))
	mustWrite(t, filepath.Join(outside, "one.txt"), "1")
	mustWrite(t, filepath.Join(outside, "two.txt"), "2")
	if err := os.Symlink(outside, filepath.Join(root, "dir/escape")); err != nil {
		t.Fatal(err)
	}

	entries, err := files.NewLocalWorkspaceFiles(root).List("dir")
	if err != nil {
		t.Fatal(err)
	}
	link, ok := findEntry(entries, "dir/escape")
	if !ok || link.Type != files.EntrySymlink || link.ChildCount != 0 {
		t.Fatalf("unexpected link entry: %+v (ok=%v)", link, ok)
	}
}

func TestLocalChildCountOneLevelOnlyAndZeroForMissing(t *testing.T) {
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "a/b/c"))
	mustWrite(t, filepath.Join(root, "a/one.txt"), "1")
	mustWrite(t, filepath.Join(root, "a/b/deep.txt"), "2")

	lfs := files.NewLocalWorkspaceFiles(root)
	if got := lfs.ChildCount("a"); got != 2 {
		t.Fatalf("ChildCount(a) = %d, want 2", got)
	}
	if got := lfs.ChildCount("missing"); got != 0 {
		t.Fatalf("ChildCount(missing) = %d, want 0", got)
	}
}

func TestLocalResolvesInsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	mustMkdir(t, filepath.Join(root, "src/main"))
	mustWrite(t, filepath.Join(root, "src/main/App.java"), "x")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "top secret")

	if err := os.Symlink(filepath.Join(root, "src/main/App.java"), filepath.Join(root, "inside-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "gone.txt"), filepath.Join(root, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "loop-b"), filepath.Join(root, "loop-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "loop-a"), filepath.Join(root, "loop-b")); err != nil {
		t.Fatal(err)
	}

	lfs := files.NewLocalWorkspaceFiles(root)
	for _, okPath := range []string{"src/main/App.java", "src", "inside-link", ""} {
		if !lfs.ResolvesInsideRoot(okPath) {
			t.Errorf("ResolvesInsideRoot(%q) = false, want true", okPath)
		}
	}
	for _, badPath := range []string{"escape-file", "escape-dir", "escape-dir/secret.txt", "does-not-exist", "broken", "loop-a"} {
		if lfs.ResolvesInsideRoot(badPath) {
			t.Errorf("ResolvesInsideRoot(%q) = true, want false", badPath)
		}
	}
}

func TestLocalResolvesInsideRootRejectsSiblingPrefix(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	sibling := filepath.Join(parent, "ws-evil")
	mustMkdir(t, root)
	mustMkdir(t, sibling)
	mustWrite(t, filepath.Join(sibling, "secret.txt"), "top secret")
	if err := os.Symlink(sibling, filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}

	lfs := files.NewLocalWorkspaceFiles(root)
	if lfs.ResolvesInsideRoot("evil/secret.txt") {
		t.Fatal("sibling sharing root name prefix must be rejected")
	}
}

func TestLocalReadRawBytesAndMissingError(t *testing.T) {
	root := t.TempDir()
	blob := []byte{1, 2, 0, 3, 0xFF}
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "text.txt"), "a\r\nb")

	lfs := files.NewLocalWorkspaceFiles(root)
	gotBlob, err := lfs.Read("blob.bin")
	if err != nil || !bytes.Equal(gotBlob, blob) {
		t.Fatalf("Read(blob.bin) = %v, %v; want %v", gotBlob, err, blob)
	}
	gotText, err := lfs.Read("text.txt")
	if err != nil || string(gotText) != "a\r\nb" {
		t.Fatalf("Read(text.txt) = %q, %v; want %q", gotText, err, "a\r\nb")
	}
	_, err = lfs.Read("nope.txt")
	var fe *files.Error
	if !errors.As(err, &fe) || fe.Status() != 500 {
		t.Fatalf("Read(nope.txt) err = %v, want *files.Error with status 500", err)
	}
}

func TestLocalGitCombinedOutputAndError(t *testing.T) {
	root := t.TempDir()
	lfs := files.NewLocalWorkspaceFiles(root)
	if _, err := lfs.Git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "tracked.txt"), "x\n")

	out, err := lfs.Git("ls-files", "--others", "--exclude-standard")
	if err != nil || !strings.Contains(out, "tracked.txt") {
		t.Fatalf("git ls-files = %q, %v", out, err)
	}
	_, err = lfs.Git("no-such-subcommand")
	var fe *files.Error
	if !errors.As(err, &fe) || fe.Status() != 500 || !strings.Contains(fe.Error(), "no-such-subcommand") {
		t.Fatalf("expected 500 error containing stderr, got %v", err)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
