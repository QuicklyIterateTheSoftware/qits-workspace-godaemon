package workspacemode

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// The base clones are deleted with the workspace, which ends with its last agent (qits-5499). So the check of that one also
// looks for work in them: in every wrapper with its submodules, and in the worktrees that qits worktree makes beside
// them. A false alarm would keep every workspace from ending, so nothing counts that the filling, the start or a fetch
// can leave: only edited files, commits on a local branch, stashes, and commits on a detached HEAD that were made here.

// baseLooks is how many checkouts are looked at at once.
const baseLooks = 8

// toolState matches untracked files that the platform's tools write into a checkout they run in.
var toolState = regexp.MustCompile(`^(\.(openvscode-server|cache|npm|m2|redhat|playwright-mcp|qits-reports)/|\.claude/settings\.local\.json$)`)

// baseCheckout is one thing to look at: a clone, a worktree of one, or a clone without a checkout, which has no dir.
type baseCheckout struct{ dir, gitDir, origin string }

// baseWork is what is only in the base clones.
type baseWork struct {
	dirty    []string
	unpushed []Leftover
}

// wrappers are the lists of all wrappers in the workspace, the own one first.
func (w *AgentWorktrees) wrappers() []*repositoryList {
	w.besideMu.Lock()
	defer w.besideMu.Unlock()
	lists := []*repositoryList{w.list}
	if w.beside == "" {
		return lists
	}
	for _, dir := range filledCheckouts(w.beside) {
		if dir == w.base {
			continue
		}
		list := w.others[dir]
		if list == nil {
			list = &repositoryList{base: dir, agentsRoot: w.agentsRoot, wrapperName: w.wrapperName, now: time.Now, logger: w.logger}
			w.others[dir] = list
		}
		lists = append(lists, list)
	}
	return lists
}

// worktreesRoot is where qits worktree makes its worktrees, beside the checkout.
func (w *AgentWorktrees) worktreesRoot() string {
	return filepath.Join(filepath.Dir(w.base), "worktrees") + "/"
}

// lookIntoBase looks at everything in the base clones, and asks origins until the time until. checked waits for the
// agent's own check and gives the git directories that one looked at: what is checked out there is its to report, and two
// fetches at once in one clone would fail.
func (w *AgentWorktrees) lookIntoBase(until time.Time, checked func() map[string]bool) baseWork {
	var todo []baseCheckout
	for _, list := range w.wrappers() {
		known := map[string]bool{}
		for _, repo := range list.get() {
			dir := filepath.Join(list.base, repo.Path)
			gitDir := filepath.Clean(namedGitDir(dir))
			known[gitDir] = true
			todo = append(todo, baseCheckout{dir, gitDir, repo.OriginURL})
		}
		// Those that the list lacks: broken, no longer in the wrapper, or without a checkout.
		top := filepath.Join(list.base, ".git")
		for _, gitDir := range clonesBelow(top) {
			if known[gitDir] {
				continue
			}
			dir := Git(top, "config", "--file", filepath.Join(gitDir, "config"), "--get", "core.worktree").Line()
			if dir != "" && !filepath.IsAbs(dir) {
				dir = filepath.Join(gitDir, dir)
			}
			if dir != "" && filepath.Clean(namedGitDir(dir)) != gitDir {
				dir = ""
			}
			todo = append(todo, baseCheckout{dir, gitDir, repoOriginURL(gitDir)})
		}
	}

	var (
		mu    sync.Mutex
		all   baseWork
		wg    sync.WaitGroup
		slots = make(chan struct{}, baseLooks)
		seen  = map[string]bool{}
		look  func(c baseCheckout)
	)
	look = func(c baseCheckout) { // with mu
		if seen[c.gitDir] {
			return
		}
		seen[c.gitDir] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			work, more := w.lookAt(c, until, checked)
			mu.Lock()
			defer mu.Unlock()
			all.dirty = append(all.dirty, work.dirty...)
			all.unpushed = append(all.unpushed, work.unpushed...)
			for _, c := range more {
				look(c)
			}
		}()
	}
	mu.Lock()
	for _, c := range todo {
		look(c)
	}
	mu.Unlock()
	wg.Wait()
	slices.Sort(all.dirty)
	slices.SortStableFunc(all.unpushed, func(a, b Leftover) int { return cmp.Compare(a.Repository, b.Repository) })
	return all
}

