package workspacemode

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

// filledWorkspace is a git host with the project "whole" (a wrapper, a submodule and one nested in
// it) and the project "other", and a workspace laid out as the filling container leaves it.
type filledWorkspace struct {
	t        *testing.T
	git, ws  string
	messages []Message
}

func newFilledWorkspace(t *testing.T) *filledWorkspace {
	t.Helper()
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	tmp := t.TempDir()
	x := &filledWorkspace{t: t, git: filepath.Join(tmp, "git"), ws: filepath.Join(tmp, "workspace")}
	for _, repo := range []string{"p-1/whole-whole", "p-1/part", "p-1/nested", "p-2/other-other"} {
		initBareRepoWithCommit(t, filepath.Join(x.git, repo))
	}
	x.push("p-1/part", func(w string) { x.addSubmodule(w, "nested", "webui") })
	x.push("p-1/whole-whole", func(w string) { x.addSubmodule(w, "part", "components/part") })
	for slug, wrapper := range map[string]string{"whole": "p-1/whole-whole", "other": "p-2/other-other"} {
		runTestGit(t, "", "-c", "protocol.file.allow=always", "clone", "--quiet", "--recurse-submodules", x.url(wrapper), x.path(slug))
	}
	return x
}

func (x *filledWorkspace) url(repo string) string { return "file://" + filepath.Join(x.git, repo) }

func (x *filledWorkspace) path(parts ...string) string {
	return filepath.Join(append([]string{x.ws, "base"}, parts...)...)
}

