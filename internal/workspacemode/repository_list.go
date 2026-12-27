package workspacemode

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// repositoryList holds the base clone's repositories, wrapper first (qits-4347).
//
// Every read compares a snapshot of the submodule checkouts on disk with the one the list
// was read at, and asks git again only when they differ. The snapshot costs file reads, no
// git process, so a submodule that anybody initialises or removes shows up on the next cycle.
type repositoryList struct {
	base        string
	agentsRoot  string
	wrapperName string
	// originBase is what the origin of each submodule has to begin with, "" for any.
	originBase string
	now        func() time.Time

	mu        sync.Mutex
	logger    *slog.Logger
	repos     []Repo
	seen      map[string]checkoutStamp // at the last read, good or not
	described map[string]checkoutStamp // when each entry of repos was described
	declared  map[string]declaredPaths
	guards    bool

	failures int
	retryAt  time.Time
	warning  syncWarning
}

// checkoutStamp describes one submodule checkout on disk.
type checkoutStamp struct {
	// gitEntry is the content of the .git file. It stays the same for the life of a checkout.
	gitEntry string
	// complete is set once refs/remotes/origin/HEAD exists, which a clone writes last.
	complete bool
	// unsettled covers the files that can still change what git reports about a checkout
	// that is not complete or that git does not list.
	unsettled string
}

// declaredPaths caches the submodule paths of one .gitmodules content.
type declaredPaths struct {
	content string
	paths   []string
}

// get returns a copy of the list, read again if the checkouts changed.
func (l *repositoryList) get() []Repo {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.snapshot()
	if l.repos == nil || l.changed(now) || (l.failures > 0 && !l.now().Before(l.retryAt)) {
		l.read(now)
	}
	return append([]Repo(nil), l.repos...)
}

func (l *repositoryList) refresh() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.repos, l.seen, l.described, l.failures = nil, nil, nil, 0
}

func (l *repositoryList) setLogger(logger *slog.Logger) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.logger = logger
}

// installGuards installs the commit guard everywhere, and from then on in every repository
// that joins the list.
func (l *repositoryList) installGuards() {
	repos := l.get()
	l.mu.Lock()
	l.guards = true
	l.mu.Unlock()
	for _, repo := range repos {
		l.installGuard(repo)
	}
}

// guardNew installs the commit guard where a repository showed up since installGuards, which it does the first time.
func (l *repositoryList) guardNew() {
	l.mu.Lock()
	guards := l.guards
	l.mu.Unlock()
	if guards {
		l.get()
	} else {
		l.installGuards()
	}
}

func (l *repositoryList) installGuard(repo Repo) {
	InstallCommitGuard(filepath.Join(l.base, repo.Path), repo.DefaultBranch, l.agentsRoot, l.wrapperName)
}

// read asks git for the list. A repository that cannot be read is left out with a warning, and is
// tried again after a backoff, or as soon as the checkouts change.
func (l *repositoryList) read(now map[string]checkoutStamp) {
	l.seen = now
	paths, unread := submodulePaths(l.base)
	if len(unread) > 0 {
		l.failures++
		l.retryAt = l.now().Add(failureBackoff(l.failures))
		said := make([]string, len(unread))
		for i, u := range unread {
			said[i] = notRead(u.path, u.why)
		}
		l.warn(strings.Join(said, ", "))
	} else {
		l.failures = 0
		l.warning = syncWarning{}
	}

	known := make(map[string]Repo, len(l.repos))
	for _, repo := range l.repos {
		known[repo.Path] = repo
	}
	repos := make([]Repo, 0, len(paths)+1)
	described := make(map[string]checkoutStamp, len(paths)+1)
	var foreign []string
	for _, path := range append([]string{""}, paths...) {
		old, stamp := l.described[path], now[path]
		repo, same := known[path]
		same = same && repo.OriginURL != "" && old.gitEntry == stamp.gitEntry
		if same && (path == "" || old.complete) {
			repos = append(repos, repo)
			described[path] = old
			continue
		}
		fresh := describeRepo(l.base, path, l.wrapperName)
		if same {
			// The config guard compares against the recorded origin, so a remote that is
			// rewritten in the same checkout must not become the accepted one.
			fresh.Name, fresh.OriginURL = repo.Name, repo.OriginURL
		}
		if path != "" && l.originBase != "" && !strings.HasPrefix(fresh.OriginURL, l.originBase) {
			foreign = append(foreign, notRead(path, "its origin is not at the git host"))
			continue
		}
		if l.guards {
			l.installGuard(fresh)
		}
		repos = append(repos, fresh)
		described[path] = stamp
	}
	l.repos, l.described = repos, described
	if len(foreign) > 0 {
		l.warn(strings.Join(foreign, ", "))
	}
}

func (l *repositoryList) warn(reason string) {
	now := l.now()
	if l.warning.count > 0 && l.warning.fingerprint == reason && now.Sub(l.warning.at) < OriginWarnInterval {
		return
	}
	l.warning = syncWarning{fingerprint: reason, at: now, count: l.warning.count + 1}
	l.logger.Warn("not every repository could be read; those are not fetched or pushed, and new agents get no worktree of them",
		"reason", daemonlog.GitFailed, "base", l.base, "err", reason)
}

// changed reports whether git may answer differently now than at the last read.
func (l *repositoryList) changed(now map[string]checkoutStamp) bool {
	if len(now) != len(l.seen) {
		return true
	}
	listed := make(map[string]bool, len(l.repos))
	for _, repo := range l.repos {
		listed[repo.Path] = true
	}
	for path, stamp := range now {
		old, ok := l.seen[path]
		if !ok || stamp.gitEntry != old.gitEntry || stamp.complete != old.complete {
			return true
		}
		if (!stamp.complete || !listed[path]) && stamp.unsettled != old.unsettled {
			return true
		}
	}
	return false
}

