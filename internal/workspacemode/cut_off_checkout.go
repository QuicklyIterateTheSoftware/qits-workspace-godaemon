package workspacemode

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// git writes the index as the last step of a checkout, in a clone and in a new worktree alike. So a
// checkout that has a HEAD but no index was cut off, or never began (qits-5459). Nobody can have
// staged or committed anything in it, as the first git add writes an index. Files can have been
// edited all the same: a standing agent works in the base clone.

// cutOffScratch is the directory below the base clone's .git in which a cut-off checkout is made whole.
const cutOffScratch = "qits-cut-off"

func scratchOf(base string) string { return filepath.Join(base, ".git", cutOffScratch) }

// scratchFor is scratchOf for the clone with the git directory gitDir. A submodule uses that of its outermost
// repository, where the next start removes it.
func scratchFor(gitDir string) string {
	if root, _, below := strings.Cut(gitDir, "/.git/"); below {
		return scratchOf(root)
	}
	return filepath.Join(gitDir, cutOffScratch)
}

// completing guards the scratch: an agent can start while submodules are still being added.
var completing sync.Mutex

// gitDirOf is the git directory of the checkout at dir, "" when there is none.
func gitDirOf(dir string) string {
	git := namedGitDir(dir)
	if git == "" || !isThere(git, "HEAD") {
		return ""
	}
	return git
}

func isThere(parts ...string) bool {
	_, err := os.Lstat(filepath.Join(parts...))
	return err == nil
}

// namedGitDir is the directory that the .git of dir is or names, whatever is in it.
func namedGitDir(dir string) string {
	git := filepath.Join(dir, ".git")
	info, err := os.Stat(git)
	if err != nil {
		return ""
	}
	if !info.IsDir() {
		text, err := os.ReadFile(git)
		if err != nil {
			return ""
		}
		target, ok := strings.CutPrefix(strings.TrimSpace(string(text)), "gitdir: ")
		if !ok {
			return ""
		}
		if git = target; !filepath.IsAbs(git) {
			git = filepath.Join(dir, git)
		}
	}
	return git
}

// neverCheckedOut tells a checkout that has no index: it was cut off, or never began.
func neverCheckedOut(dir string) bool {
	gitDir := gitDirOf(dir)
	if gitDir == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(gitDir, "index"))
	return os.IsNotExist(err)
}

