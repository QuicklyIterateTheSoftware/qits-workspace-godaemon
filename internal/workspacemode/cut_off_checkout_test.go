package workspacemode

import (
	"bytes"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
				strings.Contains(logs, "differ") || strings.Contains(name, "file") != strings.Contains(logs, "a half-written one written again: .a") {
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
	// git leaves one half-written file, so two are somebody's.
	if err := os.Remove(filepath.Join(dir, ".git", "index")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, ".a"), "first\n")
	writeTestFile(t, filepath.Join(dir, ".cut"), "")
	if ok, failure, logs := h.start(dir); !ok || !strings.Contains(logs, "5 that differ from the commit left as they are: config, dir, parts, .a, .cut") || strings.Contains(logs, "written again") {
		t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
	}
	for file, want := range map[string]string{".a": "first\n", ".cut": ""} {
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

func remove(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
}

func noPauses(t *testing.T) {
	pauses, age := submoduleRetryPauses, staleLockAge
	submoduleRetryPauses, staleLockAge = nil, 0
	t.Cleanup(func() { submoduleRetryPauses, staleLockAge = pauses, age })
}

// contents are all files below dir, with their text.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			var text []byte
			text, err = os.ReadFile(path)
			out[path] = string(text)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// A submodule without an index is treated as the same one with an index is: nothing in it is lost.
func TestWorkInASubmoduleWithoutAnIndexStays(t *testing.T) {
	h := newCutOffHost(t)
	noPauses(t)
	for _, update := range []string{"checkout", "merge"} {
		for name, work := range map[string]func(sub string){
			"edits": func(sub string) { writeTestFile(t, filepath.Join(sub, ".a"), "MY WORK\n") },
			"a commit and edits": func(sub string) {
				writeTestFile(t, filepath.Join(sub, ".a"), "MY COMMIT\n")
				runTestGit(t, sub, "commit", "--quiet", "-am", "mine")
				writeTestFile(t, filepath.Join(sub, "dir", "one"), "MY WORK\n")
				writeTestFile(t, filepath.Join(sub, "new"), "new\n")
			},
			"a commit on a branch, and edits that are in the way": func(sub string) {
				runTestGit(t, sub, "checkout", "--quiet", "-b", "mine")
				writeTestFile(t, filepath.Join(sub, ".a"), "MY COMMIT\n")
				runTestGit(t, sub, "commit", "--quiet", "-am", "mine")
				writeTestFile(t, filepath.Join(sub, ".a"), "MY WORK\n")
			},
		} {
			t.Run(update+" "+name, func(t *testing.T) {
				h.t = t
				var seen []string
				for _, cut := range []bool{false, true} {
					dir := filepath.Join(t.TempDir(), "base")
					if ok, failure, _ := h.start(dir); !ok {
						t.Fatal(failure)
					}
					runTestGit(t, dir, "config", "submodule.parts/sub.update", update)
					sub := filepath.Join(dir, "parts", "sub")
					work(sub)
					if cut {
						gitDir := filepath.Join(dir, ".git", "modules", "parts", "sub")
						remove(t, filepath.Join(gitDir, "index"))
						for _, lock := range []string{"index.lock", "HEAD.lock", "config.lock"} {
							writeTestFile(t, filepath.Join(gitDir, lock), "")
						}
					}
					ok, failure, logs := h.start(dir)
					if !ok || strings.Contains(logs, "INFO the submodule at "+sub+" was cut off") != cut {
						t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
					}
					files := ""
					for _, file := range []string{".a", "dir/one", "new", "config"} {
						text, _ := os.ReadFile(filepath.Join(sub, file))
						files += file + ": " + string(text)
					}
					if !strings.Contains(files, "MY WORK") {
						t.Errorf("the edit is gone: %s", files)
					}
					// By date, commits of the same second can come in any order.
					seen = append(seen, files+runTestGit(t, sub, "status", "--porcelain=v1", "--branch")+
						runTestGit(t, sub, "log", "--topo-order", "--format=%s %T", "--all", "HEAD"))
				}
				if seen[0] != seen[1] {
					t.Errorf("with an index:\n%s\nwithout:\n%s", seen[0], seen[1])
				}
			})
		}
	}
}

// The first checkout of a submodule is of the commit that the wrapper names, while HEAD is still at the
// newest one. What somebody then did among its files stays.
func TestASubmoduleKilledInItsFirstCheckoutIsCompletedAtTheNamedCommit(t *testing.T) {
	h := newCutOffHost(t)
	noPauses(t)
	seed := filepath.Join(filepath.Dir(h.base), "seed-sub")
	named := runTestGit(t, seed, "rev-parse", "HEAD")
	writeTestFile(t, filepath.Join(seed, ".a"), "later\n")
	runTestGit(t, seed, "commit", "--quiet", "-am", "later")
	runTestGit(t, seed, "push", "--quiet", "origin", "main")
	for _, edited := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "base")
		runTestGit(t, filepath.Dir(h.base), "clone", "--quiet", h.env.GitBaseURL+"/proj-1/repo-a", dir)
		runTestGit(t, dir, "config", "submodule.parts/sub.update", "merge")
		h.killing(func() { h.start(dir) })
		sub := filepath.Join(dir, "parts", "sub")
		h.isCutOff(sub)
		if edited {
			writeTestFile(t, filepath.Join(sub, "config"), "MY WORK\n")
		}
		ok, failure, logs := h.start(dir)
		if !ok || strings.Contains(logs, "WARN") || strings.Contains(logs, "left as they are: config") != edited {
			t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
		}
		if at := runTestGit(t, sub, "rev-parse", "HEAD"); at != named {
			t.Errorf("it is at %s, want %s", at, named)
		}
		if !edited {
			h.isWhole(sub)
		} else if status := runTestGit(t, sub, "status", "--porcelain"); status != " M config\n" {
			t.Errorf("status %q", status)
		}
	}
}

