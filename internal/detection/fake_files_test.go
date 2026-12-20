package detection_test

import (
	"errors"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

type fakeWorkspaceFiles struct {
	contents     map[string]string
	lsFilesOrder []string
	escapes      map[string]struct{}
}

func newFakeWorkspaceFiles() *fakeWorkspaceFiles {
	return &fakeWorkspaceFiles{
		contents: make(map[string]string),
		escapes:  make(map[string]struct{}),
	}
}

func (f *fakeWorkspaceFiles) file(path, content string) *fakeWorkspaceFiles {
	if _, exists := f.contents[path]; !exists {
		f.lsFilesOrder = append(f.lsFilesOrder, path)
	}
	f.contents[path] = content
	return f
}

func (f *fakeWorkspaceFiles) emptyFile(path string) *fakeWorkspaceFiles {
	return f.file(path, "")
}

func (f *fakeWorkspaceFiles) escaping(path string) *fakeWorkspaceFiles {
	f.escapes[path] = struct{}{}
	return f
}

func (f *fakeWorkspaceFiles) duplicateInListing(path string) *fakeWorkspaceFiles {
	f.lsFilesOrder = append(f.lsFilesOrder, path)
	return f
}

func (f *fakeWorkspaceFiles) Git(args ...string) (string, error) {
	argv := args
	if len(argv) >= 2 && argv[0] == "-C" {
		if argv[1] != "." {
			return "", errors.New("this fake has no submodules: " + strings.Join(argv, " "))
		}
		argv = argv[2:]
	}
	if len(argv) > 0 && argv[0] == "ls-files" {
		if slices.Contains(argv, "--stage") {
			var b strings.Builder
			for _, p := range f.lsFilesOrder {
				b.WriteString("100644 0000000000000000000000000000000000000000 0\t")
				b.WriteString(p)
				b.WriteByte('\n')
			}
			return b.String(), nil
		}
		if slices.Contains(argv, "--others") {
			return "", nil
		}
		return strings.Join(f.lsFilesOrder, "\n") + "\n", nil
	}
	if len(argv) >= 6 && argv[0] == "grep" {
		needle := argv[4]
		seen := make(map[string]struct{})
		var hits []string
		for _, p := range f.lsFilesOrder {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			if strings.HasSuffix(p, ".ts") && strings.Contains(f.contents[p], needle) {
				hits = append(hits, p)
			}
		}
		if len(hits) == 0 {
			return "", errors.New("git grep exited 1 (no matches)")
		}
		return strings.Join(hits, "\n") + "\n", nil
	}
	return "", errors.New("unexpected git: " + strings.Join(argv, " "))
}

func (f *fakeWorkspaceFiles) Stat(path string) files.Entry {
	if content, ok := f.contents[path]; ok {
		return files.Entry{Path: path, Type: files.EntryFile, Size: int64(len(content))}
	}
	prefix := path + "/"
	for p := range f.contents {
		if strings.HasPrefix(p, prefix) {
			return files.Entry{Path: path, Type: files.EntryDirectory, ChildCount: f.ChildCount(path)}
		}
	}
	return files.Entry{Path: path, Type: files.EntryMissing}
}

func (f *fakeWorkspaceFiles) List(dir string) ([]files.Entry, error) {
	return nil, errors.New("detection never lists directories")
}

func (f *fakeWorkspaceFiles) ChildCount(dir string) int {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	seen := make(map[string]struct{})
	for p := range f.contents {
		if strings.HasPrefix(p, prefix) {
			rest := p[len(prefix):]
			child, _, _ := strings.Cut(rest, "/")
			seen[child] = struct{}{}
		}
	}
	return len(seen)
}

func (f *fakeWorkspaceFiles) ResolvesInsideRoot(path string) bool {
	if f.Stat(path).Type == files.EntryMissing {
		return false
	}
	for escape := range f.escapes {
		if path == escape || strings.HasPrefix(path, escape+"/") {
			return false
		}
	}
	return true
}

func (f *fakeWorkspaceFiles) Read(path string) ([]byte, error) {
	content, ok := f.contents[path]
	if !ok {
		return nil, errors.New("no such file: " + path)
	}
	return []byte(content), nil
}