func (x *filledWorkspace) addSubmodule(w, name, path string) {
	runTestGit(x.t, w, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", "--name", name, "../"+name, path)
}

// push commits what change does to a clone of repo and answers the new head.
func (x *filledWorkspace) push(repo string, change func(clone string)) string {
	x.t.Helper()
	w := filepath.Join(x.t.TempDir(), "w")
	runTestGit(x.t, "", "clone", "--quiet", x.url(repo), w)
	change(w)
	runTestGit(x.t, w, "add", "-A")
	runTestGit(x.t, w, "commit", "--quiet", "-m", "change")
	runTestGit(x.t, w, "push", "--quiet", "origin", "main")
	return x.head(w)
}

// bump moves the gitlink of a submodule on the git host.
func (x *filledWorkspace) bump(repo, path, to string) string {
	return x.push(repo, func(w string) {
		runTestGit(x.t, w, "update-index", "--cacheinfo", "160000,"+to+","+path)
		// add -A would record the missing checkout as a removal.
		if err := os.MkdirAll(filepath.Join(w, path), 0o755); err != nil {
			x.t.Fatal(err)
		}
	})
}

func (x *filledWorkspace) head(dir string) string {
	x.t.Helper()
	return strings.TrimSpace(runTestGit(x.t, dir, "rev-parse", "HEAD"))
}

func (x *filledWorkspace) env() ProvisionEnv {
	return ProvisionEnv{WorkspaceID: "7", ProjectID: "p-1", RepoName: "whole-whole", GitBaseURL: "file://" + x.git}
}

func (x *filledWorkspace) start(move bool) {
	x.t.Helper()
	own := filledCheckout(x.path(), x.env())
	if own != x.path("whole") {
		x.t.Fatalf("the workspace's own checkout is %q", own)
	}
	if !provisionFilled(context.Background(), nil, own, move, x.env(), func(m Message) { x.messages = append(x.messages, m) }) {
		x.t.Fatalf("not provisioned: %+v", x.messages)
	}
}

func (x *filledWorkspace) warnings() (out []string) {
	for _, m := range x.messages {
		if l, ok := m.(DaemonLog); ok && V(l.Level) == "WARN" {
			out = append(out, V(l.Message))
		}
	}
	return out
}

func newFile(t *testing.T) func(string) {
	return func(w string) { writeTestFile(t, filepath.Join(w, "new.txt"), "new\n") }
}

func TestAFilledWorkspaceIsBroughtUpToDateAndNotCloned(t *testing.T) {
	x := newFilledWorkspace(t)
	nested := x.push("p-1/nested", newFile(t))
	part := x.bump("p-1/part", "webui", nested)
	whole := x.bump("p-1/whole-whole", "components/part", part)
	other := x.push("p-2/other-other", newFile(t))
	// Git is routed to the node's mirror, which is not there: the fetch must go past it.
	routing := filepath.Join(t.TempDir(), "gitconfig")
	writeTestFile(t, routing, "[url \"file:///no-mirror/\"]\n\tinsteadOf = file://"+x.git+"/\n")
	t.Setenv("GIT_CONFIG_GLOBAL", routing)
	inode := func() os.FileInfo {
		info, err := os.Stat(x.path("whole", ".git"))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	before := inode()

	// The wrapper's fetch may come before that of the submodule whose new commit it names.
	if why := fetchPastNode(x.path("whole"), "file://"+x.git, time.Minute); why != "" {
		t.Errorf("the wrapper alone cannot be fetched: %s", why)
	}
	x.start(true)

	for dir, want := range map[string]string{x.path("whole"): whole, x.path("other"): other,
		x.path("whole", "components/part"): part, x.path("whole", "components/part/webui"): nested} {
		if got := x.head(dir); got != want {
			t.Errorf("%s is at %s, want %s", dir, got, want)
		}
	}
	if w := x.warnings(); len(w) > 0 || !os.SameFile(before, inode()) {
		t.Fatalf("cloned again, or warned: %v", w)
	}
	last, ok := x.messages[len(x.messages)-1].(Provisioned)
	if !ok || V(last.Head) != whole {
		t.Fatalf("the last message is %+v", x.messages[len(x.messages)-1])
	}
	for _, m := range x.messages {
		if c, ok := m.(CommandChunk); ok && strings.Contains(V(c.Text), "Cloning") {
			t.Fatalf("something was cloned: %s", V(c.Text))
		}
	}
	if out := runTestGit(t, x.path("whole"), "status", "--porcelain", "--ignore-submodules=none"); out != "" {
		t.Fatalf("not clean: %s", out)
	}
}

func TestWorkInAFilledWorkspaceStaysAsItIs(t *testing.T) {
	x := newFilledWorkspace(t)
	old := x.head(x.path("other"))
	writeTestFile(t, x.path("other", "README.md"), "my edit\n")
	sub := x.path("whole", "components/part")
	runTestGit(t, sub, "commit", "--quiet", "--allow-empty", "-m", "mine")
	mine := x.head(sub)
	nestedDir := filepath.Join(sub, "webui")
	writeTestFile(t, filepath.Join(nestedDir, "README.md"), "my edit\n")

	part := x.bump("p-1/part", "webui", x.push("p-1/nested", newFile(t)))
	whole := x.bump("p-1/whole-whole", "components/part", part)
	x.push("p-2/other-other", newFile(t))
	x.start(true)

	if x.head(x.path("whole")) != whole || x.head(sub) != mine || x.head(x.path("other")) != old {
		t.Fatalf("a commit or an edited checkout was moved, or the clean wrapper was not: %+v", x.messages)
	}
	for _, file := range []string{x.path("other", "README.md"), filepath.Join(nestedDir, "README.md")} {
		if raw, _ := os.ReadFile(file); string(raw) != "my edit\n" {
			t.Errorf("%s lost its edit: %s", file, raw)
		}
	}
}

func TestAFilledWorkspaceGetsTheSubmodulesTheMirrorLacked(t *testing.T) {
	for _, path := range []string{"components/part", "components/part/webui"} {
		t.Run(path, func(t *testing.T) {
			x := newFilledWorkspace(t)
			dir := x.path("whole", path)
			gitDir := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "--path-format=absolute", "--git-dir"))
			for _, gone := range []string{dir, gitDir} {
				if err := os.RemoveAll(gone); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			x.start(true)
			if !there(x.path("whole", "components/part/webui/README.md")) {
				t.Fatalf("not added: %v", x.warnings())
			}
			if origin := repoOriginURL(dir); !strings.HasPrefix(origin, x.url("p-1/")) {
				t.Fatalf("its origin is %s", origin)
			}
		})
	}
}

func TestOneRepositoryThatCannotBeFetchedStopsNothing(t *testing.T) {
	x := newFilledWorkspace(t)
	whole := x.push("p-1/whole-whole", newFile(t))
	if err := os.RemoveAll(filepath.Join(x.git, "p-2")); err != nil {
		t.Fatal(err)
	}
	x.start(true)
	if x.head(x.path("whole")) != whole || len(x.warnings()) != 1 || !strings.Contains(x.warnings()[0], x.path("other")) {
		t.Fatalf("%v", x.warnings())
	}
}

// Were the wrapper moved without its submodule, every later start would take that one for somebody's work.
func TestAWrapperWaitsForTheCommitsOfItsSubmodules(t *testing.T) {
	for _, away := range []string{"p-1/part", "p-1/nested"} {
		t.Run(away, func(t *testing.T) {
			x := newFilledWorkspace(t)
			old := x.head(x.path("whole"))
			nested := x.push("p-1/nested", newFile(t))
			part := x.bump("p-1/part", "webui", nested)
			whole := x.bump("p-1/whole-whole", "components/part", part)
			repo := filepath.Join(x.git, away)
			if err := os.Rename(repo, repo+".away"); err != nil {
				t.Fatal(err)
			}
			x.start(true)
			if got := x.head(x.path("whole")); got != old {
				t.Fatalf("the wrapper moved to %s: %v", got, x.warnings())
			}
			if err := os.Rename(repo+".away", repo); err != nil {
				t.Fatal(err)
			}
			x.start(true)
			if x.head(x.path("whole")) != whole || x.head(x.path("whole", "components/part")) != part || x.head(x.path("whole", "components/part/webui")) != nested {
				t.Fatalf("the next start did not bring it up to date: %v", x.warnings())
			}
		})
	}
}

// A git host that takes the connection and never answers.
func TestAGitHostThatHangsDoesNotHoldTheWorkspaceUp(t *testing.T) {
	x := newFilledWorkspace(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file:http")
	release := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(host.Close)
	t.Cleanup(func() { close(release) })
	for slug, wrapper := range map[string]string{"whole": "p-1/whole-whole", "other": "p-2/other-other"} {
		runTestGit(t, x.path(slug), "remote", "set-url", "origin", host.URL+"/"+wrapper)
	}
	before := filledUpdateTime
	filledUpdateTime = time.Second
	t.Cleanup(func() { filledUpdateTime = before })
	env := x.env()
	env.GitBaseURL = host.URL
	began := time.Now()
	if !provisionFilled(context.Background(), nil, x.path("whole"), true, env, func(m Message) { x.messages = append(x.messages, m) }) {
		t.Fatalf("not provisioned: %+v", x.messages)
	}
	if took := time.Since(began); took > 20*time.Second {
		t.Fatalf("it took %s", took)
	}
	if !strings.Contains(strings.Join(x.warnings(), "\n"), x.path("whole")+" stays as it was filled") {
		t.Fatalf("%v", x.warnings())
	}
}

func TestAnOriginThatIsNotRightIsSetRight(t *testing.T) {
	for name, origin := range map[string]string{"renamed": "p-1/older-older", "edited": ""} {
		t.Run(name, func(t *testing.T) {
			x := newFilledWorkspace(t)
			url := "https://example.org/fork"
			if origin != "" {
				url = x.url(origin)
			}
			runTestGit(t, x.path("whole"), "remote", "set-url", "origin", url)
			head := x.push("p-1/whole-whole", newFile(t))
			x.start(true)
			if got := repoOriginURL(x.path("whole")); got != x.url("p-1/whole-whole") || x.head(x.path("whole")) != head {
				t.Fatalf("its origin is %s: %v", got, x.warnings())
			}
		})
	}
}

// The filling leaves out a wrapper without a commit. base is not empty then, so nothing can be cloned into it.
func TestAWrapperThatTheFillingLeftOutIsCloned(t *testing.T) {
	x := newFilledWorkspace(t)
	if err := os.RemoveAll(x.path("whole")); err != nil {
		t.Fatal(err)
	}
	x.start(true)
	if !there(x.path("whole", "components/part/webui/README.md")) || !there(x.path("other", "README.md")) || len(x.warnings()) != 0 {
		t.Fatalf("%+v", x.messages)
	}
	// The same when it left out every wrapper.
	for _, slug := range []string{"whole", "other"} {
		if err := os.RemoveAll(x.path(slug)); err != nil {
			t.Fatal(err)
		}
	}
	if rt := x.runtime(CheckoutRelease, ""); !rt.filled || rt.baseDir != x.path("whole") {
		t.Fatalf("filled %v, base %s", rt.filled, rt.baseDir)
	}
	x.start(true)
	if !there(x.path("whole", "components/part/webui/README.md")) || len(x.warnings()) != 0 {
		t.Fatalf("%+v", x.messages)
	}
	// Still without one, it is an empty clone, as in every workspace.
	runTestGit(t, "", "init", "--quiet", "--bare", "-b", "main", filepath.Join(x.git, "p-3/none-none"))
	env := x.env()
	env.ProjectID, env.RepoName = "p-3", "none-none"
	own := filledCheckout(x.path(), env)
	if own != x.path("none") || !provisionFilled(context.Background(), nil, own, true, env, func(Message) {}) || !hasGit(own) {
		t.Fatalf("an empty wrapper at %q was not cloned", own)
	}
}

func TestAFilledWorkspacesOwnCloneThatWasCutOffIsCompleted(t *testing.T) {
	x := newFilledWorkspace(t)
	own := x.path("whole")
	for _, gone := range []string{".git/index", ".gitmodules", "README.md"} {
		if err := os.Remove(filepath.Join(own, gone)); err != nil {
			t.Fatal(err)
		}
	}
	head := x.push("p-1/whole-whole", newFile(t))
	x.start(true)
	if said := x.warnings(); len(said) != 1 || !strings.Contains(said[0], "is now completed: 2 missing files added") {
		t.Errorf("warnings %q", said)
	}
	if status := runTestGit(t, own, "status", "--porcelain"); status != "" || x.head(own) != head {
		t.Errorf("at %s, want %s, status %q", x.head(own), head, status)
	}
}

func TestWhatIsNoFilledWorkspace(t *testing.T) {
	x := newFilledWorkspace(t)
	stranger := x.env()
	stranger.RepoName = "part"
	if got := filledCheckout(x.path(), stranger); got != "" {
		t.Errorf("another repository's workspace took %s", got)
	}
	if got := filledCheckout(filepath.Join(x.ws, "none"), x.env()); got != "" {
		t.Errorf("an empty workspace took %s", got)
	}
	// The layout of the workspaces that exist: one checkout in base itself.
	runTestGit(t, "", "init", "--quiet", x.path())
	if got := filledCheckout(x.path(), x.env()); got != "" {
		t.Errorf("a workspace with a checkout in base took %s", got)
	}
}

func (x *filledWorkspace) runtime(checkout string, binary string) *Runtime {
	x.t.Helper()
	cfg := LoadConfig(func(key string) string {
		return map[string]string{EnvCheckout: checkout, EnvWorkspaceID: "ws-7", EnvRepoName: "whole-whole", EnvProjectID: "p-1",
			EnvClaudeMount: filepath.Join(x.t.TempDir(), "claude"), EnvGitBaseURL: "file://" + x.git, EnvTermGraceMS: "200"}[key]
	})
	rt, err := NewRuntime(cfg, RuntimeOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), WorkspaceDir: x.ws,
		Processes: covRTProcessRunner{}, SkipProvision: true, CheckoutBinary: binary})
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Close(ctx)
	})
	return rt
}

