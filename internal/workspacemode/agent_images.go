package workspacemode

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultAgentImagesDir holds the images people paste into the agents' terminals, one folder
	// per agent. It is on the container's own disk: outside /workspace, which can be a checkout,
	// and outside the credential mount that containers share.
	DefaultAgentImagesDir = "/var/tmp/qits-agent-images"
	// MaxAgentImageBytes caps one image.
	MaxAgentImageBytes = 20 << 20
	// MaxAgentImages is how many images an agent keeps. The oldest go first.
	MaxAgentImages = 50
)

// ErrAgentImageNotFound is returned when a stored image does not exist or cannot be opened as a valid image.
var ErrAgentImageNotFound = errors.New("No such image")

// AgentImageMeta describes one stored image for an agent.
type AgentImageMeta struct {
	ID                 string
	Filename           string
	ContentType        string
	Size               int64
	CreatedAt          time.Time
	Width              int
	Height             int
	Path               string
	HasHTML            bool
	HTMLPath           string
	CSSWidth           int
	CSSHeight          int
	BackdropColor      string
	ColorScheme        string
	Pitches            []AgentImagePitchMeta
	LatestPitchVersion int
	LatestPitchAt      *time.Time
}

// OpenedAgentImage holds a validated, open regular image file ready to stream.
type OpenedAgentImage struct {
	File        *os.File
	ContentType string
	Size        int64
}