func TestASubmoduleKilledDuringItsDownloadIsClonedAgain(t *testing.T) {
	h := newCutOffHost(t)
	noPauses(t)
	// What git clone leaves at the moments before it has written its branch.
	half := func(sub, gitDir string) {
		for path := range contents(t, sub) {
			if path != filepath.Join(sub, ".git") {
				remove(t, path)
			}
		}
		remove(t, filepath.Join(sub, "dir"), filepath.Join(sub, "link"), filepath.Join(gitDir, "index"), filepath.Join(gitDir, "logs"), filepath.Join(gitDir, "refs", "heads", "main"))
		writeTestFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
	}
	noHead := func(sub, gitDir string) { remove(t, filepath.Join(gitDir, "HEAD")) }
	for name, c := range map[string]struct {
		change func(sub, gitDir string)
		kept   bool
	}{
		"no commit": {change: func(string, string) {}},
		"no HEAD":   {change: noHead},
		"a branch that git was writing": {change: func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "refs", "heads", "main.lock"), "")
			writeTestFile(t, filepath.Join(gitDir, "HEAD.lock"), "")
			writeTestFile(t, filepath.Join(gitDir, "logs", "HEAD"), strings.Repeat("0", 40)+" "+strings.Repeat("1", 40)+" t <t@t> 1 +0000\tclone: from x\n")
		}},
		"a log that git was writing": {change: func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "refs", "heads", "main.lock"), "")
			writeTestFile(t, filepath.Join(gitDir, "logs", "HEAD"), "")
		}},
		"a HEAD that moved": {func(sub, gitDir string) {
			line := strings.Repeat("1", 40) + " " + strings.Repeat("1", 40) + " t <t@t> 1 +0000\tcommit: x\n"
			writeTestFile(t, filepath.Join(gitDir, "logs", "HEAD"), line)
			noHead(sub, gitDir)
		}, true},
		"no .git file": {change: func(sub, _ string) { remove(t, filepath.Join(sub, ".git")) }},
		"no directory": {change: func(_, gitDir string) { remove(t, gitDir) }},
		"a file": {func(sub, gitDir string) {
			noHead(sub, gitDir)
			writeTestFile(t, filepath.Join(sub, "new"), "MY WORK\n")
		}, true},
		"an added object": {func(sub, gitDir string) { runTestGit(t, sub, "hash-object", "-w", ".git"); noHead(sub, gitDir) }, true},
		"a branch": {func(sub, gitDir string) {
			runTestGit(t, sub, "update-ref", "refs/heads/mine", "refs/remotes/origin/main")
			noHead(sub, gitDir)
		}, true},
		"a packed branch": {func(sub, gitDir string) {
			runTestGit(t, sub, "update-ref", "refs/heads/mine", "refs/remotes/origin/main")
			runTestGit(t, sub, "pack-refs", "--all")
			noHead(sub, gitDir)
		}, true},
		"a link and a pack that git was writing": {change: func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "objects", "pack", "tmp_pack_x1Y2z3"), "PACK")
			if err := os.Symlink("testing", filepath.Join(gitDir, "tx1Y2z3")); err != nil {
				t.Fatal(err)
			}
		}},
		"a commit that a packed tag holds": {func(sub, gitDir string) {
			runTestGit(t, sub, "tag", "mine", ownCommit(t, sub))
			runTestGit(t, sub, "pack-refs", "--all")
			runTestGit(t, sub, "repack", "-adqn")
			noHead(sub, gitDir)
		}, true},
		"a commit below refs/remotes": {func(sub, gitDir string) {
			runTestGit(t, sub, "update-ref", "refs/remotes/origin/mine", ownCommit(t, sub))
			runTestGit(t, sub, "pack-refs", "--all")
			runTestGit(t, sub, "repack", "-adqn")
			noHead(sub, gitDir)
		}, true},
		"a commit that no ref holds": {func(sub, gitDir string) {
			runTestGit(t, sub, "update-ref", "refs/heads/mine", ownCommit(t, sub))
			runTestGit(t, sub, "repack", "-adqn")
			runTestGit(t, sub, "update-ref", "-d", "refs/heads/mine")
			noHead(sub, gitDir)
		}, true},
		"a setting": {func(sub, gitDir string) { runTestGit(t, sub, "config", "user.name", "me"); noHead(sub, gitDir) }, true},
		"a hook": {func(sub, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "hooks", "pre-push"), "")
			noHead(sub, gitDir)
		}, true},
		"a detached HEAD": {func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "HEAD"), strings.Repeat("1", 40)+"\n")
		}, true},
		"an index":     {func(sub, gitDir string) { runTestGit(t, sub, "read-tree", "origin/main"); noHead(sub, gitDir) }, true},
		"another .git": {func(sub, _ string) { writeTestFile(t, filepath.Join(sub, ".git"), "gitdir: /nowhere\n") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			dir := filepath.Join(t.TempDir(), "base")
			if ok, failure, _ := h.start(dir); !ok {
				t.Fatal(failure)
			}
			sub, gitDir := filepath.Join(dir, "parts", "sub"), filepath.Join(dir, ".git", "modules", "parts", "sub")
			half(sub, gitDir)
			c.change(sub, gitDir)
			var before [2]map[string]string
			if c.kept {
				before = [2]map[string]string{contents(t, sub), contents(t, gitDir)}
			}
			ok, failure, logs := h.start(dir)
			if !ok || strings.Contains(logs, "WARN") != c.kept || strings.Contains(logs, "cloned again") == c.kept {
				t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
			}
			if !c.kept {
				h.isWhole(sub)
				return
			}
			after := [2]map[string]string{contents(t, sub), contents(t, gitDir)}
			for i := range before {
				for path, text := range before[i] {
					if filepath.Base(path) != "config" && after[i][path] != text {
						t.Errorf("%s was %q and is %q", path, text, after[i][path])
					}
				}
			}
		})
	}
}