// removeStaleLocks removes the locks that a git killed in its clone or checkout leaves. Only for a checkout that
// was never finished, before anything else can run git in it.
func removeStaleLocks(gitDir string) error {
	for _, lock := range []string{"index.lock", "HEAD.lock", "config.lock"} {
		if err := os.Remove(filepath.Join(gitDir, lock)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// completeCheckout finishes the checkout at dir that neverCheckedOut found, and says what it did. It is of
// the HEAD commit, or of the commit to, which becomes HEAD then. fetch gets
// the file contents of a commit that a partial clone lacks; the checkout itself runs without the
// credential, as it can run programs that the config names.
//
// The commit is checked out into scratch, and only what is missing is moved to its place. A file that
// is there stays, unless it is the beginning of the committed one: that is how git leaves the file it was
// writing. It writes one after the other (checkout.workers is 1 unless somebody sets it), so two such files
// are somebody's work. The index comes last, so that a completion that is cut off is found again.
func completeCheckout(dir, scratch, to string, fetch func(commit string)) (string, error) {
	completing.Lock()
	defer completing.Unlock()
	gitDir := gitDirOf(dir)
	head := captureGit(HeadCommitArgv(dir))
	if gitDir == "" || head.exit != 0 {
		return "", fmt.Errorf("it has no HEAD commit")
	}
	if err := os.RemoveAll(scratch); err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	files, index := filepath.Join(scratch, "files"), filepath.Join(scratch, "index")
	if err := os.MkdirAll(files, 0o755); err != nil {
		return "", err
	}
	at := strings.TrimSpace(head.stdout)
	commit := cmp.Or(to, at)
	fetch(commit)
	git := func(tree string, args ...string) GitOut {
		return GitRun(tree, map[string]string{"GIT_INDEX_FILE": index}, DefaultGitExecTimeout,
			append([]string{"--git-dir=" + gitDir, "--work-tree=" + tree}, args...)...)
	}
	if out := git(files, "read-tree", "-m", "-u", commit); !out.OK() {
		return "", fmt.Errorf("%s", gitsWord(out.Message()))
	}
	var c completion
	if err := c.fill(files, dir, ""); err != nil {
		return "", err
	}
	if len(c.begun) == 1 {
		if err := os.Rename(filepath.Join(files, c.begun[0]), filepath.Join(dir, c.begun[0])); err != nil {
			return "", err
		}
	} else {
		c.kept, c.begun = append(c.kept, c.begun...), nil
	}
	// It fails when a file differs, which is the case for those that were kept.
	git(dir, "update-index", "-q", "--refresh")
	if err := removeStaleLocks(gitDir); err != nil {
		return "", err
	}
	// git worktree add locks a worktree until it is whole.
	locked := filepath.Join(gitDir, "locked")
	if why, err := os.ReadFile(locked); err == nil && strings.TrimSpace(string(why)) == "initializing" {
		_ = os.Remove(locked)
	}
	if commit != at {
		if out := Git(dir, "update-ref", "-m", "checkout: completed at "+commit, "--no-deref", "HEAD", commit, at); !out.OK() {
			return "", fmt.Errorf("%s", gitsWord(out.Message()))
		}
	}
	if err := os.Rename(index, filepath.Join(gitDir, "index")); err != nil {
		return "", err
	}
	return c.String(), nil
}

// completion is what was done to a cut-off checkout. begun are the files that hold only the beginning of
// the committed ones.
type completion struct {
	added       int
	begun, kept []string
}

func (c *completion) String() string {
	said := fmt.Sprintf("%d missing files added", c.added)
	if len(c.begun) > 0 {
		said += ", a half-written one written again: " + c.begun[0]
	}
	if n := len(c.kept); n > 0 {
		said += fmt.Sprintf(", %d that differ from the commit left as they are: %s", n, strings.Join(c.kept[:min(n, 5)], ", "))
	}
	return said
}

// fill moves what the directory to lacks there from the directory from.
func (c *completion) fill(from, to, rel string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		source, target, name := filepath.Join(from, e.Name()), filepath.Join(to, e.Name()), filepath.Join(rel, e.Name())
		there, err := os.Lstat(target)
		switch {
		case os.IsNotExist(err):
			added := 0
			if err := filepath.WalkDir(source, func(_ string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					added++
				}
				return err
			}); err != nil {
				return err
			}
			if err := os.Rename(source, target); err != nil {
				return err
			}
			c.added += added
		case err != nil:
			return err
		case e.IsDir() && there.IsDir():
			if err := c.fill(source, target, name); err != nil {
				return err
			}
		default:
			same, begun, err := compareFiles(source, target, e.Type(), there)
			if err != nil {
				return err
			}
			if begun {
				c.begun = append(c.begun, name)
			} else if !same {
				c.kept = append(c.kept, name)
			}
		}
	}
	return nil
}

// compareFiles tells whether the file at target is the committed one, or a regular file that holds only
// the beginning of it.
func compareFiles(committed, target string, kind fs.FileMode, there fs.FileInfo) (same, begun bool, err error) {
	if kind != there.Mode().Type() {
		return false, false, nil
	}
	if kind == fs.ModeSymlink {
		want, err := os.Readlink(committed)
		if err != nil {
			return false, false, err
		}
		got, err := os.Readlink(target)
		return got == want, false, err
	}
	if !kind.IsRegular() {
		return false, false, nil
	}
	want, err := os.Open(committed)
	if err != nil {
		return false, false, err
	}
	defer want.Close()
	got, err := os.Open(target)
	if err != nil {
		return false, false, err
	}
	defer got.Close()
	w, g := bufio.NewReaderSize(want, 64<<10), bufio.NewReaderSize(got, 64<<10)
	for {
		b, gotErr := g.ReadByte()
		if gotErr != nil && gotErr != io.EOF {
			return false, false, gotErr
		}
		a, wantErr := w.ReadByte()
		if wantErr != nil && wantErr != io.EOF {
			return false, false, wantErr
		}
		switch {
		case gotErr == io.EOF:
			return wantErr == io.EOF, wantErr == nil, nil
		case wantErr == io.EOF || a != b:
			return false, false, nil
		}
	}
}

// completeClone is completeCheckout for a clone, whose own origin has the file contents that it lacks.
func completeClone(dir, to string) (string, error) {
	clone := NewAgentWorktrees(dir, "", filepath.Base(dir))
	return completeCheckout(dir, scratchFor(gitDirOf(dir)), to, func(commit string) {
		clone.fetchMissing(Repo{Name: filepath.Base(dir), OriginURL: repoOriginURL(dir)}, commit)
	})
}

// completeSubmodule completes the submodule at path of repo if it was cut off during its checkout. One in
// which no checkout was ever finished still has HEAD where the clone put it, and its files are of the commit
// that repo records. Any other is completed at its own HEAD.
func completeSubmodule(repo, path string, emit func(Message)) error {
	dir := filepath.Join(repo, path)
	if !neverCheckedOut(dir) {
		return nil
	}
	to := ""
	if link := gitlinks(repo)[path]; link != "" && neverMoved(gitDirOf(dir)) && Git(dir, "cat-file", "-e", link+"^{commit}").OK() {
		to = link
	}
	did, err := completeClone(dir, to)
	if err != nil {
		return fmt.Errorf("it was cut off during its checkout, and it could not be completed: %s", RedactURLUserInfo(err.Error()))
	}
	// No warning: those count the submodules that could not be made.
	emit(DaemonLog{Level: S("INFO"), Message: S("the submodule at " + dir + " was cut off during its checkout and is now completed: " + did)})
	return nil
}

// neverMoved tells that HEAD of the clone with the git directory gitDir is where git clone put it: nobody committed in it, and no
// checkout of another commit was finished.
func neverMoved(gitDir string) bool {
	log, err := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD"))
	return err == nil && bytes.Count(log, []byte("\n")) == 1 && bytes.Contains(log, []byte("\tclone: from "))
}

// onlyGit tells whether dir has nothing but a .git file, which hasGit tells, or is not there.
func onlyGit(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return os.IsNotExist(err)
	}
	return len(entries) == 0 || len(entries) == 1 && entries[0].Name() == ".git" && entries[0].Type().IsRegular()
}

