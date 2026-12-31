package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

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
		"a delete":         {"DELETE", "one", http.NoBody, 405, "", "Method not allowed"},
		"a put":            {"PUT", "one", http.NoBody, 405, "", "Method not allowed"},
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

func makeRealPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeRealJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAgentImagesListEmptyDoesNotCreateFolder(t *testing.T) {
	d := newImageDaemon(t)
	req := httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images", nil)
	rec := httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body)
	}
	if rec.Body.String() != `{"images":[]}` {
		t.Errorf("body = %s, want {\"images\":[]}", rec.Body)
	}
	if _, err := os.Lstat(d.dir); !os.IsNotExist(err) {
		t.Errorf("listing created images dir: %v", err)
	}
}

func TestAgentImagesListNewestFirstAndDimensions(t *testing.T) {
	d := newImageDaemon(t)
	realPNG := makeRealPNG(t, 12, 8)
	realJPG := makeRealJPEG(t, 16, 10)

	p1 := d.add(pngImage) // undecodable dimensions
	p2 := d.add(realJPG)
	p3 := d.add(realPNG)

	// Place noise files that must be ignored by List.
	agentDir := filepath.Join(d.dir, "one")
	if err := os.WriteFile(filepath.Join(agentDir, "notes.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, ".hidden.png"), realPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(agentDir, "00000000-0000-7000-8000-000000000099.png"), 0o700); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images", nil)
	rec := httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body)
	}

	var parsed struct {
		Images []map[string]any `json:"images"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, rec.Body)
	}
	if len(parsed.Images) != 3 {
		t.Fatalf("got %d images, want 3: %s", len(parsed.Images), rec.Body)
	}

	// Newest first: p3, p2, p1.
	wantOrder := []string{filepath.Base(p3), filepath.Base(p2), filepath.Base(p1)}
	for i, wantID := range wantOrder {
		got := parsed.Images[i]
		if got["id"] != wantID || got["filename"] != wantID {
			t.Errorf("images[%d]: id=%v filename=%v want %s", i, got["id"], got["filename"], wantID)
		}
		if _, err := time.Parse(time.RFC3339, got["createdAt"].(string)); err != nil {
			t.Errorf("images[%d] createdAt=%v: %v", i, got["createdAt"], err)
		}
	}

	// p3: 12x8 PNG
	if parsed.Images[0]["contentType"] != "image/png" ||
		int(parsed.Images[0]["size"].(float64)) != len(realPNG) ||
		int(parsed.Images[0]["width"].(float64)) != 12 ||
		int(parsed.Images[0]["height"].(float64)) != 8 ||
		parsed.Images[0]["path"] != p3 {
		t.Errorf("PNG entry mismatch: %#v", parsed.Images[0])
	}

	// p2: 16x10 JPEG
	if parsed.Images[1]["contentType"] != "image/jpeg" ||
		int(parsed.Images[1]["size"].(float64)) != len(realJPG) ||
		int(parsed.Images[1]["width"].(float64)) != 16 ||
		int(parsed.Images[1]["height"].(float64)) != 10 ||
		parsed.Images[1]["path"] != p2 {
		t.Errorf("JPEG entry mismatch: %#v", parsed.Images[1])
	}

	// p1: undecodable stub PNG omits width/height
	if parsed.Images[2]["contentType"] != "image/png" ||
		int(parsed.Images[2]["size"].(float64)) != len(pngImage) ||
		parsed.Images[2]["path"] != p1 {
		t.Errorf("stub PNG entry mismatch: %#v", parsed.Images[2])
	}
	if _, hasW := parsed.Images[2]["width"]; hasW {
		t.Errorf("undecodable image unexpectedly included width: %#v", parsed.Images[2])
	}
	if _, hasH := parsed.Images[2]["height"]; hasH {
		t.Errorf("undecodable image unexpectedly included height: %#v", parsed.Images[2])
	}
}

func TestAgentImageGetStreamsBytesAndHeaders(t *testing.T) {
	d := newImageDaemon(t)
	realPNG := makeRealPNG(t, 6, 4)
	realJPG := makeRealJPEG(t, 8, 5)
	pngID := filepath.Base(d.add(realPNG))
	jpgID := filepath.Base(d.add(realJPG))

	server, err := httpapi.NewAPIServer(httpapi.APIConfig{APIToken: "tok", BasePath: "/workspaces/container/1"}, d.api)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.Handler())
	defer srv.Close()

	// Unauthenticated requests are refused with 401.
	for _, u := range []string{
		srv.URL + "/workspaces/container/1/agent-worktrees/one/images",
		srv.URL + "/workspaces/container/1/agent-worktrees/one/images/" + pngID,
	} {
		res, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauth GET %s = %d, want 401", u, res.StatusCode)
		}
	}

	for _, tc := range []struct {
		id, contentType string
		want            []byte
	}{
		{pngID, "image/png", realPNG},
		{jpgID, "image/jpeg", realJPG},
	} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/workspaces/container/1/agent-worktrees/one/images/"+tc.id, nil)
		req.Header.Set("Authorization", "Bearer tok")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.id, res.StatusCode, got)
		}
		if res.Header.Get("Content-Type") != tc.contentType {
			t.Errorf("%s: Content-Type = %q, want %q", tc.id, res.Header.Get("Content-Type"), tc.contentType)
		}
		if res.Header.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: Cache-Control = %q", tc.id, res.Header.Get("Cache-Control"))
		}
		if res.Header.Get("Content-Length") != strconv.Itoa(len(tc.want)) {
			t.Errorf("%s: Content-Length = %q, want %d", tc.id, res.Header.Get("Content-Length"), len(tc.want))
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q", tc.id, res.Header.Get("X-Content-Type-Options"))
		}
		if !bytes.Equal(got, tc.want) {
			t.Errorf("%s: body mismatch (got %d bytes, want %d)", tc.id, len(got), len(tc.want))
		}
	}
}

func TestAgentImageReadRefusalsAndTraversal(t *testing.T) {
	d := newImageDaemon(t)
	validID := filepath.Base(d.add(makeRealPNG(t, 4, 4)))

	// Plant a .png file whose contents are actually JPEG (magic mismatch) and a .jpg with plain text.
	mismatchID := "00000000-0000-7000-8000-000000000010.png"
	garbageID := "00000000-0000-7000-8000-000000000011.jpg"
	if err := os.WriteFile(filepath.Join(d.dir, "one", mismatchID), jpegImage, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.dir, "one", garbageID), []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		method, path  string
		status        int
		code, message string
	}{
		"list unknown agent":       {http.MethodGet, "/agent-worktrees/two/images", 404, CodeAgentNotStarted, ""},
		"list invalid agent id":    {http.MethodGet, "/agent-worktrees/../images", 404, CodeNoSuchAgent, "No such agent"},
		"get unknown agent":        {http.MethodGet, "/agent-worktrees/two/images/" + validID, 404, CodeAgentNotStarted, ""},
		"get invalid agent id":     {http.MethodGet, "/agent-worktrees/../images/" + validID, 404, CodeNoSuchAgent, "No such agent"},
		"missing image":            {http.MethodGet, "/agent-worktrees/one/images/00000000-0000-7000-8000-000000000001.png", 404, "", "No such image"},
		"traversal dotdot":         {http.MethodGet, "/agent-worktrees/one/images/..", 404, "", "No such image"},
		"hidden file":              {http.MethodGet, "/agent-worktrees/one/images/.secret.png", 404, "", "No such image"},
		"arbitrary filename":       {http.MethodGet, "/agent-worktrees/one/images/foo.png", 404, "", "No such image"},
		"nested segment":           {http.MethodGet, "/agent-worktrees/one/images/a/b.png", 404, "", "No such endpoint"},
		"trailing slash":           {http.MethodGet, "/agent-worktrees/one/images/", 404, "", "No such endpoint"},
		"post on item":             {http.MethodPost, "/agent-worktrees/one/images/" + validID, 405, "", "Method not allowed"},
		"delete on item":           {http.MethodDelete, "/agent-worktrees/one/images/" + validID, 405, "", "Method not allowed"},
		"put on item":              {http.MethodPut, "/agent-worktrees/one/images/" + validID, 405, "", "Method not allowed"},
		"magic extension mismatch": {http.MethodGet, "/agent-worktrees/one/images/" + mismatchID, 404, "", "No such image"},
		"garbage content":          {http.MethodGet, "/agent-worktrees/one/images/" + garbageID, 404, "", "No such image"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		d.api.ServeHTTP(rec, req)
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: invalid JSON (%d): %s", name, rec.Code, rec.Body)
		}
		if rec.Code != tc.status || body["code"] != tc.code || (tc.message != "" && body["message"] != tc.message) {
			t.Errorf("%s: got %d %v, want %d code=%q msg=%q", name, rec.Code, body, tc.status, tc.code, tc.message)
		}
	}

	// Unwired agents -> 503.
	unwired := NewWorkspaceAPI(nil)
	unwired.WireWorktrees(d.rt.worktrees, nil)
	for _, path := range []string{"/agent-worktrees/one/images", "/agent-worktrees/one/images/" + validID} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		unwired.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("unwired GET %s = %d, want 503", path, rec.Code)
		}
	}
}

func TestAgentImageReadRefusesSymlinks(t *testing.T) {
	realPNG := makeRealPNG(t, 4, 4)
	symID := "00000000-0000-7000-8000-000000000055.png"

	// Case 1: symlink file inside the agent's image directory.
	d := newImageDaemon(t)
	outside := filepath.Join(d.fx.tmp, "outside.png")
	if err := os.WriteFile(outside, realPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	d.add(realPNG)
	if err := os.Symlink(outside, filepath.Join(d.dir, "one", symID)); err != nil {
		t.Fatal(err)
	}
	items, err := d.rt.ListImages("one")
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	for _, item := range items {
		if item.ID == symID {
			t.Errorf("ListImages exposed symlink %s", symID)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+symID, nil)
	rec := httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET symlink image = %d %s, want 404", rec.Code, rec.Body)
	}

	// Case 2: symlink at images or images/one folder itself.
	for _, at := range []string{"images", "images/one"} {
		d2 := newImageDaemon(t)
		target := filepath.Join(d2.fx.tmp, "target")
		if at == "images" {
			if err := os.MkdirAll(filepath.Join(target, "one"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(target, "one", symID), realPNG, 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(d2.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(target, symID), realPNG, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(target, filepath.Join(d2.fx.tmp, at)); err != nil {
			t.Fatal(err)
		}
		if _, err := d2.rt.ListImages("one"); err == nil {
			t.Errorf("%s: ListImages followed symlink", at)
		}
		if _, err := d2.rt.OpenImage("one", symID); err == nil {
			t.Errorf("%s: OpenImage followed symlink", at)
		}
	}
}
