package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

var (
	pngImage  = []byte("\x89PNG\r\n\x1a\nthe rest of a PNG")
	jpegImage = []byte("\xff\xd8\xff\xe0the rest of a JPEG")
)

// imageDaemon is a daemon with the agent "one" running.
type imageDaemon struct {
	t   *testing.T
	rt  *AgentRuntime
	api *WorkspaceAPI
	fx  covARRepoFixture
	dir string
}

func newImageDaemon(t *testing.T) *imageDaemon {
	t.Helper()
	rt, _, fx := adhocRuntime(t)
	if _, err := rt.Start(adhocStart("one")); err != nil {
		t.Fatal(err)
	}
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(rt.worktrees, nil)
	api.agents = rt
	return &imageDaemon{t: t, rt: rt, api: api, fx: fx, dir: filepath.Join(fx.tmp, "images")}
}

func (d *imageDaemon) send(method, agent string, body io.Reader, contentType string) (int, map[string]string) {
	d.t.Helper()
	req := httptest.NewRequest(method, "/agent-worktrees/"+agent+"/images", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	var answer map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		d.t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return rec.Code, answer
}

// add uploads an image to the agent "one" and returns its path.
func (d *imageDaemon) add(image []byte) string {
	d.t.Helper()
	status, answer := d.send("POST", "one", bytes.NewReader(image), "image/png")
	if status != http.StatusCreated || len(answer) != 1 {
		d.t.Fatalf("%d %v", status, answer)
	}
	return answer["path"]
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode()
}

func TestAnImageIsStoredPrivatelyOutsideEveryCheckout(t *testing.T) {
	d := newImageDaemon(t)
	for extension, image := range map[string][]byte{"png": pngImage, "jpg": jpegImage} {
		path := d.add(image) // always sent as image/png: the first bytes decide
		if filepath.Dir(path) != filepath.Join(d.dir, "one") ||
			!regexp.MustCompile(`^[0-9a-f-]{36}\.`+extension+`$`).MatchString(filepath.Base(path)) {
			t.Errorf("path %s", path)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, image) {
			t.Errorf("stored %q, %v", got, err)
		}
		if mode(t, path) != 0o600 || mode(t, filepath.Dir(path)) != os.ModeDir|0o700 || mode(t, d.dir) != os.ModeDir|0o700 {
			t.Errorf("modes %v %v %v", mode(t, path), mode(t, filepath.Dir(path)), mode(t, d.dir))
		}
	}
	if check, err := d.rt.CleanupCheck("one", nil); err != nil || !check.Clean() {
		t.Errorf("the images are in a checkout: %+v %v", check, err)
	}
	for _, shared := range []string{ProvisionWorkspaceDir, DefaultClaudeMount} {
		if strings.HasPrefix(DefaultAgentImagesDir, shared+"/") {
			t.Errorf("the images are under %s", shared)
		}
	}
	if !regexp.MustCompile(`^/[A-Za-z0-9/._-]+$`).MatchString(DefaultAgentImagesDir) || NewAgentImages("").dir != DefaultAgentImagesDir {
		t.Errorf("the default folder is %s", NewAgentImages("").dir)
	}
}

func TestAnImageUploadIsRefused(t *testing.T) {
	d := newImageDaemon(t)
	for name, c := range map[string]struct {
		method, agent string
		body          io.Reader
		status        int
		code, message string
	}{
		"empty":            {"POST", "one", http.NoBody, 400, "", "The body must be a PNG or JPEG image"},
		"a GIF":            {"POST", "one", strings.NewReader("GIF89a..."), 400, "", "The body must be a PNG or JPEG image"},
		"half a signature": {"POST", "one", strings.NewReader("\x89PNG"), 400, "", "The body must be a PNG or JPEG image"},
		"broken off":       {"POST", "one", iotest.ErrReader(errors.New("gone")), 400, "", "Could not read the request body"},
		"an unknown agent": {"POST", "two", bytes.NewReader(pngImage), 404, CodeAgentNotStarted, ""},
		"no agent id":      {"POST", "..", bytes.NewReader(pngImage), 404, CodeNoSuchAgent, "No such agent"},
		"a read":           {"GET", "one", http.NoBody, 405, "", "Method not allowed"},
	} {
		status, answer := d.send(c.method, c.agent, c.body, "image/png")
		if status != c.status || answer["code"] != c.code || (c.message != "" && answer["message"] != c.message) {
			t.Errorf("%s: %d %v", name, status, answer)
		}
	}
	if _, err := os.Lstat(d.dir); !os.IsNotExist(err) {
		t.Errorf("a refused upload left something: %v", err)
	}
	if _, err := d.rt.AddImage("two", pngImage); err == nil {
		t.Error("an unknown agent got an image")
	}
}

// Over the real server, with a body of the largest size and one of a byte more.
func TestAnImageIsAtMost20MB(t *testing.T) {
	d := newImageDaemon(t)
	server, err := httpapi.NewAPIServer(httpapi.APIConfig{APIToken: "tok", BasePath: "/workspaces/container/1"}, d.api)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.Handler())
	defer srv.Close()
	for extra, want := range map[int]int{0: http.StatusCreated, 1: http.StatusRequestEntityTooLarge} {
		image := make([]byte, 20*1024*1024+extra)
		copy(image, pngImage)
		req, _ := http.NewRequest("POST", srv.URL+"/workspaces/container/1/agent-worktrees/one/images", bytes.NewReader(image))
		req.Header.Set("Authorization", "Bearer tok")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%d bytes: %d %s", len(image), res.StatusCode, body)
		}
		if extra == 1 && string(body) != `{"message":"The image is larger than 20 MB"}` {
			t.Errorf("body %s", body)
		}
	}
}

