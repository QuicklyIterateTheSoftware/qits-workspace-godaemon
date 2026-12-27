package workspacemode

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cutOffHost is a git host with a wrapper that has one submodule. A git that checks one of the two out
// while armed is killed at the file .cut, which comes after .a and before everything else.
type cutOffHost struct {
	t           *testing.T
	base, armed string
	calm        string
	env         ProvisionEnv
	files       map[string]string
}

func newCutOffHost(t *testing.T) *cutOffHost {
	t.Helper()
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	tmp := t.TempDir()
	h := &cutOffHost{t: t, base: filepath.Join(tmp, "git"), armed: filepath.Join(tmp, "armed"), calm: filepath.Join(tmp, "calm"),
		files: map[string]string{".a": strings.Repeat("first\n", 50), ".cut": "cut\n", ".gitattributes": ".cut filter=stop\n",
			"config": "[core]\n\tsshCommand = a file of the repository, no config\n", "dir/one": "one\n", "dir/two": "two\n"}}
	h.env = ProvisionEnv{WorkspaceID: "ws-1", ProjectID: "proj-1", RepoName: "repo-a", GitBaseURL: "file://" + h.base}
	// Its parent goes first, else git worktree add tidies up after the git reset it runs.
	stop := filepath.Join(tmp, "stop")
	writeTestFile(t, stop, "read -r _ _ _ parent _ < /proc/$1/stat\n[ \"$(cat /proc/$parent/comm)\" = git ] && kill -9 $parent\nkill -9 $1\n")
	writeTestFile(t, h.armed, "[filter \"stop\"]\n\tsmudge = sh "+stop+" $PPID\n")
	writeTestFile(t, h.calm, "")
	t.Setenv("GIT_CONFIG_GLOBAL", h.calm)
	for _, name := range []string{"sub", "repo-a"} {
		bare, seed := filepath.Join(h.base, "proj-1", name), filepath.Join(tmp, "seed-"+name)
		initBareRepoWithCommit(t, bare)
		runTestGit(t, bare, "config", "uploadpack.allowFilter", "true")
		runTestGit(t, bare, "config", "uploadpack.allowAnySHA1InWant", "true")
		runTestGit(t, tmp, "clone", "--quiet", bare, seed)
		for file, text := range h.files {
			writeTestFile(t, filepath.Join(seed, file), text)
		}
		if err := os.Symlink("dir/one", filepath.Join(seed, "link")); err != nil {
			t.Fatal(err)
		}
		if name == "repo-a" {
			runTestGit(t, seed, "submodule", "--quiet", "add", "../sub", "parts/sub")
		}
		runTestGit(t, seed, "add", ".")
		runTestGit(t, seed, "commit", "--quiet", "-m", "files")
		runTestGit(t, seed, "push", "--quiet", "origin", "main")
	}
	return h
}

// killing runs do while every checkout is killed.
func (h *cutOffHost) killing(do func()) {
	h.t.Helper()
	h.t.Setenv("GIT_CONFIG_GLOBAL", h.armed)
	do()
	h.t.Setenv("GIT_CONFIG_GLOBAL", h.calm)
}

func (h *cutOffHost) start(dir string) (ok bool, failure, logs string) {
	var lines []string
	ok = ProvisionDir(dir, h.env, func(m Message) {
		switch m := m.(type) {
		case DaemonLog:
			lines = append(lines, V(m.Level)+" "+V(m.Message))
		case ProvisionFailed:
			failure = V(m.Message)
		}
	})
	return ok, failure, strings.Join(lines, "\n")
}

// cutOff is a clone that was killed during its checkout.
func (h *cutOffHost) cutOff() string {
	h.t.Helper()
	dir := filepath.Join(h.t.TempDir(), "base")
	h.killing(func() {
		if ok, _, logs := h.start(dir); ok {
			h.t.Fatalf("the clone was not killed:\n%s", logs)
		}
	})
	h.isCutOff(dir)
	return dir
}

