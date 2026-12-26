package workspacemode

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

const (
	// MaxMemoryFileBytes is the largest memory file that is copied.
	MaxMemoryFileBytes = 1 << 20
	// MaxMemoryFiles is how many memory files of a volume are looked at.
	MaxMemoryFiles = 1000

	// CodeNoSuchMemoryFile is the 404 of a file that is not there, unlike that of an older daemon.
	CodeNoSuchMemoryFile = "NO_SUCH_MEMORY_FILE"
	// CodeMemoryFileChanged is the 409 of a file that is not as the caller knows it.
	CodeMemoryFileChanged = "MEMORY_FILE_CHANGED"

	workspaceChangeTopicMemory = "memory"

	memoryFolder      = "memory"
	memoryVolumeID    = ".qits-volume-id"
	memoryStaging     = ".qits-staged-" // and a random id: no .md, so never a memory file
	memoryPollEvery   = 2 * time.Second
	memorySettleAfter = 2 * time.Second
	// maxMemoryBodyBytes has room for a text in which JSON escapes every byte.
	maxMemoryBodyBytes = 6*MaxMemoryFileBytes + 64<<10
)

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// MemoryFileError is a refusal of the memory doors.
type MemoryFileError struct {
	Status        int
	Code, Message string
}

func (e *MemoryFileError) Error() string { return e.Message }

var (
	errNoMemoryPath      = &MemoryFileError{http.StatusBadRequest, "", "path must be <folder>/<file>.md of letters, digits, '.', '_' and '-'"}
	errMemoryFileTooBig  = &MemoryFileError{http.StatusBadRequest, "", "A memory file has at most 1 MiB"}
	errNoSuchMemoryFile  = &MemoryFileError{http.StatusNotFound, CodeNoSuchMemoryFile, "No such memory file"}
	errMemoryFileChanged = &MemoryFileError{http.StatusConflict, CodeMemoryFileChanged, "The memory file is not as expected"}
	errMemoryFileSkipped = &MemoryFileError{http.StatusConflict, CodeMemoryFileChanged, "The memory file is one that cannot be copied"}
	errNoMemoryVolume    = &MemoryFileError{http.StatusServiceUnavailable, "", "No credential volume to keep memory files on"}
	errNoMemoryVolumeID  = &MemoryFileError{http.StatusServiceUnavailable, "", "The id of the credential volume can be neither made nor read"}
)

// MemoryFiles are the doors to Claude Code's memory files on the sessions volume,
// <mount>/.claude/projects/<folder>/memory/<file>, by which qits-workspaces carries them to another
// machine (qits-5408).
//
// The agents may write below the volume what they like, so every segment is opened by its own name in
// the directory before it, and never through a symlink.
type MemoryFiles struct {
	claudeMount string
	logger      *slog.Logger

	writing sync.Mutex // one write or delete at a time

	noting sync.Mutex
	noted  map[string]bool // what the last list left out, so that it is logged once
}

// NewMemoryFiles constructs the doors to the memory files below claudeMount.
func NewMemoryFiles(claudeMount string, logger *slog.Logger) *MemoryFiles {
	if logger == nil {
		logger = slog.Default()
	}
	return &MemoryFiles{claudeMount: claudeMount, logger: logger}
}

// splitMemoryPath are the folder and the file of a path on the wire.
func splitMemoryPath(path string) (folder, file string, ok bool) {
	folder, file, _ = strings.Cut(path, "/")
	return folder, file, validMemoryFolder(folder) && validMemoryFile(file)
}

func validMemoryFolder(name string) bool {
	return len(name) <= 255 && sessionFileSafePattern.MatchString(name) && name != "." && name != ".."
}

func validMemoryFile(name string) bool {
	return validMemoryFolder(name) && strings.HasSuffix(name, ".md") && !strings.HasPrefix(name, ".")
}

