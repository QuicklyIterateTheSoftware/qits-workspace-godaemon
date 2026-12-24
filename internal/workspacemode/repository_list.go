package workspacemode

import (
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
	now         func() time.Time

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

func (l *repositoryList) installGuard(repo Repo) {
	InstallCommitGuard(filepath.Join(l.base, repo.Path), repo.DefaultBranch, l.agentsRoot, l.wrapperName)
}

// read asks git for the list. A failure keeps the last good list, logs a warning and is
// tried again after a backoff, or as soon as the checkouts change.
func (l *repositoryList) read(now map[string]checkoutStamp) {
	l.seen = now
	paths, err := submodulePaths(l.base)
	if err != nil {
		l.failures++
		l.retryAt = l.now().Add(failureBackoff(l.failures))
		l.warn(err.Error())
		if l.repos != nil {
			return
		}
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
		if l.guards {
			l.installGuard(fresh)
		}
		repos = append(repos, fresh)
		described[path] = stamp
	}
	l.repos, l.described = repos, described
}

func (l *repositoryList) warn(reason string) {
	now := l.now()
	if l.warning.count > 0 && l.warning.fingerprint == reason && now.Sub(l.warning.at) < OriginWarnInterval {
		return
	}
	l.warning = syncWarning{fingerprint: reason, at: now, count: l.warning.count + 1}
	l.logger.Warn("could not read the repository list; using the last good one, else what git listed",
		"reason", daemonlog.GitFailed, "hasLastGood", l.repos != nil, "base", l.base, "err", reason)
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

// submodulePaths lists the initialised submodules of base, outer ones first. With an error
// it returns the ones git listed before it failed.
func submodulePaths(base string) ([]string, error) {
	status := Git(base, "submodule", "status", "--recursive")
	var paths []string
	for _, raw := range strings.Split(status.Stdout, "\n") {
		if isJavaBlank(raw) || raw[0] == '-' {
			continue
		}
		parts := strings.Split(strings.TrimSpace(raw[1:]), " ")
		if len(parts) >= 2 && IsConfinedSubmodulePath(parts[1]) {
			paths = append(paths, parts[1])
		}
	}
	sort.Slice(paths, func(i, j int) bool {
		di := strings.Count(paths[i], "/")
		dj := strings.Count(paths[j], "/")
		if di != dj {
			return di < dj
		}
		return paths[i] < paths[j]
	})
	if !status.OK() {
		return paths, fmt.Errorf("git submodule status: %s", RedactURLUserInfo(status.Message()))
	}
	return paths, nil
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
