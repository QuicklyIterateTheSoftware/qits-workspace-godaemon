package files_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

func initTestRepo(t *testing.T) (string, string, *files.LocalWorkspaceFiles, *files.Browser) {
	t.Helper()
	root := t.TempDir()
	outside := t.TempDir()
	lfs := files.NewLocalWorkspaceFiles(root)
	if _, err := lfs.Git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	return root, outside, lfs, files.NewBrowser(lfs)
}

func statusOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var fe *files.Error
	if !errors.As(err, &fe) {
		t.Fatalf("expected *files.Error, got %T: %v", err, err)
	}
	return fe.Status()
}

func onlyLazyDir(t *testing.T, listing files.FileListing, path string) files.LazyDir {
	t.Helper()
	for _, d := range listing.LazyDirs {
		if d.Path == path {
			return d
		}
	}
	t.Fatalf("no lazy dir %q in %+v", path, listing.LazyDirs)
	return files.LazyDir{}
}

func ignoredNodeModules(t *testing.T, root string) {
	t.Helper()
	mustWrite(t, filepath.Join(root, ".gitignore"), "node_modules/\n")
	mustWrite(t, filepath.Join(root, "keep.ts"), "x\n")
	mustWrite(t, filepath.Join(root, "node_modules/top.js"), "x\n")
	mustWrite(t, filepath.Join(root, "node_modules/pkg/index.js"), "y\n")
}

func submoduleFixture(t *testing.T, root, outside string, lfs *files.LocalWorkspaceFiles) {
	t.Helper()
	origin := filepath.Join(outside, "sub-origin")
	originGit := files.NewLocalWorkspaceFiles(origin)
	mustMkdir(t, filepath.Join(origin, "src"))
	if _, err := originGit.Git("init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(origin, "src/app.ts"), "x\n")
	mustWrite(t, filepath.Join(origin, ".gitignore"), "node_modules/\n")
	if _, err := originGit.Git("add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := originGit.Git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "i"); err != nil {
		t.Fatal(err)
	}
	if _, err := lfs.Git("-c", "protocol.file.allow=always", "submodule", "add", "--quiet", origin, "sub"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "sub/node_modules/pkg/index.js"), "y\n")
}

func TestListFilesTrackedAndUntracked(t *testing.T) {
	root, _, _, browser := initTestRepo(t)
	mustWrite(t, filepath.Join(root, "browse-me.txt"), "hello\n")

	l1, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := browser.ListFiles("  ")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(l1.Paths, "browse-me.txt") {
		t.Fatalf("expected browse-me.txt in %v", l1.Paths)
	}
	if !slices.Equal(l1.Paths, l2.Paths) {
		t.Fatalf("blank path listing mismatch: %v vs %v", l1.Paths, l2.Paths)
	}
}

func TestListFilesGitignoredDirectoryAsLazyStub(t *testing.T) {
	root, _, _, browser := initTestRepo(t)
	ignoredNodeModules(t, root)

	listing, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range listing.Paths {
		if strings.HasPrefix(p, "node_modules") {
			t.Fatalf("ignored dir leaked into eager paths: %v", listing.Paths)
		}
	}
	if got := onlyLazyDir(t, listing, "node_modules").ChildCount; got != 2 {
		t.Fatalf("childCount = %d, want 2", got)
	}

	sub, err := browser.ListFiles("node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sub.Paths, []string{"node_modules/top.js"}) {
		t.Fatalf("sub.Paths = %v, want [node_modules/top.js]", sub.Paths)
	}
	if got := onlyLazyDir(t, sub, "node_modules/pkg").ChildCount; got != 1 {
		t.Fatalf("nested childCount = %d, want 1", got)
	}
}

func TestListFilesSkipsSymlinks(t *testing.T) {
	root, outside, _, browser := initTestRepo(t)
	mustMkdir(t, filepath.Join(root, "dir"))
	mustWrite(t, filepath.Join(root, "dir/real.txt"), "x")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "top secret")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "dir/link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir/linkdir")); err != nil {
		t.Fatal(err)
	}

	listing, err := browser.ListFiles("dir")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(listing.Paths, []string{"dir/real.txt"}) || len(listing.LazyDirs) != 0 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
}

func TestListFilesWholeTreeGeneration(t *testing.T) {
	root, _, _, browser := initTestRepo(t)
	ignoredNodeModules(t, root)

	rootListing, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	subListing, err := browser.ListFiles("node_modules")
	if err != nil {
		t.Fatal(err)
	}
	if rootListing.Generation != subListing.Generation {
		t.Fatalf("generation mismatch: root=%s sub=%s", rootListing.Generation, subListing.Generation)
	}

	mustWrite(t, filepath.Join(root, "keep.ts"), "changed\n")
	afterEdit, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	if afterEdit.Generation != rootListing.Generation {
		t.Fatalf("content edit changed generation: %s -> %s", rootListing.Generation, afterEdit.Generation)
	}

	mustWrite(t, filepath.Join(root, "added.ts"), "x\n")
	afterAdd, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	if afterAdd.Generation == rootListing.Generation {
		t.Fatal("adding a file did not change generation")
	}
}

