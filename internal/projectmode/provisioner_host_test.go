package projectmode

import (
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Provisioning against a git host over real HTTP, with a second server that must never hear
// of it (qits-5078): the container's own bearer goes with every request to the git host.

const hostTestBearer = "Bearer container-token"

// estate is a git host that wants the bearer, and a foreign host that records what reaches it.
type estate struct {
	t      *testing.T
	root   string // the git host's repositories: <root>/<project>/<name>
	cfg    string
	base   string // the git host's base URL
	target string // the project container's checkout
	// climb is a relative submodule URL that leaves the git host for the foreign one.
	climb   string
	foreign string

	mu     sync.Mutex
	hits   []string
	moved  map[string]bool // repositories the git host redirects to the foreign host
	served []string
}

func newEstate(t *testing.T) *estate {
	t.Helper()
	tmp := t.TempDir()
	e := &estate{t: t, root: filepath.Join(tmp, "host"), cfg: writeTestGitConfig(t, tmp),
		target: filepath.Join(tmp, "workspace"), moved: map[string]bool{}}
	t.Setenv("GIT_CONFIG_GLOBAL", e.cfg)
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")

	backend := &cgi.Handler{
		Path: filepath.Join(runGit(t, e.cfg, tmp, "--exec-path"), "git-http-backend"),
		Root: "/git",
		Env:  []string{"GIT_PROJECT_ROOT=" + e.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=" + e.cfg},
	}
	// The foreign host serves the same repositories, so that nothing but the fix keeps git away.
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.hits = append(e.hits, fmt.Sprintf("%s (with the bearer: %v)", r.URL.Path, r.Header.Get("Authorization") == hostTestBearer))
		e.mu.Unlock()
		r.URL.Path = strings.Replace(r.URL.Path, ".git/", "/", 1)
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(foreign.Close)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != hostTestBearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		e.mu.Lock()
		e.served = append(e.served, r.URL.Path)
		parts := strings.Split(r.URL.Path, "/")
		moved := len(parts) > 3 && e.moved[parts[3]]
		e.mu.Unlock()
		if moved {
			http.Redirect(w, r, foreign.URL+r.URL.RequestURI(), http.StatusFound)
			return
		}
		// As qits-githost does: ".git" is an alias.
		r.URL.Path = strings.Replace(r.URL.Path, ".git/", "/", 1)
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(host.Close)
	e.base = host.URL + "/git"
	e.foreign = foreign.URL + "/git/p1/"
	e.climb = "../../../../" + strings.TrimPrefix(e.foreign, "http://")
	return e
}

// commit adds a commit to the repository name: the .gitmodules text and gitlinks (path -> sha).
func (e *estate) commit(name, gitmodules string, gitlinks map[string]string) string {
	e.t.Helper()
	work := filepath.Join(filepath.Dir(e.root), "work", name)
	bare := filepath.Join(e.root, "p1", name)
	if _, err := os.Stat(work); err != nil {
		if err := os.MkdirAll(work, 0o755); err != nil {
			e.t.Fatal(err)
		}
		runGit(e.t, e.cfg, work, "init", "-q")
		runGit(e.t, e.cfg, filepath.Dir(work), "init", "-q", "--bare", bare)
	}
	file := func(name, text string, flags int) {
		f, err := os.OpenFile(filepath.Join(work, name), os.O_CREATE|os.O_WRONLY|flags, 0o644)
		if err != nil {
			e.t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			e.t.Fatal(err)
		}
		runGit(e.t, e.cfg, work, "add", name)
	}
	file("file.txt", name+"\n", os.O_APPEND)
	if gitmodules != "" {
		file(".gitmodules", gitmodules, os.O_TRUNC)
	}
	for path, sha := range gitlinks {
		runGit(e.t, e.cfg, work, "update-index", "--add", "--cacheinfo", "160000,"+sha+","+path)
	}
	runGit(e.t, e.cfg, work, "commit", "-qm", name)
	runGit(e.t, e.cfg, work, "push", "-q", bare, "HEAD:refs/heads/main")
	return runGit(e.t, e.cfg, work, "rev-parse", "HEAD")
}

func entry(name, path, url string) string {
	return fmt.Sprintf("[submodule %q]\n\tpath = %s\n\turl = %s\n", name, path, url)
}

func (e *estate) provision() []Message {
	e.t.Helper()
	var msgs []Message
	if !ProvisionInto(e.target, ProvisionEnv{ProjectID: "p1", RepoName: "wrap", GitBaseURL: e.base,
		GitAuthorization: hostTestBearer}, func(m Message) { msgs = append(msgs, m) }) {
		e.t.Fatalf("provision failed: %#v", msgs)
	}
	return msgs
}

// follow moves the checkout to the wrapper's new main without touching a submodule.
func (e *estate) follow() {
	e.t.Helper()
	runGit(e.t, e.cfg, e.target, "-c", "http.extraHeader=Authorization: "+hostTestBearer,
		"fetch", "-q", "--no-recurse-submodules", "origin", "main")
	runGit(e.t, e.cfg, e.target, "checkout", "-q", "--detach", "FETCH_HEAD")
}

func (e *estate) wantNoForeignRequest() {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.hits) != 0 {
		e.t.Errorf("the foreign host got %d requests, the first: %s", len(e.hits), e.hits[0])
	}
}

func (e *estate) wantAt(path, sha string) {
	e.t.Helper()
	dir := filepath.Join(e.target, path)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		e.t.Errorf("%s is not checked out: %v", path, err)
		return
	}
	if got := runGit(e.t, e.cfg, dir, "rev-parse", "HEAD"); got != sha {
		e.t.Errorf("%s is at %s, want %s", path, got, sha)
	}
}