func TestTheAgentsOfAFilledWorkspaceWorkInItsOwnWrapper(t *testing.T) {
	x := newFilledWorkspace(t)
	rt := x.runtime("", "")
	if !rt.filled || rt.baseDir != x.path("whole") || rt.agentsDir != filepath.Join(x.ws, "agents") {
		t.Fatalf("filled %v, base %s, agents %s", rt.filled, rt.baseDir, rt.agentsDir)
	}
	worktrees := NewAgentWorktrees(rt.baseDir, rt.agentsDir, rt.wrapperName())
	dir, err := worktrees.Ensure("agent-1", "work/agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(x.ws, "agents", "agent-1", "whole-whole") || !there(filepath.Join(dir, "components/part/README.md")) {
		t.Fatalf("the agent's worktree is %s", dir)
	}
	// A repository of the project's own configuration is read from there too.
	writeTestFile(t, x.path("whole", DefaultConfigRelPath), "version: 1\nframeworks:\n  - kind: go\n")
	rt.configState.Reload()
	if len(rt.configState.Config().Frameworks) != 1 {
		t.Fatalf("the configuration is %+v", rt.configState.State())
	}
}

// The desk's checkouts are moved by the followers of the releases alone.
func TestTheDesksFilledCheckoutsAreFollowed(t *testing.T) {
	x := newFilledWorkspace(t)
	old := x.head(x.path("whole"))
	x.push("p-1/whole-whole", newFile(t))
	x.start(false)
	if x.head(x.path("whole")) != old {
		t.Fatal("the desk's checkout was moved to the head of main")
	}
	if rt := x.runtime(CheckoutRelease, ""); rt.baseDir != x.path("whole") {
		t.Fatalf("the desk works in %s", rt.baseDir)
	}

	o := newOthers(t)
	o.o.cfg.Dir, o.o.cfg.GitBaseURL, o.o.cfg.OwnProjectID = x.path(), "file://"+x.git, "p-own"
	o.projects(project("p-1", "whole"), project("p-2", "other"))
	o.o.pass()
	o.follows(x.path("other"), 1)
	// Gone or another project's: a checkout that was not made here is never deleted.
	o.projects(project("p-9", "other"))
	o.o.pass()
	if !there(x.path("other", "README.md")) || !there(x.path("whole", "README.md")) {
		t.Fatal("a checkout was deleted")
	}
}