func TestSubmodulesEagerAndUninitialized(t *testing.T) {
	root, outside, lfs, browser := initTestRepo(t)
	submoduleFixture(t, root, outside, lfs)
	mustWrite(t, filepath.Join(root, "sub/notes.txt"), "wip\n")

	listing, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listing.Paths, "sub/src/app.ts") || !slices.Contains(listing.Paths, "sub/notes.txt") {
		t.Fatalf("submodule files missing from %v", listing.Paths)
	}
	if slices.Contains(listing.Paths, "sub") {
		t.Fatalf("gitlink path leaked into %v", listing.Paths)
	}
	if got := onlyLazyDir(t, listing, "sub/node_modules").ChildCount; got != 1 {
		t.Fatalf("sub/node_modules childCount = %d, want 1", got)
	}

	before := listing.Generation
	mustWrite(t, filepath.Join(root, "sub/added.ts"), "x\n")
	after, err := browser.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	if after.Generation == before {
		t.Fatal("submodule file addition did not change generation")
	}

	// Uninitialized submodule after plain clone becomes collapsed stub.
	if _, err := lfs.Git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "x"); err != nil {
		t.Fatal(err)
	}
	cloneDir := filepath.Join(outside, "clone")
	if _, err := lfs.Git("clone", "--quiet", root, cloneDir); err != nil {
		t.Fatal(err)
	}
	cloned := files.NewBrowser(files.NewLocalWorkspaceFiles(cloneDir))
	clonedListing, err := cloned.ListFiles("")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(clonedListing.Paths, "sub") {
		t.Fatalf("uninitialized gitlink leaked into %v", clonedListing.Paths)
	}
	if got := onlyLazyDir(t, clonedListing, "sub").ChildCount; got != 0 {
		t.Fatalf("uninitialized sub childCount = %d, want 0", got)
	}
	emptySub, err := cloned.ListFiles("sub")
	if err != nil || len(emptySub.Paths) != 0 {
		t.Fatalf("ListFiles(uninitialized sub) = %+v, %v", emptySub, err)
	}
}

type inflatedSize struct {
	delegate files.WorkspaceFiles
	size     int64
}

func (i inflatedSize) Git(args ...string) (string, error)    { return i.delegate.Git(args...) }
func (i inflatedSize) List(dir string) ([]files.Entry, error) { return i.delegate.List(dir) }
func (i inflatedSize) ChildCount(dir string) int              { return i.delegate.ChildCount(dir) }
func (i inflatedSize) ResolvesInsideRoot(path string) bool    { return i.delegate.ResolvesInsideRoot(path) }
func (i inflatedSize) Stat(path string) files.Entry {
	e := i.delegate.Stat(path)
	e.Size = i.size
	return e
}
func (i inflatedSize) Read(path string) ([]byte, error) {
	panic("oversized file must never be read: " + path)
}

func TestReadFileTextBinaryOversizedAndErrors(t *testing.T) {
	root, _, lfs, browser := initTestRepo(t)
	mustWrite(t, filepath.Join(root, "readme.md"), "# Title\n\nbody\n")
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), []byte{1, 2, 0, 3, 4}, 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "huge.log"), "small on disk\n")
	mustWrite(t, filepath.Join(root, "empty.txt"), "")
	mustMkdir(t, filepath.Join(root, "sub"))

	fc, err := browser.ReadFile("readme.md")
	if err != nil || fc.Binary || fc.Content == nil || *fc.Content != "# Title\n\nbody\n" {
		t.Fatalf("ReadFile(readme.md) = %+v, %v", fc, err)
	}

	// Empty text file must emit "content":"" (not omitted).
	empty, err := browser.ReadFile("empty.txt")
	if err != nil || empty.Binary || empty.Content == nil || *empty.Content != "" {
		t.Fatalf("ReadFile(empty.txt) = %+v, %v", empty, err)
	}
	rawEmpty, _ := json.Marshal(empty)
	if string(rawEmpty) != `{"path":"empty.txt","binary":false,"content":""}` {
		t.Fatalf("empty file JSON = %s", rawEmpty)
	}

	bin, err := browser.ReadFile("blob.bin")
	if err != nil || !bin.Binary || bin.Content != nil {
		t.Fatalf("ReadFile(blob.bin) = %+v, %v", bin, err)
	}
	rawBin, _ := json.Marshal(bin)
	if string(rawBin) != `{"path":"blob.bin","binary":true}` {
		t.Fatalf("binary file JSON = %s", rawBin)
	}

	strict := files.NewBrowser(inflatedSize{delegate: lfs, size: files.MaxContentBytes + 1})
	huge, err := strict.ReadFile("huge.log")
	if err != nil || !huge.Binary || huge.Content != nil {
		t.Fatalf("ReadFile(huge.log) = %+v, %v", huge, err)
	}

	_, err = browser.ReadFile("does-not-exist.txt")
	if got := statusOf(t, err); got != 404 {
		t.Fatalf("missing file status = %d, want 404", got)
	}
	if err.Error() != "File not found: does-not-exist.txt" {
		t.Fatalf("unexpected message: %q", err.Error())
	}

	_, err = browser.ReadFile("sub")
	if got := statusOf(t, err); got != 404 {
		t.Fatalf("dir as file status = %d, want 404", got)
	}
}