// snapshot stamps every declared submodule that has a checkout, nested ones included.
func (l *repositoryList) snapshot() map[string]checkoutStamp {
	out := make(map[string]checkoutStamp)
	declared := make(map[string]declaredPaths)
	l.stampSubmodules("", filepath.Join(l.base, ".git"), 0, out, declared)
	l.declared = declared
	return out
}

func (l *repositoryList) stampSubmodules(parent, parentGitDir string, depth int, out map[string]checkoutStamp, declared map[string]declaredPaths) {
	if depth >= MaxSubmoduleDepth {
		return
	}
	for _, sub := range l.declaredIn(parent, declared) {
		path := filepath.Join(parent, sub)
		dir := filepath.Join(l.base, path)
		entry, gitDir, ok := readGitEntry(dir)
		if _, seen := out[path]; seen || !ok {
			continue
		}
		_, err := os.Lstat(filepath.Join(gitDir, "refs", "remotes", "origin", "HEAD"))
		out[path] = checkoutStamp{
			gitEntry: entry,
			complete: err == nil,
			unsettled: fileStamp(filepath.Join(gitDir, "config")) + " " +
				fileStamp(filepath.Join(parentGitDir, "config")) + " " +
				fileStamp(filepath.Join(parentGitDir, "index")),
		}
		l.stampSubmodules(path, gitDir, depth+1, out, declared)
	}
}

// declaredIn returns the submodule paths that parent's .gitmodules declares. It starts git
// only for content it has not parsed yet.
func (l *repositoryList) declaredIn(parent string, declared map[string]declaredPaths) []string {
	file := filepath.Join(l.base, parent, ".gitmodules")
	content, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	if cached, ok := l.declared[parent]; ok && cached.content == string(content) {
		declared[parent] = cached
		return cached.paths
	}
	listed := Git(l.base, "config", "--file", file, "--get-regexp", `^submodule\..*\.path$`)
	var paths []string
	for _, sub := range ParseSubmodules(listed.Stdout) {
		if IsConfinedSubmodulePath(sub.Path) {
			paths = append(paths, sub.Path)
		}
	}
	// Exit 1 means that nothing matched. Anything else is asked again next time.
	if listed.OK() || listed.Exit == 1 {
		declared[parent] = declaredPaths{content: string(content), paths: paths}
	}
	return paths
}

// readGitEntry returns the content of dir's .git file and the git directory it names.
func readGitEntry(dir string) (entry, gitDir string, ok bool) {
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", "", false
	}
	if info.IsDir() {
		return "directory", dotGit, true
	}
	content, err := os.ReadFile(dotGit)
	if err != nil {
		return "", "", false
	}
	entry = strings.TrimSpace(string(content))
	gitDir = strings.TrimSpace(strings.TrimPrefix(entry, "gitdir:"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	return entry, gitDir, true
}

func fileStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
}

// unreadRepo is a repository below a wrapper that cannot be used, and why.
type unreadRepo struct{ path, why string }

// submodulePaths lists the submodules that have a checkout below base, outer ones first. git submodule status stops
// at the first that is broken, so each is looked at by itself: one that cannot be used is not in the list but in
// unread, with the reason, and the others are.
func submodulePaths(base string) (paths []string, unread []unreadRepo) {
	var look func(repo string, depth int)
	look = func(repo string, depth int) {
		if depth >= MaxSubmoduleDepth {
			return
		}
		links, err := readGitlinks(filepath.Join(base, repo))
		if err != nil {
			unread = append(unread, unreadRepo{repo, err.Error()})
			for _, sub := range declaredSubmodules(filepath.Join(base, repo)) {
				if IsConfinedSubmodulePath(sub.Path) {
					links[sub.Path] = ""
				}
			}
		}
		for link := range links {
			path := filepath.Join(repo, link)
			dir := filepath.Join(base, path)
			if !hasGit(dir) {
				continue
			}
			err := unusable(dir)
			if err == nil && neverCheckedOut(dir) && captureGit(HeadCommitArgv(dir)).exit != 0 {
				err = errors.New("it has no commit") // no guard and no fetch: dropHalfClones takes only what git clone left
			}
			if err != nil {
				unread = append(unread, unreadRepo{path, err.Error()})
				continue
			}
			if origin, foreign := foreignOrigins.Load(dir); foreign && origin == repoOriginURL(dir) {
				unread = append(unread, unreadRepo{path, "its origin could not be set to that of the project"})
				continue
			}
			paths = append(paths, path)
			look(path, depth+1)
		}
	}
	look("", 0)
	sort.Slice(paths, func(i, j int) bool {
		di := strings.Count(paths[i], "/")
		dj := strings.Count(paths[j], "/")
		if di != dj {
			return di < dj
		}
		return paths[i] < paths[j]
	})
	sort.Slice(unread, func(i, j int) bool { return unread[i].path < unread[j].path })
	return paths, unread
}

// notRead says why the repository at path below a wrapper is not known.
func notRead(path, why string) string {
	return cmp.Or(path, "the wrapper") + " (could not be read: " + RedactURLUserInfo(why) + ")"
}

func describeRepo(base, path, wrapperName string) Repo {
	dir := filepath.Join(base, path)
	url := repoOriginURL(dir)
	name := path
	if path == "" {
		name = wrapperName
	} else if url != "" {
		name = Basename(url)
	}
	return Repo{Path: path, Name: name, DefaultBranch: DefaultBranchOf(dir), OriginURL: url}
}