// ownCommit makes a commit in sub that its origin does not have, and leaves no single object.
func ownCommit(t *testing.T, sub string) string {
	return strings.TrimSpace(runTestGit(t, sub, "commit-tree", "-m", "mine", "refs/remotes/origin/main^{tree}"))
}

// The git directory of a submodule named "parts" is where that of "parts/sub" is, too.
func TestTheRepositoryOfASubmoduleWithALongerNameIsNoHalfClone(t *testing.T) {
	h := newCutOffHost(t)
	noPauses(t)
	dir := filepath.Join(t.TempDir(), "base")
	if ok, failure, _ := h.start(dir); !ok {
		t.Fatal(failure)
	}
	sub := filepath.Join(dir, "parts", "sub")
	runTestGit(t, sub, "checkout", "--quiet", "-b", "mine")
	writeTestFile(t, filepath.Join(sub, ".a"), "MY WORK\n")
	runTestGit(t, sub, "commit", "--quiet", "-am", "mine")
	head := runTestGit(t, sub, "rev-parse", "HEAD")
	for key, value := range map[string]string{"path": "other", "url": "../gone"} {
		runTestGit(t, dir, "config", "--file", ".gitmodules", "submodule.parts."+key, value)
	}
	if ok, failure, logs := h.start(dir); !ok || strings.Contains(logs, "cloned again") {
		t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
	}
	if now := runTestGit(t, sub, "rev-parse", "refs/heads/mine"); now != head {
		t.Errorf("the commit was %s and is %s", head, now)
	}
}

func TestAStaleConfigLockOfTheRootCloneIsRemoved(t *testing.T) {
	h := newCutOffHost(t)
	noPauses(t)
	dir := filepath.Join(t.TempDir(), "base")
	if ok, failure, _ := h.start(dir); !ok {
		t.Fatal(failure)
	}
	lock := filepath.Join(dir, ".git", "config.lock")
	writeTestFile(t, lock, "")
	if ok, failure, logs := h.start(dir); !ok || isThere(lock) || strings.Count(logs, "WARN the lock "+lock) != 1 {
		t.Fatalf("ok %v, %s\n%s", ok, failure, logs)
	}

	// One that changes while it is watched is in use.
	staleLockAge = 500 * time.Millisecond
	writeTestFile(t, lock, "")
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile(lock, []byte("[core]\n"), 0o644)
	}()
	said := ""
	removeStaleConfigLock(filepath.Dir(lock), func(m Message) { said += V(m.(DaemonLog).Message) })
	if !isThere(lock) || !strings.Contains(said, "stays, as a git seems to run there") {
		t.Errorf("the lock is there: %v, %s", isThere(lock), said)
	}
}

