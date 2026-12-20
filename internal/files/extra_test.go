package files

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type fakeWS struct {
	gitFunc     func(args ...string) (string, error)
	statFunc    func(path string) Entry
	listFunc    func(dir string) ([]Entry, error)
	readFunc    func(path string) ([]byte, error)
	insideFunc  func(path string) bool
	childCount  int
	root        string
}

func (f *fakeWS) Root() string                       { return f.root }
func (f *fakeWS) Git(args ...string) (string, error) { return f.gitFunc(args...) }
func (f *fakeWS) Stat(path string) Entry             { return f.statFunc(path) }
func (f *fakeWS) List(dir string) ([]Entry, error)   { return f.listFunc(dir) }
func (f *fakeWS) ChildCount(dir string) int          { return f.childCount }
func (f *fakeWS) ResolvesInsideRoot(path string) bool {
	if f.insideFunc != nil {
		return f.insideFunc(path)
	}
	return true
}
func (f *fakeWS) Read(path string) ([]byte, error) { return f.readFunc(path) }

func TestFilesErrorsAndSplitLinesExtra(t *testing.T) {
	if ErrTooLarge.Status() != 413 {
		t.Errorf("ErrTooLarge status = %d", ErrTooLarge.Status())
	}
	if ErrorKind(99).Status() != 500 {
		t.Errorf("unknown ErrorKind status = %d", ErrorKind(99).Status())
	}
	cause := errors.New("boom")
	e := NewError(ErrInternal, "wrapped", cause)
	if !errors.Is(e, cause) {
		t.Errorf("Unwrap failed")
	}
	if e.Status() != 500 {
		t.Errorf("Status = %d", e.Status())
	}

	got := SplitLines("a\r\nb\rc\nd")
	want := []string{"a", "b", "c", "d"}
	if len(got) != len(want) {
		t.Fatalf("SplitLines = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("SplitLines[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	if norm := NormalizePaths([]string{"b", " ", "a", "b"}); len(norm) != 2 || norm[0] != "a" || norm[1] != "b" {
		t.Fatalf("NormalizePaths = %v", norm)
	}
	if norm := NormalizePaths(nil); len(norm) != 0 {
		t.Fatalf("NormalizePaths(nil) = %v", norm)
	}
}

func TestBrowserAndStrategyErrors(t *testing.T) {
	gitErr := errors.New("git boom")
	f := &fakeWS{
		gitFunc: func(args ...string) (string, error) {
			return "", gitErr
		},
		statFunc: func(path string) Entry { return Entry{Path: path, Type: EntryDirectory} },
		listFunc: func(dir string) ([]Entry, error) { return nil, errors.New("list boom") },
		readFunc: func(path string) ([]byte, error) { return nil, errors.New("read boom") },
	}

	// listRoot fails when ScanTree fails.
	b := NewBrowser(f)
	if _, err := b.ListFiles(""); err == nil {
		t.Fatal("expected listRoot error")
	}

	// listRoot fails when strategy ID is unknown.
	fOK := &fakeWS{
		gitFunc: func(args ...string) (string, error) {
			return "", nil
		},
		statFunc: func(path string) Entry { return Entry{Path: path, Type: EntryDirectory} },
		listFunc: func(dir string) ([]Entry, error) { return []Entry{{Path: "dir/f.txt", Type: EntryFile}}, nil },
		readFunc: func(path string) ([]byte, error) { return nil, errors.New("read boom") },
	}
	bBadStrat := NewBrowserWithStrategies(fOK, nil, "missing")
	if _, err := bBadStrat.ListFiles(""); err == nil {
		t.Fatal("expected unknown strategy error")
	}

	// listRoot fails when strategy returns error.
	bBadIgn := NewBrowser(&fakeWS{
		gitFunc: func(args ...string) (string, error) {
			for _, a := range args {
				if a == "--ignored" {
					return "", gitErr
				}
			}
			return "", nil
		},
	})
	if _, err := bBadIgn.ListFiles(""); err == nil {
		t.Fatal("expected ignored dirs error")
	}

	// listDirectory with List error and with ComputeFingerprint error.
	if _, err := b.ListFiles("dir"); err == nil {
		t.Fatal("expected List error")
	}
	fGenFail := &fakeWS{
		gitFunc:  func(args ...string) (string, error) { return "", gitErr },
		statFunc: func(path string) Entry { return Entry{Path: path, Type: EntryDirectory} },
		listFunc: func(dir string) ([]Entry, error) { return []Entry{{Path: "dir/a.txt", Type: EntryFile}}, nil },
	}
	if _, err := NewBrowser(fGenFail).ListFiles("dir"); err == nil {
		t.Fatal("expected fingerprint error in listDirectory")
	}

	// listDirectory when path escapes root.
	fEsc := &fakeWS{
		statFunc:   func(path string) Entry { return Entry{Path: path, Type: EntryDirectory} },
		insideFunc: func(path string) bool { return false },
	}
	if _, err := NewBrowser(fEsc).ListFiles("esc"); err == nil {
		t.Fatal("expected escape error in listDirectory")
	}

	// ReadFile when file read fails and when ReadFile escapes root.
	fFile := &fakeWS{
		statFunc:   func(path string) Entry { return Entry{Path: path, Type: EntryFile, Size: 10} },
		insideFunc: func(path string) bool { return false },
		readFunc:   func(path string) ([]byte, error) { return nil, errors.New("read boom") },
	}
	if _, err := NewBrowser(fFile).ReadFile("f.txt"); err == nil {
		t.Fatal("expected escape error in ReadFile")
	}
	fFile.insideFunc = func(path string) bool { return true }
	if _, err := NewBrowser(fFile).ReadFile("f.txt"); err == nil {
		t.Fatal("expected read error in ReadFile")
	}
	// ListFiles with nil EagerPaths and untracked malformed lines in walkTree.
	fScan := &fakeWS{
		gitFunc: func(args ...string) (string, error) {
			for _, a := range args {
				if a == "--stage" {
					return "no-tab-here\n160000 deadbeef 0\tsubmod\n", nil
				}
				if a == "--others" {
					return " \n", nil
				}
			}
			return "", nil
		},
		statFunc: func(path string) Entry { return Entry{Path: path, Type: EntryMissing} },
	}
	scan, err := ScanTree(fScan)
	if err != nil {
		t.Fatalf("ScanTree: %v", err)
	}
	if len(scan.UninitializedSubmodules) != 1 || scan.UninitializedSubmodules[0] != "submod" {
		t.Fatalf("unexpected uninit: %v", scan.UninitializedSubmodules)
	}

	// ignoredDirectories edge cases: submodule error, duplicate dirs, blank trimmed dir.
	strat := NewGitignoreLazyDirectoryStrategy()
	dirs, err := strat.LazyDirectories(&fakeWS{
		gitFunc: func(args ...string) (string, error) {
			for i, a := range args {
				if a == "-C" && i+1 < len(args) && args[i+1] == "badsub" {
					return "", gitErr
				}
			}
			return "ignored/\nignored/\n /\nnot-a-dir\n", nil
		},
	}, TreeScan{InitializedSubmodules: []string{"badsub"}})
	if err != nil || len(dirs) != 1 || dirs[0] != "ignored" {
		t.Fatalf("unexpected LazyDirectories: %v %v", dirs, err)
	}

	// walkTree error on --others.
	fOthersErr := &fakeWS{
		gitFunc: func(args ...string) (string, error) {
			for _, a := range args {
				if a == "--others" {
					return "", gitErr
				}
			}
			return "", nil
		},
	}
	if _, err := ComputeFingerprint(fOthersErr); err == nil {
		t.Fatal("expected ComputeFingerprint error")
	}

	// Submodule fails during walkTree -> treated as uninitialized.
	fSubFail := &fakeWS{
		gitFunc: func(args ...string) (string, error) {
			for i, a := range args {
				if a == "-C" && i+1 < len(args) && args[i+1] == "sub" {
					return "", gitErr
				}
				if a == "--stage" {
					return "160000 deadbeef 0\tsub\n", nil
				}
			}
			return "", nil
		},
		statFunc: func(path string) Entry { return Entry{Path: path, Type: EntryFile} },
	}
	scan2, err := ScanTree(fSubFail)
	if err != nil || len(scan2.UninitializedSubmodules) != 1 {
		t.Fatalf("expected failing sub to be uninitialized: %v %v", scan2, err)
	}
}

func TestLocalWorkspaceFilesExtra(t *testing.T) {
	dir := t.TempDir()
	ws := NewLocalWorkspaceFiles(dir)
	if ws.Root() != dir {
		t.Fatalf("Root() = %q, want %q", ws.Root(), dir)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := ws.List("")
	if err != nil || len(entries) != 1 {
		t.Fatalf("List root: %v %v", entries, err)
	}
	// Missing dir List error.
	if _, err := ws.List("nope"); err == nil {
		t.Fatal("expected List error for missing dir")
	}
	// Missing file Read error.
	if _, err := ws.Read("nope"); err == nil {
		t.Fatal("expected Read error for missing file")
	}
	// Missing dir ChildCount == 0.
	if c := ws.ChildCount("nope"); c != 0 {
		t.Fatalf("expected 0 ChildCount for missing dir, got %d", c)
	}
	// ResolvesInsideRoot on root itself and missing file.
	if !ws.ResolvesInsideRoot("") {
		t.Fatal("expected root to resolve inside root")
	}
	if ws.ResolvesInsideRoot("does-not-exist") {
		t.Fatal("expected missing target to return false")
	}
	// Missing root dir.
	wsMissing := NewLocalWorkspaceFiles(filepath.Join(dir, "missing-root"))
	if wsMissing.ResolvesInsideRoot("x") {
		t.Fatal("expected missing root to return false")
	}
	// Git failing with non-zero exit code (not a git repo).
	if _, err := ws.Git("rev-parse", "--verify", "HEAD"); err == nil {
		t.Fatal("expected git exit error")
	}
	// Git failing to exec (PATH cleared).
	t.Setenv("PATH", "")
	if _, err := ws.Git("status"); err == nil {
		t.Fatal("expected exec error when PATH empty")
	}
	// EntryOther via fifo if supported.
	fifo := filepath.Join(dir, "pipe")
	if _, err := exec.LookPath("mkfifo"); err == nil {
		if err := exec.Command("mkfifo", fifo).Run(); err == nil {
			if st := ws.Stat("pipe"); st.Type != EntryOther {
				t.Errorf("expected EntryOther for fifo, got %v", st.Type)
			}
		}
	}
}