// lookAt says what is only in c, and which other checkouts it came upon.
func (w *AgentWorktrees) lookAt(c baseCheckout, until time.Time, checked func() map[string]bool) (work baseWork, more []baseCheckout) {
	name := cmp.Or(c.dir, c.gitDir+" (a clone without a checkout)")
	unread := func(why string) {
		work.dirty = append(work.dirty, notRead(name, why+"; repair it, or delete it if nothing in it is needed"))
	}
	defer func() {
		if r := recover(); r != nil {
			unread(daemonlog.Panic(r))
		}
	}()
	// A clone that is still running or was killed has nothing of anybody.
	if isHalfClone(cmp.Or(c.dir, filepath.Join(c.gitDir, "none")), c.gitDir) {
		return work, nil
	}
	clone := ownClone(c.gitDir)
	if c.dir != "" {
		if err := unusable(c.dir); err != nil {
			unread(err.Error())
			return work, nil
		}
		var files []string
		var err error
		if isThere(c.gitDir, "index") {
			files, more, err = editedIn(c.dir)
		} else if clone && w.nothingIn(c.dir, until) {
			return work, nil
		} else {
			files, err = editedInCutOff(c.dir, c.gitDir)
		}
		if err != nil {
			unread(err.Error())
			return work, more
		}
		if len(files) > 0 {
			work.dirty = append(work.dirty, name)
		}
	}
	holders := map[string]string{} // by branch
	if clone {
		for _, wt := range worktreesOf(c.gitDir) {
			if wt.branch != "" {
				holders[wt.branch] = wt.gitDir
			}
			// Those in an agent's directory are its own, and its own check looks at them.
			if strings.HasPrefix(wt.dir, w.worktreesRoot()) && filepath.Clean(namedGitDir(wt.dir)) == wt.gitDir {
				more = append(more, baseCheckout{wt.dir, wt.gitDir, c.origin})
			}
		}
	}
	left, err := onlyHere(c.gitDir, clone)
	others := func(l Leftover) bool {
		holder := holders[V(l.Branch)]
		return holder != "" && checked()[holder]
	}
	if left = slices.DeleteFunc(left, others); err == nil && slices.ContainsFunc(left, func(l Leftover) bool { return V(l.Branch) != inStash }) {
		held, asked := w.askOrigin(c, until)
		left, err = onlyHere(c.gitDir, clone, held...)
		if left = slices.DeleteFunc(left, others); !asked {
			name += " (its origin could not be asked)"
		}
	}
	if err != nil {
		unread(err.Error())
	}
	for _, l := range left {
		l.Repository = name
		work.unpushed = append(work.unpushed, l)
	}
	return work, more
}

// editedIn lists what somebody edited, staged or added in the checkout at dir, and the clones in it that are no
// submodules. One of those can be what is left of a submodule that the wrapper no longer has.
func editedIn(dir string) (files []string, clones []baseCheckout, err error) {
	status := Git(dir, "--no-optional-locks", "status", "--porcelain", "-z", "--ignore-submodules=all", "--untracked-files=all", "--no-renames")
	if !status.OK() {
		return nil, nil, errors.New(gitsWord(status.Stderr))
	}
	for entry := range strings.SplitSeq(status.Stdout, "\x00") {
		path, untracked := strings.CutPrefix(entry, "?? ")
		if sub := filepath.Join(dir, path); entry == "" || untracked && toolState.MatchString(path) {
			continue
		} else if untracked && strings.HasSuffix(path, "/") && gitDirOf(sub) != "" {
			clones = append(clones, baseCheckout{sub, filepath.Clean(gitDirOf(sub)), repoOriginURL(sub)})
		} else {
			files = append(files, path)
		}
	}
	return files, clones, nil
}

// editedInCutOff is editedIn for a checkout without an index, which git was killed in or still makes: missing files are
// not deleted ones there, and one file can hold only the beginning (completeCheckout).
func editedInCutOff(dir, gitDir string) (files []string, err error) {
	commit := "HEAD"
	if neverMoved(gitDir) { // as in completeSubmodule
		if link := Git(filepath.Dir(dir), "rev-parse", "--verify", "--quiet", "HEAD:./"+filepath.Base(dir)).Line(); link != "" &&
			Git(dir, "cat-file", "-e", link+"^{commit}").OK() {
			commit = link
		}
	}
	scratch, err := os.MkdirTemp("", "qits-index-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	git := func(args ...string) GitOut {
		return GitRun(dir, map[string]string{"GIT_INDEX_FILE": filepath.Join(scratch, "index")}, DefaultGitExecTimeout, args...)
	}
	if read := git("read-tree", commit); !read.OK() {
		return nil, errors.New(gitsWord(read.Stderr))
	}
	git("update-index", "-q", "--refresh") // fails when a file differs or is missing
	changed := git("diff-files", "--name-only", "-z", "--diff-filter=d", "--ignore-submodules=all")
	added := git("ls-files", "--others", "--exclude-standard", "-z")
	if !changed.OK() || !added.OK() {
		return nil, errors.New(gitsWord(changed.Stderr + "\n" + added.Stderr))
	}
	for path := range strings.SplitSeq(added.Stdout, "\x00") {
		if path != "" && !strings.HasSuffix(path, "/") && !toolState.MatchString(path) {
			files = append(files, path)
		}
	}
	var begun []string
	for path := range strings.SplitSeq(changed.Stdout, "\x00") {
		if path == "" {
			continue
		}
		want := Git(dir, "cat-file", "blob", commit+":"+path)
		if got, err := os.ReadFile(filepath.Join(dir, path)); err == nil && want.OK() && strings.HasPrefix(want.Stdout, string(got)) {
			begun = append(begun, path)
		} else {
			files = append(files, path)
		}
	}
	if len(begun) > 1 {
		files = append(files, begun...)
	}
	return files, nil
}

