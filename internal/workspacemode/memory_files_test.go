package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

const memoryIndex = "-workspace/MEMORY.md"

type memoryFixture struct {
	*testing.T
	files    *MemoryFiles
	projects string
	log      *bytes.Buffer
}

func newMemoryFixture(t *testing.T) memoryFixture {
	mount, log := t.TempDir(), &bytes.Buffer{}
	return memoryFixture{t, NewMemoryFiles(mount, slog.New(slog.NewTextHandler(log, nil))), filepath.Join(mount, ".claude", "projects"), log}
}

func (f memoryFixture) onDisk(path string) string {
	folder, name, _ := strings.Cut(path, "/")
	return filepath.Join(f.projects, folder, "memory", name)
}

func (f memoryFixture) put(path, content string) {
	f.Helper()
	file := f.onDisk(path)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		f.Fatal(err)
	}
}

func (f memoryFixture) holds(path, want string) {
	f.Helper()
	if raw, err := os.ReadFile(f.onDisk(path)); err != nil || string(raw) != want {
		f.Fatalf("%s holds %q (%v), want %q", path, raw, err, want)
	}
}

func (f memoryFixture) list() apigen.MemoryFileList {
	f.Helper()
	list, err := f.files.List()
	if err != nil {
		f.Fatal(err)
	}
	return list
}