// dropHalfClones removes the clones of submodules that were killed while they were downloaded, at every
// depth, so that they are cloned anew. git takes one for a clone and fails on it at every start.
func dropHalfClones(repo string, depth int, emit func(Message)) {
	gitDir := gitDirOf(repo)
	if gitDir == "" || depth >= MaxSubmoduleDepth {
		return
	}
	for _, sub := range declaredSubmodules(repo) {
		if !IsConfinedSubmodulePath(sub.Path) || !IsConfinedSubmodulePath(sub.Name) {
			continue
		}
		dir, its := filepath.Join(repo, sub.Path), filepath.Join(gitDir, "modules", sub.Name)
		if !isHalfClone(dir, its) {
			dropHalfClones(dir, depth+1, emit)
			continue
		}
		said := DaemonLog{Level: S("INFO"), Message: S("the submodule at " + dir + " was cut off while it was downloaded; nothing is in it, so it is cloned again")}
		if err := removeBoth(filepath.Join(dir, ".git"), its); err != nil {
			said = DaemonLog{Level: S("WARN"), Message: S("the submodule at " + dir + " was cut off while it was downloaded, and it could not be removed: " + err.Error())}
		}
		emit(said)
	}
}

// removeBoth removes a .git file and then the git directory it names: without the file the directory is
// still found.
func removeBoth(file, gitDir string) error {
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(gitDir)
}

