package workspacemode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const ownProject = `{"project":{"id":"p-own","slug":"qits"}}`

// others is a platform of git repositories and a stand-in for the qits CLI: it answers the list
// of projects that the test wrote, and notes each checkout it is told to follow.
type others struct {
	t                   *testing.T
	o                   *OtherProjects
	git, list, followed string
	mu                  sync.Mutex
	said                []string
}

func newOthers(t *testing.T) *others {
	t.Helper()
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	tmp := t.TempDir()
	x := &others{t: t, git: filepath.Join(tmp, "git"), list: filepath.Join(tmp, "list"), followed: filepath.Join(tmp, "followed")}
	cli := filepath.Join(tmp, "qits")
	writeTestFile(t, cli, "#!/bin/sh\nif [ \"$1\" = projects ]; then exec cat "+x.list+"; fi\necho \"$@\" >> "+x.followed+"\nexec sleep 60\n")
	if err := os.Chmod(cli, 0o755); err != nil {
		t.Fatal(err)
	}
	x.o = NewOtherProjects(OtherProjectsConfig{Dir: filepath.Join(tmp, "projects"), OwnProjectID: "p-own",
		GitBaseURL: "file://" + x.git, Binary: cli, TermGrace: time.Second, Log: func(level, message string) {
			x.mu.Lock()
			defer x.mu.Unlock()
			x.said = append(x.said, level+" "+message)
		}})
	t.Cleanup(x.o.Stop)
	return x
}

func (x *others) projects(entries ...string) {
	x.t.Helper()
	writeTestFile(x.t, x.list, `{"entries":[`+strings.Join(append(entries, ownProject), ",")+`]}`)
}

func project(id, slug string) string { return fmt.Sprintf(`{"project":{"id":%q,"slug":%q}}`, id, slug) }

func (x *others) path(parts ...string) string {
	return filepath.Join(append([]string{x.o.cfg.Dir}, parts...)...)
}

func (x *others) heard(part string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return strings.Contains(strings.Join(x.said, "\n"), part)
}

func there(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// follows waits until the CLI was told times times to follow dir.
func (x *others) follows(dir string, times int) {
	x.t.Helper()
	var raw []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		raw, _ = os.ReadFile(x.followed)
		if strings.Count(string(raw), "checkout-daemon --path "+dir+"\n") == times {
			return
		}
	}
	x.t.Fatalf("%s is not followed %d times: %s", dir, times, raw)
}

func TestEveryOtherProjectIsCheckedOutAndFollowed(t *testing.T) {
	x := newOthers(t)
	initBareRepoWithCommit(t, filepath.Join(x.git, "p-1", "plain-plain"))
	initBareRepoWithCommit(t, filepath.Join(x.git, "p-2", "part"))
	wrapper := filepath.Join(x.git, "p-2", "whole-whole")
	initBareRepoWithCommit(t, wrapper)
	w := filepath.Join(t.TempDir(), "w")
	runTestGit(t, "", "clone", "--quiet", wrapper, w)
	runTestGit(t, w, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", "--name", "part",
		"file://"+filepath.Join(x.git, "p-2", "part"), "components/part/part")
	runTestGit(t, w, "commit", "--quiet", "-m", "part")
	runTestGit(t, w, "push", "--quiet", "origin", "main")
	// One without a wrapper stops none of the others.
	x.projects(project("p-0", "empty"), project("p-1", "plain"), project("p-2", "whole"), project("p-3", "../out"))
	x.o.pass()

	for _, path := range []string{x.path("plain", "README.md"), x.path("whole", "components", "part", "part", "README.md")} {
		if !there(path) {
			t.Errorf("%s is missing: %v", path, x.said)
		}
	}
	if there(x.path("qits")) || there(x.path("empty")) || there(x.path("..", "out")) || !x.heard("no checkout of project empty") {
		t.Fatalf("checked out too much: %v", x.said)
	}
	for _, slug := range []string{"plain", "whole"} {
		x.follows(x.path(slug), 1)
		if out := runTestGit(t, x.path(slug), "status", "--porcelain", "--ignore-submodules=none"); out != "" {
			t.Errorf("%s is not clean, so it would not follow the releases: %s", slug, out)
		}
	}
	// A second pass starts nothing twice, and one after its follower ended starts it again.
	x.o.pass()
	x.follows(x.path("plain"), 1)
	x.o.followers["plain"].Stop()
	x.o.pass()
	x.follows(x.path("plain"), 2)
}