func TestACheckoutWithABrokenIndexIsRefused(t *testing.T) {
	h := newCutOffHost(t)
	dir := filepath.Join(t.TempDir(), "base")
	if ok, failure, _ := h.start(dir); !ok {
		t.Fatal(failure)
	}
	writeTestFile(t, filepath.Join(dir, ".git", "index"), "")
	if ok, _, logs := h.start(dir); ok {
		t.Fatalf("it was taken over:\n%s", logs)
	}
}

func TestAWorktreeThatWasCutOffBeforeItHadACommitIsMadeAgain(t *testing.T) {
	h := newCutOffHost(t)
	dir := filepath.Join(t.TempDir(), "base")
	if ok, failure, _ := h.start(dir); !ok {
		t.Fatal(failure)
	}
	for name, c := range map[string]struct {
		change func(target, gitDir string)
		kept   bool
	}{
		"no commit": {change: func(string, string) {}},
		"no HEAD":   {change: func(_, gitDir string) { remove(t, filepath.Join(gitDir, "HEAD")) }},
		"no .git":   {change: func(target, _ string) { remove(t, filepath.Join(target, ".git")) }},
		"a HEAD that git was writing": {change: func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "HEAD.lock"), "")
			writeTestFile(t, filepath.Join(gitDir, "logs", "HEAD"), strings.Repeat("0", 40)+" "+strings.Repeat("1", 40)+" t <t@t> 1 +0000\n")
		}},
		"a HEAD that moved": {func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "logs", "HEAD"), "one\ntwo\n")
		}, true},
		"a file": {func(target, _ string) { writeTestFile(t, filepath.Join(target, "new"), "MY WORK\n") }, true},
		"somebody's lock": {func(_, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "locked"), "mine")
		}, true},
		"an index": {func(target, gitDir string) {
			writeTestFile(t, filepath.Join(gitDir, "index"), "")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			agents := t.TempDir()
			worktrees := NewAgentWorktrees(dir, agents, "wrapper")
			logs := &bytes.Buffer{}
			worktrees.SetLogger(slog.New(slog.NewTextHandler(logs, nil)))
			wrapper := filepath.Join(agents, "a1", "wrapper")
			sub := filepath.Join(wrapper, "parts", "sub")
			t.Cleanup(func() {
				_ = os.RemoveAll(filepath.Join(dir, ".git", "worktrees"))
				_ = os.RemoveAll(filepath.Join(dir, ".git", "modules", "parts", "sub", "worktrees"))
				runTestGit(t, dir, "update-ref", "-d", "refs/heads/external/a1")
			})
			// What git worktree add leaves when it is killed before it has written HEAD.
			scaffold := func(repository, target string) {
				runTestGit(t, repository, "worktree", "add", "--quiet", "--detach", "--no-checkout", "--lock", "--reason", "initializing", target)
				gitDir := strings.TrimSpace(runTestGit(t, target, "rev-parse", "--absolute-git-dir"))
				writeTestFile(t, filepath.Join(gitDir, "HEAD"), strings.Repeat("0", 40)+"\n")
				remove(t, filepath.Join(gitDir, "logs"))
				if _, err := os.Lstat(filepath.Join(gitDir, "index")); err == nil {
					remove(t, filepath.Join(gitDir, "index"))
				}
				c.change(target, gitDir)
			}
			ensure := func(target string) error {
				before := map[string]string{}
				if _, err := os.Lstat(target); err == nil {
					before = contents(t, target)
				}
				_, err := worktrees.Ensure("a1", "external/a1")
				if again := strings.Contains(logs.String(), "is made again"); again == c.kept {
					t.Fatalf("made again: %v, %v\n%s", again, err, logs)
				}
				if c.kept {
					for path, text := range before {
						if got, _ := os.ReadFile(path); string(got) != text {
							t.Errorf("%s is now %q", path, got)
						}
					}
				}
				logs.Reset()
				return err
			}
			scaffold(dir, wrapper)
			if err := ensure(wrapper); !c.kept {
				if err != nil {
					t.Fatal(err)
				}
				h.isWhole(wrapper)
				h.isWhole(sub)
				runTestGit(t, filepath.Join(dir, "parts", "sub"), "worktree", "remove", "--force", sub)
			} else {
				remove(t, wrapper, filepath.Join(dir, ".git", "worktrees"))
				runTestGit(t, dir, "worktree", "add", "--quiet", "-b", "external/a1", wrapper)
			}
			scaffold(filepath.Join(dir, "parts", "sub"), sub)
			if err := ensure(sub); err != nil {
				t.Fatal(err)
			}
			if !c.kept {
				h.isWhole(sub)
			}
		})
	}
}