// isCutOff checks that a killed git leaves what the daemon goes by.
func (h *cutOffHost) isCutOff(dir string) {
	h.t.Helper()
	gitDir := strings.TrimSpace(runTestGit(h.t, dir, "rev-parse", "--absolute-git-dir"))
	runTestGit(h.t, dir, "rev-parse", "--verify", "HEAD^{commit}")
	for path, want := range map[string]bool{filepath.Join(dir, ".a"): true, filepath.Join(dir, ".gitmodules"): false,
		filepath.Join(gitDir, "index"): false, filepath.Join(gitDir, "index.lock"): true} {
		if _, err := os.Lstat(path); (err == nil) != want {
			h.t.Fatalf("a killed checkout: %s is there: %v, want %v", path, err == nil, want)
		}
	}
}

// isWhole checks that dir has all files and nothing to report.
func (h *cutOffHost) isWhole(dir string) {
	h.t.Helper()
	for file, want := range h.files {
		if got, err := os.ReadFile(filepath.Join(dir, file)); string(got) != want {
			h.t.Errorf("%s in %s: %q %v", file, dir, got, err)
		}
	}
	if status := runTestGit(h.t, dir, "status", "--porcelain"); status != "" {
		h.t.Errorf("%s is not clean:\n%s", dir, status)
	}
	gitDir := strings.TrimSpace(runTestGit(h.t, dir, "rev-parse", "--absolute-git-dir"))
	for _, left := range []string{"index.lock", "locked", cutOffScratch} {
		if _, err := os.Lstat(filepath.Join(gitDir, left)); err == nil {
			h.t.Errorf("%s is left in %s", left, gitDir)
		}
	}
}

func TestACloneCutOffDuringItsCheckoutIsCompleted(t *testing.T) {
	h := newCutOffHost(t)
	for name, arrange := range map[string]func(dir string){
		"killed": func(string) {},
		"with a half-written file": func(dir string) {
			writeTestFile(t, filepath.Join(dir, ".a"), h.files[".a"][:20])
		},
		"with an empty file": func(dir string) { writeTestFile(t, filepath.Join(dir, ".a"), "") },
		"without a lock": func(dir string) {
			if err := os.Remove(filepath.Join(dir, ".git", "index.lock")); err != nil {
				t.Fatal(err)
			}
		},
		// What a completion that was killed leaves. Its file named config is not git's.
		"while it was completed": func(dir string) {
			writeTestFile(t, filepath.Join(dir, ".git", cutOffScratch, "files", "config"), h.files["config"])
			writeTestFile(t, filepath.Join(dir, "config"), h.files["config"])
		},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			dir := h.cutOff()
			arrange(dir)
			ok, failure, logs := h.start(dir)
			if !ok || strings.Count(logs, "WARN the clone at "+dir+" was cut off during its checkout and is now completed: ") != 1 ||
				strings.Contains(logs, "differ") {
				t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
			}
			h.isWhole(dir)
			h.isWhole(filepath.Join(dir, "parts", "sub"))
			if ok, _, logs := h.start(dir); !ok || strings.Contains(logs, "cut off") {
				t.Fatalf("the start after it: %v\n%s", ok, logs)
			}
		})
	}
}