// agentImageName is the name of a stored image. A version 7 UUID starts with its time, so the
// names sort by age.
var agentImageName = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\.(png|jpg)$`)

// agentImageExtension is the file extension of the image's format, judged by its first bytes, or
// "" when it is neither a PNG nor a JPEG.
func agentImageExtension(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "jpg"
	}
	return ""
}

func agentImageContentType(extension string) string {
	switch extension {
	case "png":
		return "image/png"
	case "jpg":
		return "image/jpeg"
	}
	return ""
}

// AgentImages stores the pasted images under dir. Other processes of the container can write
// beside it, so every folder is opened once, checked to be a real folder of this user, and used
// through that handle: a symlink never leads a write or a removal elsewhere.
type AgentImages struct {
	dir string
}

// NewAgentImages returns the store under dir, DefaultAgentImagesDir when blank.
func NewAgentImages(dir string) *AgentImages {
	if dir == "" {
		dir = DefaultAgentImagesDir
	}
	return &AgentImages{dir: dir}
}

// Add stores an image of the agent and returns its absolute path. The caller has checked both the
// agent id and the extension, and makes one call at a time.
func (s *AgentImages) Add(agentID, extension string, data []byte) (string, error) {
	parent, err := os.OpenRoot(filepath.Dir(s.dir))
	if err != nil {
		return "", err
	}
	defer parent.Close()
	all, err := ownFolder(parent, filepath.Base(s.dir))
	if err != nil {
		return "", err
	}
	defer all.Close()
	folder, err := ownFolder(all, agentID)
	if err != nil {
		return "", err
	}
	defer folder.Close()
	if err := keepNewest(folder, MaxAgentImages-1); err != nil {
		return "", err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	name := id.String() + "." + extension
	f, err := folder.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = folder.Remove(name)
		return "", err
	}
	return filepath.Join(s.dir, agentID, name), nil
}

// Remove deletes the agent's folder.
func (s *AgentImages) Remove(agentID string) error {
	info, err := os.Lstat(s.dir)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil
	}
	if err != nil {
		return err
	}
	all, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer all.Close()
	if err := sameFolder(all, info); err != nil {
		return err
	}
	return all.RemoveAll(agentID)
}

// List returns metadata for the agent's stored images, sorted newest first.
// Never creates directories; returns an empty slice when no folder exists.
func (s *AgentImages) List(agentID string) ([]AgentImageMeta, error) {
	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return []AgentImageMeta{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer folder.Close()

	entries, err := fs.ReadDir(folder.FS(), ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && agentImageName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		return strings.Compare(b, a)
	})

	out := make([]AgentImageMeta, 0, len(names))
	for _, name := range names {
		if meta, ok := s.inspectImage(folder, agentID, name); ok {
			out = append(out, meta)
		}
	}
	return out, nil
}

// OpenImage validates imageID and opens the regular image file strictly inside the agent's folder.
// The caller must close the returned File.
func (s *AgentImages) OpenImage(agentID, imageID string) (*OpenedAgentImage, error) {
	if !agentImageName.MatchString(imageID) {
		return nil, ErrAgentImageNotFound
	}
	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageNotFound
	}
	if err != nil {
		return nil, err
	}
	defer folder.Close()

	linfo, err := folder.Lstat(imageID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageNotFound
	}
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() || linfo.Size() > MaxAgentImageBytes {
		return nil, ErrAgentImageNotFound
	}

	f, err := folder.Open(imageID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageNotFound
	}
	if err != nil {
		return nil, err
	}
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) || finfo.Size() > MaxAgentImageBytes {
		_ = f.Close()
		return nil, ErrAgentImageNotFound
	}

	var header [8]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = f.Close()
		return nil, err
	}
	ext := agentImageExtension(header[:n])
	if ext == "" || !strings.HasSuffix(imageID, "."+ext) {
		_ = f.Close()
		return nil, ErrAgentImageNotFound
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &OpenedAgentImage{
		File:        f,
		ContentType: agentImageContentType(ext),
		Size:        finfo.Size(),
	}, nil
}

func (s *AgentImages) openAgentFolder(agentID string) (*os.Root, error) {
	parent, err := os.OpenRoot(filepath.Dir(s.dir))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	all, err := openExistingFolder(parent, filepath.Base(s.dir))
	if err != nil {
		return nil, err
	}
	defer all.Close()
	return openExistingFolder(all, agentID)
}

func (s *AgentImages) inspectImage(folder *os.Root, agentID, name string) (AgentImageMeta, bool) {
	linfo, err := folder.Lstat(name)
	if err != nil || !linfo.Mode().IsRegular() || linfo.Size() > MaxAgentImageBytes {
		return AgentImageMeta{}, false
	}
	f, err := folder.Open(name)
	if err != nil {
		return AgentImageMeta{}, false
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) || finfo.Size() > MaxAgentImageBytes {
		return AgentImageMeta{}, false
	}

	var header [8]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return AgentImageMeta{}, false
	}
	ext := agentImageExtension(header[:n])
	if ext == "" {
		ext = strings.TrimPrefix(filepath.Ext(name), ".")
	}
	contentType := agentImageContentType(ext)
	if contentType == "" {
		return AgentImageMeta{}, false
	}

	var width, height int
	if _, err := f.Seek(0, io.SeekStart); err == nil {
		if cfg, _, err := image.DecodeConfig(f); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			width, height = cfg.Width, cfg.Height
		}
	}

	meta := AgentImageMeta{
		ID:          name,
		Filename:    name,
		ContentType: contentType,
		Size:        finfo.Size(),
		CreatedAt:   finfo.ModTime().UTC().Truncate(time.Second),
		Width:       width,
		Height:      height,
		Path:        filepath.Join(s.dir, agentID, name),
	}

	stem := imageStem(name)
	htmlName := stem + ".html"
	if hinfo, err := folder.Lstat(htmlName); err == nil && hinfo.Mode().IsRegular() && hinfo.Size() <= MaxPitchHTMLBytes {
		meta.HasHTML = true
		meta.HTMLPath = filepath.Join(s.dir, agentID, htmlName)
	}
	if cm, ok := readCaptureMeta(folder, stem); ok {
		meta.CSSWidth = cm.CSSWidth
		meta.CSSHeight = cm.CSSHeight
		meta.BackdropColor = cm.BackdropColor
		meta.ColorScheme = cm.ColorScheme
	}
	if pitches := s.listPitches(folder, agentID, stem); len(pitches) > 0 {
		meta.Pitches = pitches
		latest := pitches[len(pitches)-1]
		meta.LatestPitchVersion = latest.Version
		t := latest.CreatedAt
		meta.LatestPitchAt = &t
	}
	return meta, true
}

// openExistingFolder opens an existing folder name of parent without creating or modifying it.
// Returns fs.ErrNotExist when absent, and refuses non-directories, foreign owners, or symlink swaps.
func openExistingFolder(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the image folder %s is not a directory", name)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("the image folder %s is another user's", name)
	}
	folder, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if err := sameFolder(folder, info); err != nil {
		folder.Close()
		return nil, err
	}
	return folder, nil
}

// ownFolder opens the folder name of parent, private to this user. It makes the folder when there
// is none; anything else at its place is removed first.
func ownFolder(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err == nil && !info.IsDir() {
		if err := parent.Remove(name); err != nil {
			return nil, err
		}
		err = fs.ErrNotExist
	}
	if errors.Is(err, fs.ErrNotExist) {
		if err := parent.Mkdir(name, 0o700); err != nil {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("the image folder %s is another user's", name)
	}
	folder, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	err = sameFolder(folder, info)
	if err == nil && info.Mode().Perm() != 0o700 {
		err = folder.Chmod(".", 0o700)
	}
	if err != nil {
		folder.Close()
		return nil, err
	}
	return folder, nil
}

// sameFolder fails unless folder is what info described: opening follows a symlink, and one may
// have come between the two.
func sameFolder(folder *os.Root, info fs.FileInfo) error {
	opened, err := folder.Stat(".")
	if err != nil {
		return err
	}
	if !info.IsDir() || !os.SameFile(info, opened) {
		return fmt.Errorf("the image folder %s was replaced while it was opened", folder.Name())
	}
	return nil
}

// keepNewest removes the oldest images of folder until at most n are left,
// along with each evicted image's capture HTML, metadata sidecar, and pitches directory.
func keepNewest(folder *os.Root, n int) error {
	entries, err := fs.ReadDir(folder.FS(), ".")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if agentImageName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for len(names) > n {
		evict := names[0]
		stem := imageStem(evict)
		for _, sidecar := range []string{stem + ".pitches", stem + ".html", stem + ".meta.json"} {
			if err := folder.RemoveAll(sidecar); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		if err := folder.RemoveAll(evict); err != nil {
			return err
		}
		names = names[1:]
	}
	return nil
}

func imageStem(imageID string) string {
	return strings.TrimSuffix(imageID, filepath.Ext(imageID))
}