func (f memoryFixture) refused(err error, status int, code string) {
	f.Helper()
	var refusal *MemoryFileError
	if !errors.As(err, &refusal) || refusal.Status != status || refusal.Code != code {
		f.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func listedPaths(list apigen.MemoryFileList) []string {
	paths := []string{}
	for _, file := range list.Files {
		paths = append(paths, file.Path)
	}
	return paths
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestTheGrammarOfAMemoryPath(t *testing.T) {
	f := newMemoryFixture(t)
	long := strings.Repeat("a", 253)
	for path, valid := range map[string]bool{
		memoryIndex: true, "a/b.md": true, ".hidden/b.md": true, "...x/b..md": true, "a/" + long[1:] + ".md": true,
		"": false, "a": false, "a/": false, "/b.md": false, "a/b.txt": false, "a/.b.md": false, "a/.md": false,
		"./b.md": false, "../b.md": false, "a/../b.md": false, "a/b/c.md": false, "a//b.md": false, "/etc/b.md": false,
		"a/b c.md": false, "a/ü.md": false, "a/b.md\n": false, "a\x00/b.md": false, `a\b.md`: false, "a/" + long + ".md": false,
	} {
		want := http.StatusBadRequest
		if valid {
			want = http.StatusNotFound
		}
		_, err := f.files.Read(path)
		var refusal *MemoryFileError
		if !errors.As(err, &refusal) || refusal.Status != want {
			t.Errorf("read %q: %v", path, err)
		}
		if err := f.files.Delete(path, sha256Hex("")); !errors.As(err, &refusal) || refusal.Status != want {
			t.Errorf("delete %q: %v", path, err)
		}
		if _, err := f.files.Write(path, "x", time.Now(), nil); (err == nil) != valid {
			t.Errorf("write %q: %v", path, err)
		}
	}
}

func TestTheListHoldsTheFilesAndNamesWhatItSkips(t *testing.T) {
	f := newMemoryFixture(t)
	f.put("-workspace/b.md", "b")
	f.put(memoryIndex, "index")
	f.put("-workspace-base/a.md", "")
	f.put("-workspace/full.md", strings.Repeat("x", MaxMemoryFileBytes))
	// Not to copy.
	f.put("-workspace/big.md", strings.Repeat("x", MaxMemoryFileBytes+1))
	f.put("-workspace/latin1.md", "\xe9")
	symlink(t, "MEMORY.md", f.onDisk("-workspace/link.md"))
	symlink(t, "nowhere", f.onDisk("-workspace/dangling.md"))
	if err := os.Mkdir(f.onDisk("-workspace/folder.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(f.onDisk("-workspace/pipe.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not of the grammar, or no memory at all.
	f.put("-workspace/notes.txt", "x")
	f.put("-workspace/.hidden.md", "x")
	f.put("-workspace/with space.md", "x")
	f.put("with space/a.md", "x")
	if err := os.WriteFile(filepath.Join(f.projects, "-workspace", "s1.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.projects, "-no-memory"), 0o700); err != nil {
		t.Fatal(err)
	}

	list := f.list()
	// By path: '-' sorts before '/'.
	if want := []string{"-workspace-base/a.md", memoryIndex, "-workspace/b.md", "-workspace/full.md"}; !slices.Equal(listedPaths(list), want) {
		t.Fatalf("files %v", listedPaths(list))
	}
	if want := []string{"-workspace/big.md", "-workspace/dangling.md", "-workspace/folder.md", "-workspace/latin1.md", "-workspace/link.md", "-workspace/pipe.md"}; !slices.Equal(list.Skipped, want) {
		t.Fatalf("skipped %v", list.Skipped)
	}
	if !list.Complete || list.Files[1].Size != 5 || list.Files[1].Sha256 != sha256Hex("index") {
		t.Fatalf("%+v", list)
	}
	for _, path := range list.Skipped {
		_, err := f.files.Read(path)
		f.refused(err, 409, CodeMemoryFileChanged)
		_, err = f.files.Write(path, "x", time.Now(), nil)
		f.refused(err, 409, CodeMemoryFileChanged)
		f.refused(f.files.Delete(path, sha256Hex("index")), 409, CodeMemoryFileChanged)
	}
	f.holds(memoryIndex, "index")

	// Each is logged once, and again only after it was gone.
	f.list()
	if n := strings.Count(f.log.String(), "\n"); n != len(list.Skipped) {
		t.Fatalf("%d log lines:\n%s", n, f.log)
	}
}

func TestNoSymlinkedFolderIsFollowed(t *testing.T) {
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "memory", "a.md")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]func(f memoryFixture){
		"folder": func(f memoryFixture) { symlink(t, outside, filepath.Join(f.projects, "linked")) },
		"memory folder": func(f memoryFixture) {
			symlink(t, filepath.Join(outside, "memory"), filepath.Join(f.projects, "linked", "memory"))
		},
		"folder within": func(f memoryFixture) { symlink(t, "-workspace", filepath.Join(f.projects, "linked")) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMemoryFixture(t)
			f.put("-workspace/a.md", "secret")
			link(f)
			// What it hides is not known, so nothing may count as deleted.
			if list := f.list(); list.Complete || !slices.Equal(listedPaths(list), []string{"-workspace/a.md"}) || len(list.Skipped) != 0 {
				t.Fatalf("%+v", list)
			}
			_, err := f.files.Read("linked/a.md")
			f.refused(err, 409, CodeMemoryFileChanged)
			_, err = f.files.Write("linked/new.md", "x", time.Now(), nil)
			f.refused(err, 409, CodeMemoryFileChanged)
			f.refused(f.files.Delete("linked/a.md", sha256Hex("secret")), 409, CodeMemoryFileChanged)
			f.holds("-workspace/a.md", "secret")
			if entries, _ := os.ReadDir(filepath.Dir(secret)); len(entries) != 1 {
				t.Fatalf("written through the link: %v", entries)
			}
		})
	}
}

func TestAnUnreadableFileIsSkippedAndAnUnreadableFolderMakesTheListIncomplete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	f := newMemoryFixture(t)
	f.put(memoryIndex, "index")
	f.put("closed/a.md", "a")
	if err := os.Chmod(f.onDisk(memoryIndex), 0); err != nil {
		t.Fatal(err)
	}
	if list := f.list(); !list.Complete || !slices.Equal(list.Skipped, []string{memoryIndex}) || len(list.Files) != 1 {
		t.Fatalf("%+v", list)
	}
	closed := filepath.Dir(f.onDisk("closed/a.md"))
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	if list := f.list(); list.Complete || len(list.Files) != 0 {
		t.Fatalf("%+v", list)
	}
}

func TestTheListEndsAtAThousandFiles(t *testing.T) {
	f := newMemoryFixture(t)
	for i := range MaxMemoryFiles {
		f.put(fmt.Sprintf("b/%04d.md", i), "")
	}
	if list := f.list(); !list.Complete || len(list.Files) != MaxMemoryFiles {
		t.Fatalf("complete %v with %d files", list.Complete, len(list.Files))
	}
	f.put("a/first.md", "")
	list := f.list()
	if list.Complete || len(list.Files) != MaxMemoryFiles || list.Files[0].Path != "a/first.md" || list.Files[MaxMemoryFiles-1].Path != "b/0998.md" {
		t.Fatalf("complete %v with %d files, %s to %s", list.Complete, len(list.Files), list.Files[0].Path, list.Files[len(list.Files)-1].Path)
	}
}

func TestPlatformTokensAreMaskedAndTheOriginalStays(t *testing.T) {
	f := newMemoryFixture(t)
	raw := "token: " + redact.TokenPrefix + strings.Repeat("A", redact.TokenBodyLength) + "\n"
	masked := redact.Tokens(raw)
	f.put(memoryIndex, raw)

	listed := f.list().Files[0]
	read, err := f.files.Read(memoryIndex)
	if err != nil || read.Content != masked || read.Sha256 != sha256Hex(masked) || listed.Sha256 != read.Sha256 || listed.Size != int64(len(raw)) {
		t.Fatalf("%+v %+v %v", listed, read, err)
	}

	// The same text with another time: only the time is taken.
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	written, err := f.files.Write(memoryIndex, masked, at, &read.Sha256)
	if err != nil || written.Sha256 != read.Sha256 || !written.ModifiedAt.Equal(at) {
		t.Fatalf("%+v %v", written, err)
	}
	f.holds(memoryIndex, raw)

	written, err = f.files.Write("-workspace/new.md", raw, at, nil)
	if err != nil || written.Sha256 != sha256Hex(masked) {
		t.Fatalf("%+v %v", written, err)
	}
	f.holds("-workspace/new.md", masked)
}

func TestAWriteNeedsTheExpectedFile(t *testing.T) {
	f := newMemoryFixture(t)
	old, wrong := sha256Hex("old"), sha256Hex("wrong")
	write := func(expected *string) error {
		_, err := f.files.Write(memoryIndex, "new", time.Now(), expected)
		return err
	}
	f.refused(write(&old), 409, CodeMemoryFileChanged) // no folder
	f.put("-workspace/other.md", "x")
	f.refused(write(&old), 409, CodeMemoryFileChanged) // no file
	f.put(memoryIndex, "old")
	f.refused(write(nil), 409, CodeMemoryFileChanged)
	f.refused(write(&wrong), 409, CodeMemoryFileChanged)
	f.holds(memoryIndex, "old")
	if err := os.Chmod(f.onDisk(memoryIndex), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := write(&old); err != nil {
		t.Fatal(err)
	}
	f.holds(memoryIndex, "new")
	if info, err := os.Stat(f.onDisk(memoryIndex)); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("%v %v", info.Mode(), err)
	}
	_, err := f.files.Write(memoryIndex, strings.Repeat("x", MaxMemoryFileBytes+1), time.Now(), nil)
	f.refused(err, 400, "")
	// Nothing staged is left behind.
	if entries, _ := os.ReadDir(filepath.Dir(f.onDisk(memoryIndex))); len(entries) != 2 {
		t.Fatalf("%v", entries)
	}
}

func TestOfConcurrentWritesOneSucceeds(t *testing.T) {
	f := newMemoryFixture(t)
	f.put(memoryIndex, "old")
	old := sha256Hex("old")
	results := make([]error, 20)
	var group sync.WaitGroup
	for i := range results {
		group.Go(func() { _, results[i] = f.files.Write(memoryIndex, fmt.Sprint(i), time.Now(), &old) })
	}
	group.Wait()
	written := 0
	for _, err := range results {
		if err == nil {
			written++
			continue
		}
		f.refused(err, 409, CodeMemoryFileChanged)
	}
	if written != 1 {
		t.Fatalf("%d writes succeeded", written)
	}
}

func TestANewFileIsForItsOwnerOnly(t *testing.T) {
	f := newMemoryFixture(t)
	if _, err := f.files.Write(memoryIndex, "x", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	file := f.onDisk(memoryIndex)
	for path, want := range map[string]os.FileMode{file: 0o600, filepath.Dir(file): 0o700, filepath.Dir(filepath.Dir(file)): 0o700} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", path, info.Mode(), err)
		}
	}
}

func TestADeleteNeedsTheExpectedFile(t *testing.T) {
	f := newMemoryFixture(t)
	f.refused(f.files.Delete(memoryIndex, sha256Hex("x")), 404, CodeNoSuchMemoryFile)
	f.put(memoryIndex, "old")
	f.refused(f.files.Delete(memoryIndex, sha256Hex("wrong")), 409, CodeMemoryFileChanged)
	f.holds(memoryIndex, "old")
	if err := f.files.Delete(memoryIndex, sha256Hex("old")); err != nil {
		t.Fatal(err)
	}
	f.refused(f.files.Delete(memoryIndex, sha256Hex("old")), 404, CodeNoSuchMemoryFile)
	_, err := f.files.Read(memoryIndex)
	f.refused(err, 404, CodeNoSuchMemoryFile)
}

func TestTheModifiedTimeIsKeptToTheMillisecond(t *testing.T) {
	f := newMemoryFixture(t)
	sent := time.Date(2026, 3, 4, 5, 6, 7, 891_999_999, time.FixedZone("", 3600))
	want := "2026-03-04T04:06:07.891Z"
	written, err := f.files.Write(memoryIndex, "x", sent, nil)
	if err != nil {
		t.Fatal(err)
	}
	read, err := f.files.Read(memoryIndex)
	if err != nil {
		t.Fatal(err)
	}
	for door, at := range map[string]time.Time{"write": written.ModifiedAt, "read": read.ModifiedAt, "list": f.list().Files[0].ModifiedAt} {
		if at.Format(time.RFC3339Nano) != want {
			t.Errorf("%s: %s", door, at.Format(time.RFC3339Nano))
		}
	}
}

func TestTheVolumeIDIsMadeOnce(t *testing.T) {
	mount := t.TempDir()
	ids := make([]string, 16)
	var group sync.WaitGroup
	for i := range ids {
		group.Go(func() { // each a daemon of its own
			list, err := NewMemoryFiles(mount, nil).List()
			if err != nil {
				t.Error(err)
			}
			ids[i] = list.VolumeID
		})
	}
	group.Wait()
	if ids = slices.Compact(ids); len(ids) != 1 || len(ids[0]) != 36 {
		t.Fatalf("%v", ids)
	}
	if entries, _ := os.ReadDir(filepath.Join(mount, ".claude", "projects")); len(entries) != 1 {
		t.Fatalf("%v", entries)
	}
	if other := newMemoryFixture(t).list().VolumeID; other == ids[0] {
		t.Fatal("two volumes have the same id")
	}
}

func TestABrokenVolumeIDIsNeverReplaced(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "text": "no id", "braces": "{3f2504e0-4f89-11d3-9a0c-0305e82c3301}"} {
		t.Run(name, func(t *testing.T) {
			f := newMemoryFixture(t)
			f.list()
			file := filepath.Join(f.projects, memoryVolumeID)
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := f.files.List()
			f.refused(err, 503, "")
			if raw, _ := os.ReadFile(file); string(raw) != content {
				t.Fatalf("replaced by %q", raw)
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		f := newMemoryFixture(t)
		symlink(t, "elsewhere", filepath.Join(f.projects, memoryVolumeID))
		_, err := f.files.List()
		f.refused(err, 503, "")
	})
}

// memoryWatched is a watch over a real volume, polled by hand on the clock of a synctest bubble.
type memoryWatched struct {
	memoryFixture
	memoryWatch
	sent      int
	connected bool
}

func watchMemory(t *testing.T) *memoryWatched {
	w := &memoryWatched{memoryFixture: newMemoryFixture(t), connected: true}
	w.memoryWatch = memoryWatch{stats: w.files.Stats, nudge: func() bool {
		if w.connected {
			w.sent++
		}
		return w.connected
	}}
	return w
}

// after polls once the time has passed and checks how many nudges there were by then.
func (w *memoryWatched) after(passed time.Duration, sent int) {
	w.Helper()
	time.Sleep(passed)
	w.poll()
	if w.sent != sent {
		w.Fatalf("%d nudges, want %d", w.sent, sent)
	}
}

func TestAChangeIsToldOnceItIsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watchMemory(t)
		w.after(0, 0) // the first look is no change
		w.put(memoryIndex, "1")
		w.after(time.Second, 0)
		w.put(memoryIndex, "22")
		w.after(1900*time.Millisecond, 0)
		w.after(1900*time.Millisecond, 0)
		w.after(100*time.Millisecond, 1)
		w.after(time.Hour, 1)

		if err := os.Remove(w.onDisk(memoryIndex)); err != nil {
			t.Fatal(err)
		}
		w.after(time.Second, 1)
		w.after(2*time.Second, 2)

		// The time alone tells of a change at the same size.
		w.put(memoryIndex, "a")
		w.after(time.Second, 2)
		w.after(2*time.Second, 3)
		if err := os.Chtimes(w.onDisk(memoryIndex), time.Unix(1, 0), time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
		w.after(time.Second, 3)
		w.after(2*time.Second, 4)
	})
}

func TestWhatIsPutBackIsNoChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watchMemory(t)
		w.after(0, 0)
		w.put(memoryIndex, "1")
		w.after(time.Second, 0)
		if err := os.Remove(w.onDisk(memoryIndex)); err != nil {
			t.Fatal(err)
		}
		w.after(time.Second, 0)
		w.after(time.Hour, 0)
	})
}

func TestANudgeWaitsForTheSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watchMemory(t)
		w.after(0, 0)
		w.connected = false
		w.put(memoryIndex, "1")
		w.after(time.Second, 0)
		w.after(time.Hour, 0)
		w.connected = true
		w.after(time.Second, 1)
		w.after(time.Hour, 1)
	})
}

func TestTheMemoryNudgeIsSentOnlyWithAConnection(t *testing.T) {
	frames := make(chan Message, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if msg, err := Decode(raw); err == nil {
				frames <- msg
			}
		}
	}))
	defer srv.Close()
	cfg := Config{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Token: "t", WorkspaceID: "7"}
	rt := &Runtime{cfg: cfg}
	if rt.nudgeMemory() {
		t.Fatal("sent without a socket")
	}
	rt.controlSocket = NewControlSocket(cfg, ControlSocketHandlers{WorkspaceID: "7"}, nil)
	if rt.nudgeMemory() {
		t.Fatal("sent without a connection")
	}
	rt.controlSocket.Start(t.Context())
	defer rt.controlSocket.Close()
	for deadline := time.Now().Add(10 * time.Second); !rt.nudgeMemory(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no connection")
		}
	}
	for {
		select {
		case msg := <-frames:
			if changed, ok := msg.(WorkspaceChanged); ok {
				if V(changed.Topic) != "memory" || V(changed.WorkspaceID) != "7" {
					t.Fatalf("%+v", changed)
				}
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no nudge arrived")
		}
	}
}

func TestAMissingVolumeIsNoChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := watchMemory(t)
		w.put(memoryIndex, "1")
		w.after(0, 0)
		away := w.files.claudeMount + "-away"
		if err := os.Rename(w.files.claudeMount, away); err != nil {
			t.Fatal(err)
		}
		w.after(time.Hour, 0)
		w.after(time.Hour, 0)
		if err := os.Rename(away, w.files.claudeMount); err != nil {
			t.Fatal(err)
		}
		w.after(time.Hour, 0)
		w.after(time.Hour, 0)

		if stats, ok := NewMemoryFiles("", nil).Stats(); ok {
			t.Fatalf("%v", stats)
		}
	})
}

func TestTheMemoryDoorsOverHTTP(t *testing.T) {
	f := newMemoryFixture(t)
	api := NewWorkspaceAPI(nil) // no agent and no checkout is known
	api.WireMemoryFiles(f.files)
	call := func(method, target, body string, status int, code string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
		var answer map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		if got, _ := answer["code"].(string); rec.Code != status || got != code {
			t.Fatalf("%s %s answered %d %s, want %d %s", method, target, rec.Code, rec.Body, status, code)
		}
		return answer
	}
	content := MemoryFilesPath + "/content"
	at := func(path string) string { return content + "?path=" + url.QueryEscape(path) }
	body := func(text, expected string) string {
		return `{"path":"` + memoryIndex + `","content":"` + text + `","modifiedAt":"2026-01-02T03:04:05.678Z"` + expected + `}`
	}
	sum := sha256Hex("one")

	empty := call("GET", MemoryFilesPath, "", 200, "")
	if len(empty["files"].([]any)) != 0 || len(empty["skipped"].([]any)) != 0 || empty["complete"] != true {
		t.Fatalf("%v", empty)
	}
	call("GET", at(memoryIndex), "", 404, CodeNoSuchMemoryFile)
	call("PUT", content, body("one", `,"expectedSha256":"`+sum+`"`), 409, CodeMemoryFileChanged)
	if written := call("PUT", content, body("one", ""), 200, ""); written["sha256"] != sum || written["modifiedAt"] != "2026-01-02T03:04:05.678Z" {
		t.Fatalf("%v", written)
	}
	call("PUT", content, body("two", `,"expectedSha256":null`), 409, CodeMemoryFileChanged)
	if read := call("GET", at(memoryIndex), "", 200, ""); read["content"] != "one" || read["path"] != memoryIndex || read["sha256"] != sum {
		t.Fatalf("%v", read)
	}
	// JSON may need six bytes for each of the text's.
	call("PUT", content, body(strings.Repeat(`\u0001`, MaxMemoryFileBytes), `,"expectedSha256":"`+sum+`"`), 200, "")
	call("PUT", content, body("one", `,"expectedSha256":"`+sha256Hex(strings.Repeat("\x01", MaxMemoryFileBytes))+`"`), 200, "")

	for name, wrong := range map[string]string{
		"no object": `[]`, "no JSON": `{`, "nothing": ``, "no path": `{"content":"x","modifiedAt":"2026-01-02T03:04:05Z"}`,
		"no content": `{"path":"a/b.md","modifiedAt":"2026-01-02T03:04:05Z"}`, "no time": `{"path":"a/b.md","content":"x"}`,
		"a wrong time": `{"path":"a/b.md","content":"x","modifiedAt":"today"}`, "a number": `{"path":"a/b.md","content":1,"modifiedAt":"2026-01-02T03:04:05Z"}`,
		"a wrong hash": body("x", `,"expectedSha256":"abc"`), "an empty hash": body("x", `,"expectedSha256":""`), "a hash of a wrong type": body("x", `,"expectedSha256":1`),
		"a path outside":  `{"path":"../b.md","content":"x","modifiedAt":"2026-01-02T03:04:05Z"}`,
		"too long a text": body(strings.Repeat("x", MaxMemoryFileBytes+1), ""), "too long a body": body(strings.Repeat("x", maxMemoryBodyBytes), ""),
	} {
		t.Run(name, func(t *testing.T) { call("PUT", content, wrong, 400, "") })
	}
	call("GET", content, "", 400, "")
	call("GET", at("../../x.md"), "", 400, "")
	call("DELETE", at(memoryIndex), "", 400, "")
	call("DELETE", at("a/b")+"&expectedSha256="+sum, "", 400, "")
	call("DELETE", at(memoryIndex)+"&expectedSha256="+sha256Hex("two"), "", 409, CodeMemoryFileChanged)
	if gone := call("DELETE", at(memoryIndex)+"&expectedSha256="+sum, "", 200, ""); gone["path"] != memoryIndex {
		t.Fatalf("%v", gone)
	}
	call("DELETE", at(memoryIndex)+"&expectedSha256="+sum, "", 404, CodeNoSuchMemoryFile)

	call("POST", MemoryFilesPath, "", 405, "")
	call("POST", content, "", 405, "")
	call("GET", MemoryFilesPath+"/other", "", 404, "")

	if err := os.WriteFile(filepath.Join(f.projects, memoryVolumeID), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	call("GET", MemoryFilesPath, "", 503, "")
	api = NewWorkspaceAPI(nil)
	call("GET", MemoryFilesPath, "", 503, "")
	call("GET", at(memoryIndex), "", 503, "")
	call("PUT", content, body("one", ""), 503, "")
	call("DELETE", at(memoryIndex)+"&expectedSha256="+sum, "", 503, "")
}