const (
	inStash = "stash" // the branch that a Leftover names for the commits of a stash
	onHead  = "HEAD"  // no branch can have this name; a Leftover has none for them
)

// onlyHere lists the commits that no remote-tracking branch, no tag of the origin and none of the commits held has: those
// on local branches and in the stash of a clone, and those made on a detached HEAD, of a clone or a worktree. Tags and
// other refs do not count, as a fetch or the filling writes them, nor does a detached HEAD at a commit that was fetched.
func onlyHere(gitDir string, clone bool, held ...string) (left []Leftover, err error) {
	not := slices.Concat([]string{"--not", "--remotes", NotOnOriginArgs[2]}, held)
	list := func(named string, args ...string) { // named are the commits, "" for the name of their branch
		listed := inClone(gitDir, slices.Concat([]string{"log", "--no-show-signature", "--format=%H%x09%S"}, args, []string{"--"})...)
		if !listed.OK() {
			err = cmp.Or(err, error(errors.New(gitsWord(listed.Stderr))))
		}
		for line := range strings.Lines(listed.Stdout) {
			_, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
			branch := S(cmp.Or(named, strings.TrimPrefix(ref, "refs/heads/")))
			if named == onHead {
				branch = nil
			}
			i := slices.IndexFunc(left, func(l Leftover) bool { return V(l.Branch) == V(branch) })
			if i < 0 {
				i, left = len(left), append(left, Leftover{Branch: branch})
			}
			left[i].Commits++
		}
	}
	if clone {
		list("", append([]string{"--branches"}, not...)...)
		// By itself, or it could be named for the commits of the branch that it was made on.
		if packed, _ := os.ReadFile(filepath.Join(gitDir, "packed-refs")); isThere(gitDir, "refs", "stash") || strings.Contains(string(packed), " refs/stash\n") {
			list(inStash, append(append([]string{"refs/stash"}, not...), "--branches")...)
		}
	}
	log, _ := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD"))
	if head := headOf(gitDir); !strings.HasPrefix(head, "ref:") && madeIn(string(log))[head] {
		list(onHead, append(append([]string{head}, not...), "--branches")...)
	}
	if lost := leftBehind(gitDir); len(lost) > 0 {
		left = append(left, Leftover{Branch: S(inReflog), Commits: int64(len(lost))})
	}
	return left, err
}

func headOf(gitDir string) string {
	head, _ := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	return strings.TrimSpace(string(head))
}

// madeIn are the commits that the reflog log of a HEAD says were made there.
func madeIn(log string) map[string]bool {
	made := map[string]bool{}
	for line := range strings.Lines(log) {
		meta, what, _ := strings.Cut(line, "\t")
		if ids := strings.Fields(meta); len(ids) > 1 && madeHere.MatchString(what) {
			made[ids[1]] = true
		}
	}
	return made
}

// askOrigin fetches the branches and tags of the origin of c, so that onlyHere knows what is released or pushed since. held
// are the commits that the origin keeps of branches somebody gave up. asked tells whether the origin answered.
func (w *AgentWorktrees) askOrigin(c baseCheckout, until time.Time) (held []string, asked bool) {
	if c.origin == "" || !inClone(c.gitDir, "config", "--local", "--list").OK() {
		return nil, false
	}
	if tampered := GitConfigViolations(c.gitDir, c.origin); len(tampered) > 0 {
		w.logger.Warn("not asking the origin of a base clone: config tampered", "path", c.dir, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
		return nil, false
	}
	git := func(args ...string) GitOut { // past the node's mirror, as fetchPastNode
		return GitNetworkTimeout(c.gitDir, WorkspaceCredential(), timeLeft(until), append([]string{"--git-dir=.", "--work-tree=.",
			"-c", "url." + c.origin + ".insteadOf=" + c.origin, "-c", "protocol.version=2"}, args...)...)
	}
	// Nothing is pruned: what was pushed once is no work that nobody else has.
	fetched := git("fetch", "--no-recurse-submodules", "--quiet", "origin", "+refs/heads/*:refs/remotes/origin/*", OriginTagsRefspec)
	given := git("ls-remote", "origin", "refs/qits/given-up/*")
	for line := range strings.Lines(given.Stdout) {
		if commit, _, _ := strings.Cut(line, "\t"); inClone(c.gitDir, "cat-file", "-e", commit+"^{commit}").OK() {
			held = append(held, commit)
		}
	}
	return held, fetched.OK()
}

// worktreeOf is a worktree of a clone.
type worktreeOf struct{ dir, gitDir, branch string }

// worktreesOf reads the worktrees of the clone with the git directory gitDir.
func worktreesOf(gitDir string) (out []worktreeOf) {
	entries, _ := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	for _, e := range entries {
		its := filepath.Join(gitDir, "worktrees", e.Name())
		if text, err := os.ReadFile(filepath.Join(its, "gitdir")); err == nil {
			branch, _ := strings.CutPrefix(headOf(its), "ref: refs/heads/")
			out = append(out, worktreeOf{filepath.Dir(strings.TrimSpace(string(text))), its, branch})
		}
	}
	return out
}