func TestASubmoduleURLNeverLeavesTheGitHost(t *testing.T) {
	for name, urlOf := range map[string]func(*estate) string{
		"relative": func(e *estate) string { return e.climb + "lib.git" },
		"absolute": func(e *estate) string { return e.foreign + "lib.git" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEstate(t)
			lib := e.commit("lib", "", nil)
			e.commit("wrap", entry("lib", "components/lib", urlOf(e)), map[string]string{"components/lib": lib})
			e.provision()
			e.wantNoForeignRequest()
			e.wantAt("components/lib", lib)
		})
		t.Run("nested "+name, func(t *testing.T) {
			e := newEstate(t)
			leaf := e.commit("leaf", "", nil)
			mid := e.commit("mid", entry("leaf", "webui", urlOf(e)[:len(urlOf(e))-len("lib.git")]+"leaf.git"), map[string]string{"webui": leaf})
			e.commit("wrap", entry("mid", "mid", "../mid.git"), map[string]string{"mid": mid})
			e.provision()
			e.wantNoForeignRequest()
			e.wantAt("mid/webui", leaf)
		})
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	e := newEstate(t)
	lib := e.commit("lib", "", nil)
	other := e.commit("other", "", nil)
	e.commit("wrap", entry("lib", "lib", "../lib.git")+entry("other", "other", "../other.git"),
		map[string]string{"lib": lib, "other": other})
	e.moved["lib"], e.moved["lib.git"] = true, true
	e.provision()
	e.wantNoForeignRequest()
	e.wantAt("other", other)
}