func TestPathSafetyGuards(t *testing.T) {
	root, outside, _, browser := initTestRepo(t)
	mustWrite(t, filepath.Join(root, "real.txt"), "safe\n")
	mustWrite(t, filepath.Join(root, "a-file.txt"), "hi\n")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "top secret")
	mustMkdir(t, filepath.Join(outside, "nested"))

	if err := os.Symlink(filepath.Join(root, "real.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape-dir")); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"../outside/config", "a/../../escape", "..", "/etc/passwd", `\etc\passwd`, "ok.txt\x00.png"} {
		_, err := browser.ReadFile(bad)
		if got := statusOf(t, err); got != 400 {
			t.Errorf("ReadFile(%q) status = %d, want 400", bad, got)
		}
		_, err = browser.ListFiles(bad)
		if got := statusOf(t, err); got != 400 {
			t.Errorf("ListFiles(%q) status = %d, want 400", bad, got)
		}
	}
	_, err := browser.ReadFile("")
	if got := statusOf(t, err); got != 400 {
		t.Errorf("ReadFile('') status = %d, want 400", got)
	}

	for _, sym := range []string{"link.txt", "escape-link", "escape-dir/secret.txt"} {
		_, err := browser.ReadFile(sym)
		if got := statusOf(t, err); got != 400 {
			t.Errorf("ReadFile(%q) status = %d, want 400", sym, got)
		}
	}
	for _, symDir := range []string{"escape-dir", "escape-dir/nested", ".git", ".git/config", "a-file.txt"} {
		_, err := browser.ListFiles(symDir)
		if got := statusOf(t, err); got != 400 {
			t.Errorf("ListFiles(%q) status = %d, want 400", symDir, got)
		}
	}
	_, err = browser.ListFiles("no-such-dir")
	if got := statusOf(t, err); got != 404 {
		t.Errorf("ListFiles(no-such-dir) status = %d, want 404", got)
	}
}

func TestUnknownLazinessStrategyReturns500(t *testing.T) {
	_, _, lfs, _ := initTestRepo(t)
	misconfigured := files.NewBrowserWithStrategies(
		lfs,
		[]files.LazyDirectoryStrategy{files.NewGitignoreLazyDirectoryStrategy()},
		"nonesuch",
	)
	_, err := misconfigured.ListFiles("")
	if got := statusOf(t, err); got != 500 {
		t.Fatalf("status = %d, want 500", got)
	}
}

func TestGoldenMasterFileListingAndContentJSON(t *testing.T) {
	const base = "/home/wohlben/code/qits-qits/components/qits-workspaces/qits-workspace-daemon/golden-masters/a-workspace-daemon-with-an-agent-whose-worktree-holds-files"
	wantListing, err := os.ReadFile(filepath.Join(base, "listFiles.json"))
	if err != nil {
		t.Skipf("golden master unavailable: %v", err)
	}
	wantRead, err := os.ReadFile(filepath.Join(base, "readFile.json"))
	if err != nil {
		t.Skipf("golden master unavailable: %v", err)
	}

	listing := files.FileListing{
		Paths: []string{
			".gitignore",
			".gitmodules",
			"README.md",
			"libs/child/lib.txt",
			"pom.xml",
			"src/main/java/app/Login.java",
			"src/test/java/app/LoginTest.java",
		},
		LazyDirs: []files.LazyDir{
			{Path: "node_modules", ChildCount: 2},
		},
		Generation: files.Fingerprint([]string{
			".gitignore",
			".gitmodules",
			"README.md",
			"libs/child/lib.txt",
			"pom.xml",
			"src/main/java/app/Login.java",
			"src/test/java/app/LoginTest.java",
		}),
	}
	gotListing, err := json.MarshalIndent(listing, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotListing)) != strings.TrimSpace(string(wantListing)) {
		t.Fatalf("listFiles.json mismatch:\ngot:\n%s\nwant:\n%s", gotListing, wantListing)
	}

	content := "package app;\n\nclass Login {\n  String user(String name) {\n    return name.strip();\n  }\n}\n"
	fc := files.FileContent{
		Path:    "src/main/java/app/Login.java",
		Binary:  false,
		Content: &content,
	}
	gotRead, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotRead)) != strings.TrimSpace(string(wantRead)) {
		t.Fatalf("readFile.json mismatch:\ngot:\n%s\nwant:\n%s", gotRead, wantRead)
	}
}