// List is what the volume holds.
func (m *MemoryFiles) List() (none apigen.MemoryFileList, _ error) {
	projects, err := m.projects(true)
	if err != nil {
		return none, err
	}
	defer projects.Close()
	id, err := memoryVolume(projects)
	if err != nil {
		m.logger.Warn("the id of the credential volume can be neither made nor read", "reason", daemonlog.Because(err, daemonlog.IOFailed), "err", err)
		return none, errNoMemoryVolumeID
	}
	tree, err := readMemoryTree(projects)
	if err != nil {
		return none, err
	}
	defer tree.close()

	out := apigen.MemoryFileList{VolumeID: id, Complete: len(tree.leftOut) == 0, Files: []apigen.MemoryFile{}, Skipped: []string{}}
	for _, path := range tree.paths {
		folder, name, _ := splitMemoryPath(path)
		file, err := readMemoryFile(tree.folders[folder], name)
		switch {
		case errors.Is(err, fs.ErrNotExist): // deleted meanwhile
		case err != nil:
			out.Skipped = append(out.Skipped, path)
		default:
			out.Files = append(out.Files, apigen.MemoryFile{Path: path, Sha256: file.sha256, Size: int64(len(file.raw)), ModifiedAt: file.modifiedAt})
		}
	}
	m.note(append(tree.leftOut, out.Skipped...))
	return out, nil
}

// note logs what a list leaves out, each path once for as long as it is left out.
func (m *MemoryFiles) note(paths []string) {
	m.noting.Lock()
	defer m.noting.Unlock()
	before := m.noted
	m.noted = make(map[string]bool, len(paths))
	for _, path := range paths {
		m.noted[path] = true
		if !before[path] {
			m.logger.Warn("memory files are left out of the copy", "reason", daemonlog.InvalidInput, "path", path)
		}
	}
}

// Read is one file.
func (m *MemoryFiles) Read(path string) (none apigen.MemoryFileContent, _ error) {
	folder, name, ok := splitMemoryPath(path)
	if !ok {
		return none, errNoMemoryPath
	}
	dir, err := m.folder(folder, false)
	if err != nil {
		return none, orNoSuchMemoryFile(err)
	}
	defer dir.Close()
	file, err := readMemoryFile(dir, name)
	if err != nil {
		return none, orNoSuchMemoryFile(err)
	}
	return apigen.MemoryFileContent{Path: path, Sha256: file.sha256, ModifiedAt: file.modifiedAt, Content: redact.Tokens(file.raw)}, nil
}

// Write puts content in place of the file that has the sha256 expected, or of none when that is nil.
func (m *MemoryFiles) Write(path, content string, modifiedAt time.Time, expected *string) (none apigen.MemoryFileWritten, _ error) {
	folder, name, ok := splitMemoryPath(path)
	if !ok {
		return none, errNoMemoryPath
	}
	if len(content) > MaxMemoryFileBytes {
		return none, errMemoryFileTooBig
	}
	m.writing.Lock()
	defer m.writing.Unlock()
	dir, err := m.folder(folder, expected == nil)
	if errors.Is(err, fs.ErrNotExist) {
		return none, errMemoryFileChanged
	}
	if err != nil {
		return none, err
	}
	defer dir.Close()

	held, err := expectMemoryFile(dir, name, expected)
	if err != nil {
		return none, err
	}
	content = redact.Tokens(content)
	sum := sha256Hex(content)
	mode := fs.FileMode(0o600)
	if held != nil {
		mode = held.mode
		if held.sha256 == sum {
			// Only the time differs: a masked copy never replaces the original.
			content = held.raw
		}
	}
	staged, err := stage(dir, content, mode, false)
	if err != nil {
		return none, err
	}
	defer func() { _ = unix.Unlinkat(int(dir.Fd()), staged, 0) }() // nothing is there after the rename
	at, err := unix.TimeToTimespec(modifiedAt.Truncate(time.Millisecond))
	if err != nil {
		return none, err
	}
	if err := unix.UtimesNanoAt(int(dir.Fd()), staged, []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return none, err
	}
	info, err := statAt(dir, staged)
	if err != nil {
		return none, err
	}
	if _, err := expectMemoryFile(dir, name, expected); err != nil {
		return none, err
	}
	if err := unix.Renameat(int(dir.Fd()), staged, int(dir.Fd()), name); err != nil {
		return none, err
	}
	return apigen.MemoryFileWritten{Path: path, Sha256: sum, ModifiedAt: onTheWire(time.Unix(info.Mtim.Unix()))}, nil
}

// Delete removes the file that has the sha256 expected.
func (m *MemoryFiles) Delete(path, expected string) error {
	folder, name, ok := splitMemoryPath(path)
	if !ok {
		return errNoMemoryPath
	}
	m.writing.Lock()
	defer m.writing.Unlock()
	dir, err := m.folder(folder, false)
	if err != nil {
		return orNoSuchMemoryFile(err)
	}
	defer dir.Close()
	file, err := readMemoryFile(dir, name)
	if err != nil {
		return orNoSuchMemoryFile(err)
	}
	if file.sha256 != expected {
		return errMemoryFileChanged
	}
	return orNoSuchMemoryFile(unix.Unlinkat(int(dir.Fd()), name, 0))
}