func TestCompletingACloneKeepsWhatSomebodyDidInIt(t *testing.T) {
	h := newCutOffHost(t)
	dir := h.cutOff()
	outside := t.TempDir()
	runTestGit(t, dir, "update-ref", "--no-deref", "HEAD", "HEAD") // detached
	writeTestFile(t, filepath.Join(dir, ".a"), "mine\n")
	writeTestFile(t, filepath.Join(dir, "config"), h.files["config"]+"and mine\n")
	writeTestFile(t, filepath.Join(dir, "new"), "new\n")
	writeTestFile(t, filepath.Join(dir, "parts"), "a file where a directory belongs\n")
	if err := os.Symlink(outside, filepath.Join(dir, "dir")); err != nil {
		t.Fatal(err)
	}
	head := runTestGit(t, dir, "rev-parse", "HEAD")

	ok, failure, logs := h.start(dir)
	if !ok || !strings.Contains(logs, "4 that differ from the commit left as they are: .a, config, dir, parts") {
		t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
	}
	for file, want := range map[string]string{".a": "mine\n", "config": h.files["config"] + "and mine\n", "new": "new\n",
		"parts": "a file where a directory belongs\n", ".cut": "cut\n"} {
		if got, err := os.ReadFile(filepath.Join(dir, file)); string(got) != want {
			t.Errorf("%s: %q %v", file, got, err)
		}
	}
	if to, _ := os.Readlink(filepath.Join(dir, "dir")); to != outside {
		t.Errorf("the link is now %q", to)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written outside of the checkout: %v", entries)
	}
	if now := runTestGit(t, dir, "rev-parse", "HEAD"); now != head {
		t.Errorf("HEAD moved from %s to %s", head, now)
	}
}