// fill has the real command fill the workspace ws-7 below root from a mirror of the git host, which url serves.
func (x *filledWorkspace) fill() (root, url string) {
	x.t.Helper()
	t := x.t
	root = t.TempDir()
	host := httptest.NewServer(&cgi.Handler{Path: filepath.Join(strings.TrimSpace(runTestGit(t, "", "--exec-path")), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + x.git, "GIT_HTTP_EXPORT_ALL=1"}})
	t.Cleanup(host.Close)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file:http")
	for _, repo := range []string{"p-1/whole-whole", "p-1/part", "p-1/nested", "p-2/other-other"} {
		runTestGit(t, "", "clone", "--quiet", "--mirror", x.url(repo), filepath.Join(root, "mirror/githost", repo+".git"))
	}
	argv, err := workspacefill.Command("ws-7", host.URL, []workspacefill.Project{
		{ID: "p-1", Slug: "whole", Wrapper: "whole-whole"}, {ID: "p-2", Slug: "other", Wrapper: "other-other"}})
	if err != nil {
		t.Fatal(err)
	}
	fill := exec.Command(argv[0], argv[1:]...)
	fill.Env = append(os.Environ(), "QITS_FILL_ROOT="+root, fmt.Sprintf("QITS_FILL_OWNER=%d:%d", os.Getuid(), os.Getgid()))
	if out, err := fill.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return root, host.URL
}

