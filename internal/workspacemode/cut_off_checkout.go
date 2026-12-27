package workspacemode

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// git writes the index as the last step of a checkout, in a clone and in a new worktree alike. So a
// checkout that has a HEAD but no index was cut off, or never began (qits-5459). Nobody can have
// staged or committed anything in it, as the first git add writes an index. Files can have been
// edited all the same: a standing agent works in the base clone.

// cutOffScratch is the directory below the base clone's .git in which a cut-off checkout is made whole.
const cutOffScratch = "qits-cut-off"

func scratchOf(base string) string { return filepath.Join(base, ".git", cutOffScratch) }

// gitDirOf is the git directory of the checkout at dir, "" when there is none.
func gitDirOf(dir string) string {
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
	if _, err := os.Lstat(filepath.Join(git, "HEAD")); err != nil {
		return ""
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

// removeStaleLock removes the lock that a git killed in its checkout leaves. Only for a checkout that
// was never finished, before anything else can run git in it.
func removeStaleLock(gitDir string) error {
	if err := os.Remove(filepath.Join(gitDir, "index.lock")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// completeCheckout finishes the checkout at dir that neverCheckedOut found, and says what it did. fetch gets
// the file contents of a commit that a partial clone lacks; the checkout itself runs without the
// credential, as it can run programs that the config names.
//
// The commit is checked out into scratch, and only what is missing is moved to its place. A file that
// is there stays, unless it is the beginning of the committed one: that is how git leaves the file it was
// writing. The index comes last, so that a completion that is cut off is found again.
func completeCheckout(dir, scratch string, fetch func(commit string)) (string, error) {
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
	commit := strings.TrimSpace(head.stdout)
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
	// It fails when a file differs, which is the case for those that were kept.
	git(dir, "update-index", "-q", "--refresh")
	if err := removeStaleLock(gitDir); err != nil {
		return "", err
	}
	// git worktree add locks a worktree until it is whole.
	locked := filepath.Join(gitDir, "locked")
	if why, err := os.ReadFile(locked); err == nil && strings.TrimSpace(string(why)) == "initializing" {
		_ = os.Remove(locked)
	}
	if err := os.Rename(index, filepath.Join(gitDir, "index")); err != nil {
		return "", err
	}
	return c.String(), nil
}

// completion counts what was done to a cut-off checkout.
type completion struct {
	added, rewritten int
	kept             []string
}

func (c *completion) String() string {
	said := fmt.Sprintf("%d missing files added, %d half-written ones written again", c.added, c.rewritten)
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
				if err := os.Rename(source, target); err != nil {
					return err
				}
				c.rewritten++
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