func TestAnAgentKeepsItsNewestImages(t *testing.T) {
	d := newImageDaemon(t)
	var paths []string
	for range MaxAgentImages + 3 {
		paths = append(paths, d.add(pngImage))
	}
	var left []string
	entries, err := os.ReadDir(filepath.Join(d.dir, "one"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		left = append(left, filepath.Join(d.dir, "one", e.Name()))
	}
	if MaxAgentImages != 50 || !slices.Equal(left, paths[3:]) {
		t.Errorf("%d images left, want the last 50 of %d", len(left), len(paths))
	}
}

func TestAnAgentsImagesGoWithIt(t *testing.T) {
	d := newImageDaemon(t)
	if _, err := d.rt.Start(adhocStart("two")); err != nil {
		t.Fatal(err)
	}
	d.add(pngImage)
	other, err := d.rt.AddImage("two", pngImage)
	if err != nil {
		t.Fatal(err)
	}
	// Also when the daemon came up again since and knows the agent only from its worktree.
	delete(d.rt.agents, "one")
	if refused, err := d.rt.Remove("one", false, nil); err != nil || refused != nil {
		t.Fatalf("%+v %v", refused, err)
	}
	if _, err := os.Lstat(filepath.Join(d.dir, "one")); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if _, err := os.Lstat(other); err != nil {
		t.Errorf("another agent's image: %v", err)
	}
}

// A symlink at either folder's place is replaced, and what it points to stays as it is.
func TestNoSymlinkLeadsAnImageElsewhere(t *testing.T) {
	for _, at := range []string{"images", "images/one"} {
		d := newImageDaemon(t)
		target := filepath.Join(d.fx.tmp, "target")
		kept := filepath.Join(target, "one", "kept")
		link := filepath.Join(d.fx.tmp, at)
		for _, dir := range []string{filepath.Dir(kept), filepath.Dir(link)} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(kept, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		plant := func() {
			if err := os.RemoveAll(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
		plant()
		path := d.add(pngImage)
		if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
			t.Errorf("%s: stored at %s, %v", at, real, err)
		}
		if mode(t, d.dir) != os.ModeDir|0o700 { // it was 0755 in the second case
			t.Errorf("%s: mode %v", at, mode(t, d.dir))
		}
		plant()
		if err := d.rt.images.Remove("one"); err != nil {
			t.Error(err)
		}
		if entries, _ := os.ReadDir(target); len(entries) != 1 {
			t.Errorf("%s: the target holds %v", at, entries)
		}
		if entries, _ := os.ReadDir(filepath.Dir(kept)); len(entries) != 1 {
			t.Errorf("%s: the target's folder holds %v", at, entries)
		}
	}
}

func TestAFolderSwappedWhileOpenedIsRefused(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Lstat(filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := os.OpenRoot(filepath.Join(dir, "b"))
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if sameFolder(opened, info) == nil {
		t.Error("another folder passed")
	}
}

func TestAnImageThatCannotBeStoredIsAnError(t *testing.T) {
	d := newImageDaemon(t)
	d.rt.images = NewAgentImages(filepath.Join(d.fx.tmp, "missing", "images"))
	if status, answer := d.send("POST", "one", bytes.NewReader(pngImage), "image/png"); status != 500 || answer["message"] != "Internal error" {
		t.Errorf("%d %v", status, answer)
	}
}