func TestAWholeCheckoutIsTakenOverAsItIs(t *testing.T) {
	h := newCutOffHost(t)
	for name, work := range map[string]func(dir string){
		"untouched": func(string) {},
		"changed, staged and deleted": func(dir string) {
			writeTestFile(t, filepath.Join(dir, ".a"), "first\n") // the beginning of the committed text
			writeTestFile(t, filepath.Join(dir, "staged"), "staged\n")
			writeTestFile(t, filepath.Join(dir, "new"), "new\n")
			runTestGit(t, dir, "add", "staged")
			runTestGit(t, dir, "rm", "--quiet", "dir/one")
			if err := os.Remove(filepath.Join(dir, ".cut")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dir, "config")); err != nil {
				t.Fatal(err)
			}
		},
		"all files deleted": func(dir string) {
			for _, gone := range []string{".a", ".cut", ".gitattributes", ".gitmodules", "config", "dir", "link", "README.md"} {
				if err := os.RemoveAll(filepath.Join(dir, gone)); err != nil {
					t.Fatal(err)
				}
			}
		},
		"unpushed commit on a branch": func(dir string) {
			runTestGit(t, dir, "checkout", "--quiet", "-b", "mine")
			writeTestFile(t, filepath.Join(dir, ".a"), "mine\n")
			runTestGit(t, dir, "commit", "--quiet", "-am", "mine")
		},
		"detached": func(dir string) { runTestGit(t, dir, "checkout", "--quiet", "--detach", "HEAD~1") },
		"locked by somebody": func(dir string) {
			writeTestFile(t, filepath.Join(dir, ".git", "index.lock"), "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			dir := filepath.Join(t.TempDir(), "base")
			if ok, failure, logs := h.start(dir); !ok || strings.Contains(logs, "WARN") {
				t.Fatalf("%s\n%s", failure, logs)
			}
			work(dir)
			look := func() string {
				_, err := os.Lstat(filepath.Join(dir, ".git", "index.lock"))
				return runTestGit(t, dir, "status", "--porcelain=v2", "--branch") + runTestGit(t, dir, "ls-files", "--stage") + map[bool]string{true: "locked"}[err == nil]
			}
			before := look()
			ok, failure, logs := h.start(dir)
			if !ok || strings.Contains(logs, "cut off") {
				t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
			}
			if after := look(); after != before {
				t.Errorf("before:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

func TestACutOffCloneThatCannotBeCompletedIsRefused(t *testing.T) {
	h := newCutOffHost(t)
	dir := filepath.Join(t.TempDir(), "base")
	remote := filepath.Join(h.base, "proj-1", "repo-a")
	runTestGit(t, filepath.Dir(dir), "clone", "--quiet", "--no-checkout", PartialCloneFilter, "file://"+remote, dir)

	refused := func(why string) {
		t.Helper()
		ok, failure, logs := h.start(dir)
		if ok || !strings.HasPrefix(failure, UnusableCheckoutPrefix) || !strings.Contains(failure, why) {
			t.Fatalf("ok %v, %q\n%s", ok, failure, logs)
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git", "index")); err == nil {
			t.Fatal("it now passes for a whole one")
		}
	}
	runTestGit(t, dir, "config", "core.sshCommand", "false")
	refused("not completed, as its git config")
	runTestGit(t, dir, "config", "--unset", "core.sshCommand")

	if err := os.Rename(remote, remote+"-away"); err != nil {
		t.Fatal(err)
	}
	refused("could not be completed: fatal: ")
	if err := os.Rename(remote+"-away", remote); err != nil {
		t.Fatal(err)
	}
	h.killing(func() { refused("could not be completed: ") })
	if ok, failure, logs := h.start(dir); !ok {
		t.Fatalf("%s\n%s", failure, logs)
	}
	h.isWhole(dir)
}

func TestASubmoduleKilledDuringItsCheckoutIsCompleted(t *testing.T) {
	pauses := submoduleRetryPauses
	submoduleRetryPauses = nil
	t.Cleanup(func() { submoduleRetryPauses = pauses })
	h := newCutOffHost(t)
	dir := filepath.Join(t.TempDir(), "base")
	if ok, failure, _ := h.start(dir); !ok {
		t.Fatal(failure)
	}
	sub := filepath.Join(dir, "parts", "sub")
	runTestGit(t, dir, "submodule", "--quiet", "deinit", "--force", "parts/sub")
	if err := os.RemoveAll(filepath.Join(dir, ".git", "modules")); err != nil {
		t.Fatal(err)
	}
	h.killing(func() { h.start(dir) })
	h.isCutOff(sub)
	if _, _, logs := h.start(dir); strings.Contains(logs, "WARN") {
		t.Errorf("logs:\n%s", logs)
	}
	h.isWhole(sub)
}

func TestAnAgentsWorktreeThatWasCutOffIsCompleted(t *testing.T) {
	h := newCutOffHost(t)
	dir := filepath.Join(t.TempDir(), "base")
	if ok, failure, _ := h.start(dir); !ok {
		t.Fatal(failure)
	}
	logs := &bytes.Buffer{}
	worktrees := NewAgentWorktrees(dir, filepath.Join(filepath.Dir(dir), "agents"), "wrapper")
	worktrees.SetLogger(slog.New(slog.NewTextHandler(logs, nil)))
	wrapper := filepath.Join(worktrees.AgentsRoot(), "a1", "wrapper")
	sub := filepath.Join(wrapper, "parts", "sub")
	ensure := func() {
		t.Helper()
		if _, err := worktrees.Ensure("a1", "external/a1"); err != nil {
			t.Fatalf("%v\n%s", err, logs)
		}
	}
	h.killing(func() {
		if _, err := worktrees.Ensure("a1", "external/a1"); err == nil {
			t.Fatal("the worktree was not killed")
		}
	})
	h.isCutOff(wrapper)
	// The wrapper's is completed, and then its submodule's is killed.
	writeTestFile(t, filepath.Join(wrapper, "new"), "new\n")
	ensure()
	if got, _ := os.ReadFile(filepath.Join(wrapper, "new")); string(got) != "new\n" {
		t.Errorf("an agent's file is now %q", got)
	}
	_ = os.Remove(filepath.Join(wrapper, "new"))
	h.isWhole(wrapper)
	h.isWhole(sub)
	runTestGit(t, filepath.Join(dir, "parts", "sub"), "worktree", "remove", "--force", sub)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	h.killing(ensure)
	h.isCutOff(sub)
	logs.Reset()
	ensure()
	h.isWhole(sub)
	if strings.Count(logs.String(), "a worktree that was cut off is completed") != 1 {
		t.Errorf("logs:\n%s", logs)
	}
	// An agent's work in a whole one stays.
	writeTestFile(t, filepath.Join(wrapper, ".a"), "first\n")
	if err := os.Remove(filepath.Join(wrapper, "config")); err != nil {
		t.Fatal(err)
	}
	ensure()
	if status := runTestGit(t, wrapper, "status", "--porcelain"); status != " M .a\n D config\n" {
		t.Errorf("status %q", status)
	}
}