func orNoSuchMemoryFile(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errNoSuchMemoryFile
	}
	return err
}

// projects opens .claude/projects; one that is missing is made with create, else fs.ErrNotExist.
func (m *MemoryFiles) projects(create bool) (*os.File, error) {
	if isJavaBlank(m.claudeMount) {
		return nil, errNoMemoryVolume
	}
	if info, err := os.Stat(m.claudeMount); err != nil || !info.IsDir() {
		return nil, errNoMemoryVolume
	}
	path := filepath.Join(m.claudeMount, ".claude", "projects")
	if create {
		_ = os.MkdirAll(path, 0o700) // Open says what is wrong
	}
	projects, err := os.Open(path)
	if err != nil && (create || !errors.Is(err, fs.ErrNotExist)) {
		if create { // not for the watch, which asks all the time
			m.logger.Warn("the credential volume cannot be opened", "reason", daemonlog.Because(err, daemonlog.IOFailed), "err", err)
		}
		return nil, errNoMemoryVolume
	}
	return projects, err
}

// folder opens <folder>/memory. With create it makes what is missing, else that is fs.ErrNotExist.
func (m *MemoryFiles) folder(name string, create bool) (*os.File, error) {
	projects, err := m.projects(create)
	if err != nil {
		return nil, err
	}
	defer projects.Close()
	return openMemoryFolder(projects, name, create)
}

func openMemoryFolder(projects *os.File, name string, create bool) (*os.File, error) {
	folder, err := openSegment(projects, name, create)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	return openSegment(folder, memoryFolder, create)
}

func openSegment(parent *os.File, name string, create bool) (*os.File, error) {
	if create {
		if err := unix.Mkdirat(int(parent.Fd()), name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	dir, err := openAt(parent, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // a symlink, no directory, or not ours to read
		return nil, errMemoryFileSkipped
	}
	return dir, err
}

// memoryTree are the memory files of a volume by name; nothing of them is read yet.
type memoryTree struct {
	folders map[string]*os.File
	paths   []string // sorted, at most MaxMemoryFiles
	leftOut []string // the folders that cannot be read and the first path beyond the limit
}

func (t memoryTree) close() {
	for _, dir := range t.folders {
		_ = dir.Close()
	}
}

func readMemoryTree(projects *os.File) (memoryTree, error) {
	tree := memoryTree{folders: map[string]*os.File{}}
	names, err := projects.Readdirnames(-1)
	if err != nil {
		return tree, err
	}
	for _, folder := range names {
		if !validMemoryFolder(folder) {
			continue
		}
		info, err := statAt(projects, folder)
		if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode&unix.S_IFMT != unix.S_IFDIR && info.Mode&unix.S_IFMT != unix.S_IFLNK {
			continue
		}
		dir, err := openMemoryFolder(projects, folder, false)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var files []string
		if err == nil {
			tree.folders[folder] = dir
			files, err = dir.Readdirnames(-1)
		}
		if err != nil {
			// Its files may well exist, so nobody may take them for deleted.
			tree.leftOut = append(tree.leftOut, folder)
			continue
		}
		for _, file := range files {
			if validMemoryFile(file) {
				tree.paths = append(tree.paths, folder+"/"+file)
			}
		}
	}
	slices.Sort(tree.paths)
	if len(tree.paths) > MaxMemoryFiles {
		tree.leftOut = append(tree.leftOut, tree.paths[MaxMemoryFiles])
		tree.paths = tree.paths[:MaxMemoryFiles]
	}
	return tree, nil
}

// memoryFile is a file as it lies on the volume, and the hash of its masked text.
type memoryFile struct {
	raw        string
	sha256     string
	modifiedAt time.Time
	mode       fs.FileMode
}

// readMemoryFile reads a file: fs.ErrNotExist when there is none, errMemoryFileSkipped when it is none to copy.
func readMemoryFile(dir *os.File, name string) (*memoryFile, error) {
	// Not blocking: the name may be a pipe.
	file, err := openAt(dir, name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, errMemoryFileSkipped
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errMemoryFileSkipped
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxMemoryFileBytes+1))
	if err != nil || len(raw) > MaxMemoryFileBytes || !utf8.Valid(raw) {
		return nil, errMemoryFileSkipped
	}
	text := string(raw)
	return &memoryFile{raw: text, sha256: sha256Hex(redact.Tokens(text)), modifiedAt: onTheWire(info.ModTime()), mode: info.Mode().Perm()}, nil
}

// expectMemoryFile is the file with the sha256 expected, or nil when none is expected and there is none.
func expectMemoryFile(dir *os.File, name string, expected *string) (*memoryFile, error) {
	file, err := readMemoryFile(dir, name)
	switch {
	case errors.Is(err, fs.ErrNotExist) && expected == nil:
		return nil, nil
	case errors.Is(err, fs.ErrNotExist):
		return nil, errMemoryFileChanged
	case err != nil:
		return nil, err
	case expected == nil || file.sha256 != *expected:
		return nil, errMemoryFileChanged
	}
	return file, nil
}

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func onTheWire(t time.Time) time.Time { return t.UTC().Truncate(time.Millisecond) }

// memoryVolume is the id of the volume, made when it has none.
func memoryVolume(projects *os.File) (string, error) {
	id, err := readMemoryVolume(projects)
	if !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	// The id appears whole: a caller that comes second must never read half of it, and a crash must
	// not leave an empty one, which nobody replaces.
	staged, err := stage(projects, uuid.NewString()+"\n", 0o600, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = unix.Unlinkat(int(projects.Fd()), staged, 0) }()
	if err := unix.Linkat(int(projects.Fd()), staged, int(projects.Fd()), memoryVolumeID, 0); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	return readMemoryVolume(projects)
}

func readMemoryVolume(projects *os.File) (string, error) {
	file, err := openAt(projects, memoryVolumeID, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 64))
	if err != nil {
		return "", err
	}
	text := strings.TrimSuffix(string(raw), "\n")
	if id, err := uuid.Parse(text); err != nil || id.String() != text {
		return "", errors.New("the volume id is no UUID")
	}
	return text, nil
}