// The command that qits-workspaces runs on the node, on a mirror of this git host: what it leaves is what
// this daemon takes for a filled workspace, with nothing to clone and nothing to warn of.
func TestTheLayoutOfTheFillingCommand(t *testing.T) {
	x := newFilledWorkspace(t)
	root, url := x.fill()
	part := x.bump("p-1/part", "webui", x.push("p-1/nested", newFile(t)))
	whole := x.bump("p-1/whole-whole", "components/part", part)

	base := filepath.Join(root, "workspaces/ws-7/base")
	env := x.env()
	env.GitBaseURL = url
	own := filledCheckout(base, env)
	if own != filepath.Join(base, "whole") {
		t.Fatalf("the workspace's own checkout is %q", own)
	}
	if !provisionFilled(context.Background(), nil, own, true, env, func(m Message) { x.messages = append(x.messages, m) }) || len(x.warnings()) > 0 {
		t.Fatalf("%+v", x.messages)
	}
	if x.head(own) != whole || x.head(filepath.Join(own, "components/part")) != part || !there(filepath.Join(own, "components/part/webui/new.txt")) {
		t.Fatal("it is not up to date")
	}
	// The agents' own worktrees come from there.
	dir, err := NewAgentWorktrees(own, filepath.Join(root, "workspaces/ws-7/agents"), "whole-whole").Ensure("agent-1", "work/agent-1")
	if err != nil || !there(filepath.Join(dir, "components/part/README.md")) {
		t.Fatalf("%s: %v", dir, err)
	}
}