func TestOnlyTheCheckoutsOfGoneProjectsAreRemoved(t *testing.T) {
	x := newOthers(t)
	for _, p := range []string{"p-1", "p-2", "p-9"} {
		initBareRepoWithCommit(t, filepath.Join(x.git, p, "one-one"))
		initBareRepoWithCommit(t, filepath.Join(x.git, p, "two-two"))
	}
	x.projects(project("p-1", "one"), project("p-2", "two"))
	x.o.pass()
	writeTestFile(t, x.path("mine", "notes"), "a person's")
	writeTestFile(t, x.path("three", "notes"), "in the way")
	writeTestFile(t, x.path(".new-four", "half"), "broke off")

	// What is no answer removes nothing.
	for _, answer := range []string{"", "nonsense", `{"entries":[]}`, `{"entries":[` + project("p-1", "one") + `]}`} {
		writeTestFile(t, x.list, answer)
		x.o.pass()
		if !there(x.path("one")) || !there(x.path("two")) || !there(x.path(".new-four")) {
			t.Fatalf("%q removed a checkout", answer)
		}
	}
	if err := os.Remove(x.list); err != nil {
		t.Fatal(err)
	}
	x.o.pass()
	if !there(x.path("one")) || !x.heard("stay as they are") {
		t.Fatal("a failed read removed a checkout")
	}

	// one is gone, and another project has the slug two now.
	x.projects(project("p-9", "two"), project("p-3", "three"))
	x.o.pass()
	if there(x.path("one")) || there(x.path(".new-four")) || madeFor(x.path("two")) != "p-9" {
		t.Fatalf("not removed: %v", x.said)
	}
	if !there(x.path("mine", "notes")) || !there(x.path("three", "notes")) || !x.heard("it is left alone") {
		t.Fatalf("a directory nobody here made was touched: %v", x.said)
	}
	if x.o.followers["one"] != nil {
		t.Fatal("a checkout that is gone is still followed")
	}
}

func TestAStoppedOnePutsNothingUp(t *testing.T) {
	x := newOthers(t)
	initBareRepoWithCommit(t, filepath.Join(x.git, "p-1", "one-one"))
	x.projects(project("p-1", "one"))
	x.o.Stop()
	x.o.Stop()
	x.o.pass()
	if there(x.path("one")) || len(x.o.followers) != 0 {
		t.Fatal("a checkout was made after the stop")
	}
}

func TestOnlyThePlatformsOwnProjectHasTheOthers(t *testing.T) {
	for repository, want := range map[string]bool{"qits-qits": true, "names-proof-names-proof": false, "": false} {
		cfg := LoadConfig(func(key string) string {
			return map[string]string{EnvCheckout: CheckoutRelease, EnvProjectID: "p-own", EnvRepoName: repository,
				EnvGitBaseURL: "file:///nowhere"}[key]
		})
		dir := t.TempDir()
		rt, err := NewRuntime(cfg, RuntimeOptions{WorkspaceDir: dir, CheckoutBinary: "/bin/false", OtherProjectsDir: filepath.Join(dir, "o")})
		if err != nil {
			t.Fatal(err)
		}
		rt.checkOutOtherProjects(nil)
		if got := rt.otherProjects != nil; got != want {
			t.Errorf("%q: %v", repository, got)
		}
		if rt.otherProjects != nil {
			rt.otherProjects.Stop()
		}
	}
}