// A volume outlives its container, so it can hold what an earlier version wrote.
func TestAStoredURLDoesNotSurvive(t *testing.T) {
	setup := func(t *testing.T) (e *estate, lib, mid string) {
		e = newEstate(t)
		leaf := e.commit("leaf", "", nil)
		mid = e.commit("mid", entry("leaf", "webui", "../leaf.git"), map[string]string{"webui": leaf})
		lib = e.commit("lib", "", nil)
		e.commit("wrap", entry("mid", "mid", "../mid.git")+entry("lib", "lib", "../lib.git"),
			map[string]string{"mid": mid, "lib": lib})
		e.provision()
		return e, lib, mid
	}

	t.Run("in the superproject", func(t *testing.T) {
		e, lib, _ := setup(t)
		runGit(t, e.cfg, e.target, "submodule", "deinit", "-f", "lib")
		if err := os.RemoveAll(filepath.Join(e.target, ".git/modules/lib")); err != nil {
			t.Fatal(err)
		}
		runGit(t, e.cfg, e.target, "config", "submodule.lib.url", e.foreign+"lib.git")
		e.provision()
		e.wantNoForeignRequest()
		e.wantAt("lib", lib)
	})
	t.Run("in the submodule", func(t *testing.T) {
		e, _, mid := setup(t)
		runGit(t, e.cfg, filepath.Join(e.target, "lib"), "remote", "set-url", "origin", e.foreign+"lib.git")
		lib := e.commit("lib", "", nil)
		e.commit("wrap", "", map[string]string{"lib": lib})
		e.follow()
		e.provision()
		e.wantNoForeignRequest()
		e.wantAt("lib", lib)
		e.wantAt("mid", mid)
	})
	t.Run("in a submodule that is not checked out", func(t *testing.T) {
		e, _, _ := setup(t)
		runGit(t, e.cfg, filepath.Join(e.target, "lib"), "remote", "set-url", "origin", e.foreign+"lib.git")
		runGit(t, e.cfg, e.target, "submodule", "deinit", "-f", "lib")
		lib := e.commit("lib", "", nil)
		e.commit("wrap", "", map[string]string{"lib": lib})
		e.follow()
		e.provision()
		e.wantNoForeignRequest()
		e.wantAt("lib", lib)
	})
	// git's own fetch of mid would go on into webui before webui's turn came.
	t.Run("in a nested submodule", func(t *testing.T) {
		e, lib, _ := setup(t)
		runGit(t, e.cfg, filepath.Join(e.target, "mid/webui"), "remote", "set-url", "origin", e.foreign+"leaf.git")
		leaf := e.commit("leaf", "", nil)
		mid := e.commit("mid", "", map[string]string{"webui": leaf})
		e.commit("wrap", "", map[string]string{"mid": mid})
		e.follow()
		e.provision()
		e.wantNoForeignRequest()
		e.wantAt("mid/webui", leaf)
		e.wantAt("lib", lib)
	})
	t.Run("under two values", func(t *testing.T) {
		e, _, _ := setup(t)
		runGit(t, e.cfg, filepath.Join(e.target, "lib"), "config", "--replace-all", "remote.origin.url", e.foreign+"lib.git")
		runGit(t, e.cfg, filepath.Join(e.target, "lib"), "config", "--add", "remote.origin.url", e.base+"/p1/lib")
		lib := e.commit("lib", "", nil)
		e.commit("wrap", "", map[string]string{"lib": lib})
		e.follow()
		e.provision()
		e.wantNoForeignRequest()
		e.wantAt("lib", lib)
	})
}

// git reads the entry of a path by its own rules, so one entry's update can use another's URL.
func TestNoEntryOfGitmodulesSmugglesItsURL(t *testing.T) {
	for name, gitmodules := range map[string]func(*estate) string{
		"a path that matches all": func(e *estate) string {
			return entry("all", ".", "../lib.git") + entry("lib", "lib", e.climb+"lib.git")
		},
		"two names for one path": func(e *estate) string {
			return entry("good", "lib", "../lib.git") + entry("lib", "lib", e.climb+"lib.git")
		},
		"a name with a space": func(e *estate) string {
			return entry("all", ".", "../lib.git") + entry("my lib", "lib", e.climb+"lib.git")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEstate(t)
			lib := e.commit("lib", "", nil)
			e.commit("wrap", gitmodules(e), map[string]string{"lib": lib})
			e.provision()
			e.wantNoForeignRequest()
			if got := runGit(t, e.cfg, e.target, "config", "remote.origin.url"); got != e.base+"/p1/wrap" {
				t.Errorf("the wrapper's own origin became %s", got)
			}
		})
	}
}

// Without a URL there is nothing to fetch, not even from a URL an earlier entry left behind.
func TestAnEmptyOrMissingURLContactsNobodyElse(t *testing.T) {
	for name, line := range map[string]string{"empty": "\turl =\n", "missing": ""} {
		t.Run(name, func(t *testing.T) {
			e := newEstate(t)
			lib := e.commit("lib", "", nil)
			other := e.commit("other", "", nil)
			e.commit("wrap", "[submodule \"lib\"]\n\tpath = lib\n"+line+entry("other", "other", "../other.git"),
				map[string]string{"lib": lib, "other": other})
			e.provision()
			e.wantAt("other", other)
			if _, err := os.Stat(filepath.Join(e.target, "lib", ".git")); err == nil {
				t.Error("lib was checked out from nowhere")
			}
			runGit(t, e.cfg, e.target, "config", "submodule.lib.url", e.foreign+"lib.git")
			e.provision()
			e.wantNoForeignRequest()
		})
	}
}