func TestCheckoutsOfAFilledWorkspaceThatWereCutOffAreCompleted(t *testing.T) {
	x := newFilledWorkspace(t)
	x.push("p-2/other-other", newFile(t))
	modules := x.path("whole", ".git", "modules", "part")
	nested := x.path("whole", "components/part/webui")
	runTestGit(t, x.path("other"), "pull", "--quiet")
	writeTestFile(t, x.path("whole", "components/part", "README.md"), "mine\n")
	remove(t, filepath.Join(modules, "index"), filepath.Join(modules, "modules", "nested", "index"), filepath.Join(nested, "README.md"),
		x.path("other", ".git", "index"), x.path("other", "new.txt"))
	said := func(text string) (n int) {
		for _, m := range x.messages {
			if l, ok := m.(DaemonLog); ok {
				n += strings.Count(V(l.Message), text)
			}
		}
		return n
	}

	x.start(true)

	if n := said("was cut off during its checkout and is now completed"); n != 3 || len(x.warnings()) != 1 {
		t.Errorf("%d completed: %+v", n, x.messages)
	}
	for dir, want := range map[string]string{x.path("whole", "components/part"): " M README.md\n", nested: "", x.path("other"): ""} {
		if status := runTestGit(t, dir, "status", "--porcelain"); status != want {
			t.Errorf("%s: %q", dir, status)
		}
	}

	// Killed while it was downloaded: cloned anew, whether the mirror has it or not.
	its := filepath.Join(modules, "modules", "nested")
	runTestGit(t, filepath.Join(x.git, "p-1", "nested"), "config", "uploadpack.allowFilter", "true")
	remove(t, filepath.Join(nested, "README.md"), filepath.Join(nested, ".git"), its)
	x.start(true) // the daemon's own clone, a partial one
	remove(t, filepath.Join(nested, "README.md"), filepath.Join(its, "index"), filepath.Join(its, "logs"), filepath.Join(its, "HEAD"), filepath.Join(its, "refs", "heads", "main"))
	x.messages = nil
	x.start(true)
	if n := said("it is cloned again"); n != 1 || len(x.warnings()) != 0 {
		t.Errorf("%+v", x.messages)
	}
	if status := runTestGit(t, nested, "status", "--porcelain"); status != "" {
		t.Errorf("%q", status)
	}
	x.messages = nil
	x.start(true)
	if said("cut off") != 0 {
		t.Errorf("a whole workspace: %+v", x.messages)
	}
}