// stage writes a new file under a random name in dir and returns the name. With durable it is on
// the disk by then.
func stage(dir *os.File, content string, mode fs.FileMode, durable bool) (string, error) {
	name := memoryStaging + uuid.NewString()
	file, err := openAt(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = file.WriteString(content)
	err = cmp.Or(err, file.Chmod(mode))
	if durable {
		err = cmp.Or(err, file.Sync())
	}
	if err = cmp.Or(err, file.Close()); err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), name, 0)
		return "", err
	}
	return name, nil
}

// openAt opens name, a single segment, in dir. A symlink is an error.
func openAt(dir *os.File, name string, flags int, perm uint32) (*os.File, error) {
	for {
		fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, &fs.PathError{Op: "openat", Path: name, Err: err}
		}
		return os.NewFile(uintptr(fd), name), nil
	}
}

func statAt(dir *os.File, name string) (unix.Stat_t, error) {
	var info unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), name, &info, unix.AT_SYMLINK_NOFOLLOW)
	return info, err
}

// memoryStat is what tells that a file has changed, without reading it.
type memoryStat struct {
	size     int64
	modified unix.Timespec
	mode     uint32
}

// Stats are the memory files by path; false when the volume cannot be looked at.
func (m *MemoryFiles) Stats() (map[string]memoryStat, bool) {
	stats := map[string]memoryStat{}
	projects, err := m.projects(false)
	if errors.Is(err, fs.ErrNotExist) {
		return stats, true
	}
	if err != nil {
		return nil, false
	}
	defer projects.Close()
	tree, err := readMemoryTree(projects)
	if err != nil {
		return nil, false
	}
	defer tree.close()
	for _, path := range tree.paths {
		folder, name, _ := splitMemoryPath(path)
		if info, err := statAt(tree.folders[folder], name); err == nil {
			stats[path] = memoryStat{size: info.Size, modified: info.Mtim, mode: info.Mode}
		}
	}
	return stats, true
}

// memoryWatch says once that the memory files have changed, when they then stayed as they are.
type memoryWatch struct {
	stats func() (map[string]memoryStat, bool)
	nudge func() bool // whether it was sent

	started      bool
	told, last   map[string]memoryStat
	lastChangeAt time.Time
}

func (w *memoryWatch) poll() {
	now, ok := w.stats()
	if !ok {
		return
	}
	switch {
	case !w.started:
		w.started, w.told, w.last = true, now, now
	case !maps.Equal(now, w.last):
		w.last, w.lastChangeAt = now, time.Now()
	case maps.Equal(now, w.told) || time.Since(w.lastChangeAt) < memorySettleAfter:
	case w.nudge(): // else the next poll tries again
		w.told = now
	}
}
