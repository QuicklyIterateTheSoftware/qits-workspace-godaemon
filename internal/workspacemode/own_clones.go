package workspacemode

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// A clone of the agent's own has its git directory in that of the agent's worktree, or in the worktree itself, so
// all that is in it goes when the agent is removed (qits-5468). A worktree of the base clone leaves its branches,
// tags and stashes there.

const (
	// askOrigins bounds what one check asks the origins of such clones for. Its caller waits 30 s.
	askOrigins = 15 * time.Second
	// lookForClones bounds the search for clones in ignored directories: 100 000 files in 11 000 directories take
	// about 0.1 s.
	lookForClones = 3 * time.Second
	maxLookedInto = 50000
)

// ownClone tells that the git directory gitDir is a clone, and not that of a worktree of another one.
func ownClone(gitDir string) bool { return gitDir != "" && !isThere(gitDir, "commondir") }

// inClone runs git in the git directory of a clone whose checkout can be gone.
func inClone(gitDir string, args ...string) GitOut {
	return Git(gitDir, append([]string{"--git-dir=.", "--work-tree=."}, args...)...)
}

// unheld lists the commits of a clone that no remote-tracking ref has and that its origin does not name either, by the
// ref that has them; a detached HEAD has no branch. A tag that was fetched looks like one that was made here, so
// the origin is asked for its tags, until the time until. asked tells whether it answered, or was not needed.
func (w *AgentWorktrees) unheld(name, gitDir string, until time.Time) (left []Leftover, asked bool, err error) {
	commits := map[string]bool{}
	list := func(held ...string) error {
		listed := inClone(gitDir, append([]string{"log", "--all", "--no-show-signature", "--format=%H%x09%S",
			"--not", "--remotes", "--glob=refs/origin-tags/*"}, held...)...)
		if !listed.OK() {
			return errors.New(gitsWord(listed.Stderr))
		}
		left = nil
		for line := range strings.Lines(listed.Stdout) {
			commit, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
			commits[commit] = true
			var branch *string
			if ref != "HEAD" {
				branch = S(strings.NewReplacer("refs/heads/", "", "refs/tags/", "tag ", "refs/stash", "stash").Replace(ref))
			}
			i := slices.IndexFunc(left, func(l Leftover) bool { return V(l.Branch) == V(branch) })
			if i < 0 {
				i, left = len(left), append(left, Leftover{Repository: name, Branch: branch, Commits: 0})
			}
			left[i].Commits++
		}
		return nil
	}
	if err := list(); err != nil || len(left) == 0 {
		return nil, true, err
	}
	// The guard finds nothing in a config that git cannot list.
	if !Git(gitDir, "config", "--local", "--list").OK() {
		return left, false, nil
	}
	if tampered := GitConfigViolations(gitDir, ""); len(tampered) > 0 {
		w.logger.Warn("not asking the origin of an agent's clone: config tampered", "repository", name, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
		return left, false, nil
	}
	said := GitNetworkTimeout(gitDir, WorkspaceCredential(), timeLeft(until), "ls-remote", "--heads", "--tags", "origin")
	var held []string
	for line := range strings.Lines(said.Stdout) {
		if commit, _, _ := strings.Cut(line, "\t"); commits[commit] {
			held = append(held, commit)
		}
	}
	if len(held) > 0 {
		err = list(held...)
	}
	return left, said.OK(), err
}

// nothingIn tells that nobody can lose anything in the checkout at dir, which git cannot use: it is a clone of the
// agent's own that a killed git left. Nothing was ever checked out in it, and each object in it is held by its origin.
func (w *AgentWorktrees) nothingIn(dir string, until time.Time) bool {
	gitDir := namedGitDir(dir)
	if gitDir == "" || isHalfClone(dir, gitDir) {
		return gitDir != ""
	}
	if !ownClone(gitDir) || isThere(gitDir, "index") || !onlyGit(dir) {
		return false
	}
	left, _, err := w.unheld("", gitDir, until)
	loose := inClone(gitDir, "fsck", "--connectivity-only", "--no-reflogs", "--unreachable", "--no-progress")
	return err == nil && len(left) == 0 && loose.OK() && loose.Line() == ""
}

// recordedIn tells that commit is the one that the repository above the submodule at dir records for it: nobody
// has to deliver it.
func recordedIn(dir, commit string) bool {
	return Git(filepath.Dir(dir), "rev-parse", "--verify", "--quiet", "HEAD:./"+filepath.Base(dir)).Line() == commit
}

// clonesBelow lists the clones of submodules in the git directory gitDir, also those whose checkout is gone.
func clonesBelow(gitDir string) []string {
	if gitDir == "" {
		return nil
	}
	var found []string
	_ = filepath.WalkDir(filepath.Join(gitDir, "modules"), func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil || !d.IsDir():
			return nil
		case slices.Contains(found, filepath.Dir(path)) && slices.Contains([]string{"objects", "refs", "logs", "hooks", "info", "worktrees"}, d.Name()):
			return fs.SkipDir
		case isThere(path, "HEAD") || isThere(path, "objects"):
			found = append(found, path)
		}
		return nil
	})
	return found
}

// checkoutsBelow looks for checkouts in dirs and below, the upper directories first. all is false when it did not
// look everywhere.
func checkoutsBelow(dirs []string, limit int, until time.Time) (found []string, all bool) {
	all = true
	for ; len(dirs) > 0; limit-- {
		if limit == 0 || time.Now().After(until) {
			return found, false
		}
		dir := dirs[0]
		dirs = dirs[1:]
		entries, err := os.ReadDir(dir)
		all = all && (err == nil || os.IsNotExist(err))
		for _, e := range entries {
			if e.Name() == ".git" {
				found = append(found, dir)
			} else if e.IsDir() {
				dirs = append(dirs, filepath.Join(dir, e.Name()))
			}
		}
	}
	return found, all
}

// ignoredDirs reads the ignored directories out of a git status.
func ignoredDirs(status string) []string {
	var dirs []string
	for line := range strings.Lines(status) {
		path, ignored := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "! ")
		if text, err := strconv.Unquote(path); err == nil && path[0] == '"' {
			path = text
		}
		if ignored && strings.HasSuffix(path, "/") {
			dirs = append(dirs, path)
		}
	}
	return dirs
}

// way says what to do about the checkout at dir that could not be read. Texts are cut after 500 characters where a
// person reads them.
func way(dir string) string {
	gitDir := namedGitDir(dir)
	switch {
	case !isThere(gitDir):
		return "the clone that it names is gone, as after the base clone was made anew; keep what you need of " + dir + ", then delete it, or discard the agent with force"
	case ownClone(gitDir):
		return "it is the agent's own clone; repair it, or delete " + dir + " and " + gitDir + " if nothing there is needed"
	}
	return "repair " + gitDir + " or the clone in the base clone that it belongs to; a broken config there stops every agent"
}

func without(name, gitDir string) string {
	return cmp.Or(name, filepath.Base(gitDir)) + " (has no checkout now, its clone is " + gitDir + ")"
}