// Two submodules were cut off during their checkout, and the host that has the contents of their files hangs.
func TestCompletingSubmodulesOfAFilledWorkspaceEndsInTime(t *testing.T) {
	x := newFilledWorkspace(t)
	x.push("p-1/whole-whole", func(w string) { x.addSubmodule(w, "nested", "components/second") })
	for _, repo := range []string{"part", "nested"} {
		runTestGit(t, filepath.Join(x.git, "p-1", repo), "config", "uploadpack.allowFilter", "true")
		runTestGit(t, filepath.Join(x.git, "p-1", repo), "config", "uploadpack.allowAnySHA1InWant", "true")
	}
	runTestGit(t, x.path("whole"), "pull", "--quiet")
	subs := []string{x.path("whole", "components/part"), x.path("whole", "components/second")}
	for i, repo := range []string{"part", "nested"} {
		_ = os.RemoveAll(subs[i])
		runTestGit(t, "", "clone", "--quiet", "--no-checkout", PartialCloneFilter, x.url("p-1/"+repo), subs[i])
	}
	before, path := filledUpdateTime, os.Getenv("PATH")
	filledUpdateTime = time.Second
	t.Cleanup(func() { filledUpdateTime = before })
	t.Setenv("PATH", covOSFakeGitDir(t, `case " $* " in *" --no-write-fetch-head "*) sleep 20; exit 128;; esac
PATH="`+path+`" exec git "$@"`)+string(os.PathListSeparator)+path)
	began := time.Now()
	x.start(true)
	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("the start took %s", took)
	}
	for _, sub := range subs {
		if said := strings.Join(x.warnings(), "\n"); !strings.Contains(said, "the submodule at "+sub+" is left as it is: ") ||
			!strings.Contains(said, "there was no time left to complete it; the next start does") {
			t.Errorf("nothing is said of %s:\n%s", sub, said)
		}
	}

	filledUpdateTime = before
	t.Setenv("PATH", path)
	x.messages = nil
	x.start(true)
	for _, sub := range subs {
		if status := runTestGit(t, sub, "status", "--porcelain"); status != "" {
			t.Errorf("%s after the next start:\n%s", sub, status)
		}
	}
}

// git submodule sync --recursive stops at the first submodule that fails.
func TestEachSubmoduleGetsItsOriginBesideABrokenOne(t *testing.T) {
	x := newFilledWorkspace(t)
	noPauses(t)
	x.push("p-1/whole-whole", func(w string) { x.addSubmodule(w, "nested", "a-first") })
	old := filepath.Join(filepath.Dir(x.git), "old")
	if err := os.CopyFS(old, os.DirFS(x.git)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "base")
	runTestGit(t, "", "-c", "protocol.file.allow=always", "clone", "--quiet", "--recurse-submodules", "file://"+old+"/p-1/whole-whole", dir)
	modules := filepath.Join(dir, ".git", "modules")
	writeTestFile(t, filepath.Join(modules, "nested", "HEAD"), "") // a-first
	start := func() (warnings string) {
		t.Helper()
		if !ProvisionDir(dir, x.env(), func(m Message) {
			if l, ok := m.(DaemonLog); ok && V(l.Level) == "WARN" {
				warnings += V(l.Message) + "\n"
			}
		}) {
			t.Fatalf("not provisioned:\n%s", warnings)
		}
		return warnings
	}
	listed := func() string {
		paths, _ := submodulePaths(dir)
		return strings.Join(paths, ",")
	}
	part, webui := filepath.Join(dir, "components", "part"), filepath.Join(dir, "components", "part", "webui")
	// A lock that cannot be removed: this origin cannot be set.
	lock := filepath.Join(modules, "part", "config.lock")
	writeTestFile(t, filepath.Join(lock, "x"), "")

	said := start()
	if !strings.Contains(said, "git submodule sync fails for the submodule at "+filepath.Join(dir, "a-first")+": ") ||
		!strings.Contains(said, "git submodule sync fails for the submodule at "+part+": ") {
		t.Errorf("warnings:\n%s", said)
	}
	if origin := repoOriginURL(part); origin != "file://"+old+"/p-1/part" {
		t.Fatalf("the origin of %s is %s", part, origin)
	}
	if got := listed(); got != "" {
		t.Errorf("listed: %s", got)
	}

	// One that can be is, with the ones below it.
	remove(t, lock)
	writeTestFile(t, lock, "")
	said = start()
	if strings.Contains(said, "submodule at "+part+":") || !strings.Contains(said, "submodule at "+filepath.Join(dir, "a-first")+":") {
		t.Errorf("warnings:\n%s", said)
	}
	for sub, name := range map[string]string{part: "part", webui: "nested"} {
		if origin := repoOriginURL(sub); origin != x.url("p-1/"+name) {
			t.Errorf("the origin of %s is %s", sub, origin)
		}
	}
	if got := listed(); got != "components/part,components/part/webui" {
		t.Errorf("listed: %s", got)
	}
}

