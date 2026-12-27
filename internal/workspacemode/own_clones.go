package workspacemode

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// A clone of the agent's own has its git directory in that of the agent's worktree, or in the worktree itself, so
// all that is in it goes when the agent is removed (qits-5468). A worktree of the base clone leaves its branches,
// tags and stashes there.

// askOrigins bounds what one check asks all origins for. Its caller waits 30 s.
var askOrigins = 15 * time.Second

const (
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

// inReflog is the branch that a Leftover names for the commits of leftBehind.
const inReflog = "reflog"

// madeHere matches what git writes into the reflog of HEAD for a commit that it makes.
var madeHere = regexp.MustCompile(`^((commit|cherry-pick|revert|am)\b|(rebase|pull).*\((pick|reword|edit|squash|fixup|continue)\)|(merge|pull)\b.*: Merge made\b)`)

// leftBehind lists the commits that were made on a detached HEAD which a checkout then moved elsewhere, as git submodule
// update does, so that only the reflog has them. What a reset took back is not among them, nor what has a later copy: an
// amended, rebased or picked commit keeps its author and time.
func leftBehind(gitDir string) []string {
	text, _ := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD"))
	made, heads := map[string]bool{}, []string{}
	for line := range strings.Lines(string(text)) {
		meta, what, _ := strings.Cut(line, "\t")
		if ids := strings.Fields(meta); len(ids) < 2 || ids[0] == ids[1] {
			continue
		} else if madeHere.MatchString(what) {
			made[ids[1]] = true
		} else if made[ids[0]] && strings.HasPrefix(what, "checkout: moving from "+ids[0]) {
			heads = append(heads, ids[0])
		}
	}
	if len(heads) == 0 {
		return nil
	}
	lost := inClone(gitDir, append(append([]string{"log", "--ignore-missing", "--no-show-signature", "--no-merges", "--format=%H %at %ae"}, heads...), "--not", "--all")...)
	var left []string
	author := map[string]string{}
	for line := range strings.Lines(lost.Stdout) {
		if commit, by, _ := strings.Cut(line, " "); made[commit] {
			left, author[commit] = append(left, commit), by
		}
	}
	if len(left) == 0 {
		return nil
	}
	kept := "\n" + inClone(gitDir, append([]string{"log", "--all", "--no-show-signature", "--format=%at %ae", "--not"}, left...)...).Stdout
	return slices.DeleteFunc(left, func(commit string) bool { return strings.Contains(kept, "\n"+author[commit]) })
}

// holderOf is the git directory of the clone whose origin holds what the clone gitDir has from its own, "" when there is
// none. An origin in the directory of an agent goes with it, and holds only what it has from its origin in turn.
func (w *AgentWorktrees) holderOf(gitDir string) string {
	root, _ := filepath.EvalSymlinks(w.agentsRoot)
	for range MaxSubmoduleDepth {
		origin := strings.TrimPrefix(repoOriginURL(gitDir), "file://")
		if origin == "" || strings.Contains(origin, ":") && !filepath.IsAbs(origin) {
			return gitDir
		}
		real, err := filepath.EvalSymlinks(origin)
		if !filepath.IsAbs(origin) || err != nil && strings.HasPrefix(origin, w.agentsRoot+"/") {
			return ""
		} else if !strings.HasPrefix(real, root+"/") {
			return gitDir
		}
		gitDir = cmp.Or(namedGitDir(real), real)
	}
	return ""
}

// unheld lists the commits of a clone that its origin does not have, by the ref that has them; a detached HEAD has no
// branch. Another remote holds nothing: it can be anywhere. A tag that was fetched looks like one that was made here, so
// the origin is asked for its tags, until the time until. asked tells whether it answered, or was not needed.
func (w *AgentWorktrees) unheld(name, gitDir string, until time.Time) (left []Leftover, asked bool, err error) {
	origins, objects, holder := NotOnOriginArgs[1:], map[string]string{}, w.holderOf(gitDir)
	if holder == "" {
		origins = nil
	} else if holder != gitDir {
		said := strings.Split(inClone(holder, append([]string{"rev-parse", "--path-format=absolute", "--git-path", "objects"}, origins...)...).Line(), "\n")
		objects["GIT_ALTERNATE_OBJECT_DIRECTORIES"], origins = said[0], said[1:]
	}
	reflog := leftBehind(gitDir)
	commits := map[string]bool{}
	list := func(held ...string) error {
		listed := GitRun(gitDir, objects, DefaultGitExecTimeout, slices.Concat([]string{"--git-dir=.", "--work-tree=.",
			"log", "--all", "--no-show-signature", "--format=%H%x09%S"}, reflog, []string{"--not"}, origins, held)...)
		if !listed.OK() {
			return errors.New(gitsWord(listed.Stderr))
		}
		left = nil
		for line := range strings.Lines(listed.Stdout) {
			commit, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
			commits[commit] = true
			var branch *string
			if slices.Contains(reflog, ref) {
				branch = S(inReflog)
			} else if ref != "HEAD" {
				branch = S(strings.NewReplacer("refs/remotes/", "", "refs/heads/", "", "refs/tags/", "tag ", "refs/stash", "stash").Replace(ref))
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
	if holder == "" || !inClone(holder, "config", "--local", "--list").OK() {
		return left, false, nil
	}
	if tampered := GitConfigViolations(holder, ""); len(tampered) > 0 {
		w.logger.Warn("not asking the origin of an agent's clone: config tampered", "repository", name, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
		return left, false, nil
	}
	said := GitNetworkTimeout(holder, WorkspaceCredential(), timeLeft(until), "--git-dir=.", "--work-tree=.", "ls-remote", "--heads", "--tags", "origin")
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
	if entries, err := os.ReadDir(dir); !ownClone(gitDir) || isThere(gitDir, "index") || err != nil || len(entries) > 1 {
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