// What .gitmodules may not do anyway: git refuses the command, and no file of a checkout is
// read as configuration.
func TestARepositoryFileBringsNoOtherSetting(t *testing.T) {
	e := newEstate(t)
	lib := e.commit("lib", "", nil)
	other := e.commit("other", "", nil)
	mark := filepath.Join(filepath.Dir(e.root), "ran")
	mid := e.commit("mid", entry("lib", "lib", "../lib.git")+"\tupdate = !touch "+mark+"\n", map[string]string{"lib": lib})
	e.commit("wrap", entry("mid", "mid", "../mid.git")+entry("other", "other", "../other.git")+
		"[url \""+e.foreign+"\"]\n\tinsteadOf = "+e.base+"/p1/\n[http]\n\tfollowRedirects = true\n",
		map[string]string{"mid": mid, "other": other})
	e.provision()
	e.wantNoForeignRequest()
	e.wantAt("other", other)
	if _, err := os.Stat(mark); err == nil {
		t.Error("the update command ran")
	}
}

func TestProvisioningOverHTTPWithNestedSubmodules(t *testing.T) {
	e := newEstate(t)
	leaf := e.commit("leaf", "", nil)
	mid := e.commit("mid", entry("leaf", "webui", "../leaf.git"), map[string]string{"webui": leaf})
	lib := e.commit("lib", "", nil)
	e.commit("wrap", entry("mid", "components/a/mid", "../mid.git")+entry("lib", "components/a/lib", "../lib.git"),
		map[string]string{"components/a/mid": mid, "components/a/lib": lib})
	e.provision()
	e.wantAt("components/a/mid", mid)
	e.wantAt("components/a/mid/webui", leaf)
	e.wantAt("components/a/lib", lib)

	// An earlier version left the URLs as git resolved them, with ".git": the same
	// repositories, so they stay, and nothing is fetched again.
	runGit(t, e.cfg, e.target, "submodule", "sync", "-q", "--recursive")
	e.served = nil
	for _, m := range e.provision() {
		if log, ok := m.(DaemonLog); ok && log.Level == "WARN" {
			t.Errorf("a checkout that is in place was warned about: %s", log.Message)
		}
	}
	if len(e.served) != 0 {
		t.Errorf("a checkout that is in place was fetched: %v", e.served)
	}
	if got := runGit(t, e.cfg, e.target, "config", "submodule.lib.url"); got != e.base+"/p1/lib.git" {
		t.Errorf("the URL of lib was rewritten to %s", got)
	}

	leaf = e.commit("leaf", "", nil)
	mid = e.commit("mid", "", map[string]string{"webui": leaf})
	e.commit("wrap", "", map[string]string{"components/a/mid": mid})
	e.follow()
	e.provision()
	e.wantAt("components/a/mid", mid)
	e.wantAt("components/a/mid/webui", leaf)
	e.wantAt("components/a/lib", lib)
	e.wantNoForeignRequest()
}

// The second line of defence, should a URL ever get through: the bearer stays behind.
func TestTheBearerIsBoundToTheGitHost(t *testing.T) {
	e := newEstate(t)
	e.commit("lib", "", nil)
	env := GitEnvironment(ProvisionEnv{GitBaseURL: e.base + "/", GitAuthorization: hostTestBearer})
	for _, url := range []string{e.foreign + "lib", e.base + "/p1/lib"} {
		if exit := runStreaming([]string{"git", "ls-remote", url}, env, "", func(Message) {}); exit != 0 {
			t.Fatalf("git ls-remote %s exited %d", url, exit)
		}
	}
	if len(e.served) == 0 || len(e.hits) == 0 {
		t.Fatalf("requests: git host %d, foreign host %d", len(e.served), len(e.hits))
	}
	for _, hit := range e.hits {
		if !strings.HasSuffix(hit, "false)") {
			t.Errorf("the foreign host got %s", hit)
		}
	}
}