func TestUnfilledWorkspaceFailsProvisioning(t *testing.T) {
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, "git")
	initBareRepoWithCommit(t, filepath.Join(gitDir, "p-1", "whole-whole"))
	wsDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	failedCh := make(chan ProvisionFailed, 1)
	_, wsURL, connected := covRTStartWSServer(t, func(frame string) {
		msg, err := Decode([]byte(frame))
		if err != nil {
			return
		}
		if pf, ok := msg.(ProvisionFailed); ok {
			select {
			case failedCh <- pf:
			default:
			}
		}
	})

	cfg := LoadConfig(func(key string) string {
		return map[string]string{
			EnvURL:         wsURL,
			EnvWorkspaceID: "ws-7",
			EnvProjectID:   "p-1",
			EnvRepoName:    "whole-whole",
			EnvGitBaseURL:  "file://" + gitDir,
			EnvClaudeMount: filepath.Join(tmp, "claude"),
			EnvTermGraceMS: "200",
		}[key]
	})

	var rt *Runtime
	gotSpans := spansOf(t, func(spans *telemetry.Spans) {
		var err error
		rt, err = NewRuntime(cfg, RuntimeOptions{
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
			Spans:         spans,
			WorkspaceDir:  wsDir,
			Processes:     covRTProcessRunner{},
			SkipProvision: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rt.filled {
			t.Fatal("expected unfilled workspace")
		}
		if err := rt.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-connected:
		case <-time.After(3 * time.Second):
			t.Fatal("control socket did not connect")
		}
		rt.startProvisioning()
		select {
		case pf := <-failedCh:
			if V(pf.WorkspaceID) != "ws-7" || !strings.Contains(V(pf.Message), "not filled from the node's git mirror") {
				t.Fatalf("unexpected ProvisionFailed: %+v", pf)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ProvisionFailed")
		}
		if err := rt.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	if hasGit(rt.baseDir) || hasGit(filepath.Join(wsDir, "base", "whole")) {
		t.Fatal("unfilled workspace must not clone")
	}
	rt.mu.RLock()
	started := rt.worktrees != nil || rt.originSync != nil || rt.agents != nil
	rt.mu.RUnlock()
	if started {
		t.Fatal("startWorkspace must not run on an unfilled workspace")
	}
	var sawProvision bool
	for _, s := range gotSpans {
		if s.Name == "provision" {
			sawProvision = true
			if !s.Failed || s.Reason != "not_configured" {
				t.Errorf("provision span = %+v, want failed not_configured", s)
			}
		}
		if s.Name == "provision.clone" || s.Name == "provision.submodules" {
			t.Errorf("unexpected clone/submodule span on unfilled workspace: %+v", s)
		}
	}
	if !sawProvision {
		t.Errorf("expected provision span, got %+v", gotSpans)
	}
}