// isHalfClone tells that nothing can be lost in the submodule at dir with the git directory gitDir: the
// clone never got a commit to check out, and nobody put a file, an object or a ref into it.
func isHalfClone(dir, gitDir string) bool {
	if isThere(gitDir, "index") || !onlyGit(dir) || hasGit(dir) && namedGitDir(dir) != gitDir {
		return false
	}
	info, err := os.Lstat(gitDir)
	if err != nil {
		return os.IsNotExist(err) && hasGit(dir)
	}
	// git writes the log before the branch and HEAD.
	if isThere(gitDir, "worktrees") || isThere(gitDir, "modules") || isThere(gitDir, "logs", "HEAD") && !neverMoved(gitDir) {
		return false
	}
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if !info.IsDir() || err != nil && !os.IsNotExist(err) || len(head) > 0 && !bytes.HasPrefix(head, []byte("ref: ")) {
		return false
	}
	// A clone gets its objects in a pack; git add and git commit write single ones.
	objects, err := os.ReadDir(filepath.Join(gitDir, "objects"))
	if err != nil && !os.IsNotExist(err) {
		return false
	}
	for _, e := range objects {
		if e.Name() != "pack" && e.Name() != "info" {
			return false
		}
	}
	// It writes the refs of its origin packed, and then the one of its branch, which HEAD names.
	packed, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
	if err != nil && !os.IsNotExist(err) {
		return false
	}
	for line := range strings.Lines(string(packed)) {
		_, ref, _ := strings.Cut(strings.TrimSpace(line), " ")
		if line[0] != '#' && line[0] != '^' && !strings.HasPrefix(ref, "refs/remotes/") && !strings.HasPrefix(ref, "refs/tags/") {
			return false
		}
	}
	err = filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, d fs.DirEntry, err error) error {
		// No ref can be named x.lock: that is one git was writing.
		if err == nil && !d.IsDir() && !strings.HasSuffix(path, ".lock") && !strings.HasPrefix(path, filepath.Join(gitDir, "refs", "remotes")+"/") {
			return fs.ErrExist
		}
		return err
	})
	return err == nil || os.IsNotExist(err)
}

// dropScaffold removes what a git worktree add for target leaves when it is killed before the worktree has
// a commit: git fails on it for ever. Only when nothing else is in it. It tells whether it did.
func dropScaffold(repository, target string) (bool, error) {
	noCommit := func(gitDir string) bool {
		head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
		return (err == nil || os.IsNotExist(err)) && strings.Trim(string(head), "0\n") == ""
	}
	if gitDir := gitDirOf(target); gitDir != "" && !noCommit(gitDir) || !onlyGit(target) {
		return false, nil
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return false, nil // git made nothing there
	}
	git := filepath.Join(parent, filepath.Base(target), ".git")
	worktrees := filepath.Join(gitDirOf(repository), "worktrees")
	entries, _ := os.ReadDir(worktrees)
	for _, e := range entries {
		gitDir := filepath.Join(worktrees, e.Name())
		says := func(file, want string) bool {
			text, err := os.ReadFile(filepath.Join(gitDir, file))
			return err == nil && strings.TrimSpace(string(text)) == want
		}
		log, err := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD")) // git writes its first line before HEAD
		unmoved := bytes.Count(log, []byte("\n")) <= 1 && (err == nil || os.IsNotExist(err))
		if says("gitdir", git) && says("locked", "initializing") && noCommit(gitDir) && !isThere(gitDir, "index") && unmoved {
			return true, removeBoth(git, gitDir)
		}
	}
	return false, nil
}
