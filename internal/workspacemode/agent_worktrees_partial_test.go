package workspacemode

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A submodule's main moved on after its partial clone was made, so the clone lacks the
// new file contents. The git host gives them for the credential only (qits-4792).
func TestAnAgentsCheckoutHoldsWhatThePartialCloneLacks(t *testing.T) {
	tmp := t.TempDir()
	hosted := filepath.Join(tmp, "host")
	backend := strings.TrimSpace(Git(tmp, "--exec-path").Stdout) + "/git-http-backend"
	var strict atomic.Bool
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, token, _ := r.BasicAuth(); token != "tok" {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strict.Load() && bytes.Contains(body, []byte("have ")) {
			// qits-githost sends no content of a commit that the clone says it has.
			http.Error(w, "nothing to send", http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		(&cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + hosted, "GIT_HTTP_EXPORT_ALL=1"}}).ServeHTTP(w, r)
	}))
	defer host.Close()

	global := filepath.Join(tmp, "gitconfig")
	helper := `!f() { [ -n "$QITS_TOKEN" ] && echo username=u && echo "password=$QITS_TOKEN"; }; f`
	mustGit(t, tmp, "config", "--file", global, "credential.helper", helper)
	mustGit(t, tmp, "config", "--file", global, "user.name", "t")
	mustGit(t, tmp, "config", "--file", global, "user.email", "t@example.test")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("QITS_TOKEN", "tok")

	seeds := map[string]string{}
	for _, name := range []string{"wrapper", "one"} {
		bare, seed := filepath.Join(hosted, name+".git"), filepath.Join(tmp, "seed-"+name)
		mustGit(t, tmp, "init", "--bare", "-b", "main", bare)
		mustGit(t, bare, "config", "uploadpack.allowFilter", "true")
		mustGit(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")
		mustGit(t, tmp, "clone", bare, seed)
		covOSCommitFile(t, seed, "a.txt", "first\n", "first")
		mustGit(t, seed, "push", "origin", "main")
		seeds[name] = seed
	}
	covOSCommitFile(t, seeds["wrapper"], ".gitmodules", "[submodule \"one\"]\n\tpath = components/one\n\turl = ../one.git\n", "declare")
	head := strings.TrimSpace(Git(seeds["one"], "rev-parse", "HEAD").Stdout)
	mustGit(t, seeds["wrapper"], "update-index", "--add", "--cacheinfo", "160000,"+head+",components/one")
	mustGit(t, seeds["wrapper"], "commit", "-m", "pin")
	mustGit(t, seeds["wrapper"], "push", "origin", "main")

	base := filepath.Join(tmp, "base")
	online := func(dir string, args ...string) {
		t.Helper()
		if out := GitNetwork(dir, WorkspaceCredential(), args...); !out.OK() {
			t.Fatalf("git %v: %s", args, out.Message())
		}
	}
	online(tmp, "clone", PartialCloneFilter, host.URL+"/wrapper.git", base)
	online(base, "submodule", "update", "--init", PartialCloneFilter)
	for _, name := range []string{"wrapper", "one"} {
		covOSCommitFile(t, seeds[name], "a.txt", "second\n", "second")
		mustGit(t, seeds[name], "push", "origin", "main")
	}
	online(base, "fetch", "origin")
	online(filepath.Join(base, "components/one"), "fetch", "origin")

	logs := &bytes.Buffer{}
	worktrees := NewAgentWorktrees(base, filepath.Join(tmp, "agents"), "wrapper")
	worktrees.SetLogger(slog.New(slog.NewTextHandler(logs, nil)))
	strict.Store(true)
	dir, err := worktrees.Ensure("a1", "external/a1")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"a.txt", "components/one/a.txt"} {
		if got, err := os.ReadFile(filepath.Join(dir, file)); string(got) != "second\n" {
			t.Errorf("%s: %q %v\n%s", file, got, err, logs)
		}
	}
}
