package workspacemode

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OriginTagsRefspec keeps origin tags under refs/origin-tags/* so local tags
// never hide an agent's unpushed commits (qits-1688).
const OriginTagsRefspec = "+refs/tags/*:refs/origin-tags/*"

// NotOnOriginArgs are the rev-list exclusion flags for commits already held by origin.
var NotOnOriginArgs = []string{"--not", "--remotes=origin", "--glob=refs/origin-tags/*"}

// Repo describes one repository in the base clone: the wrapper (Path == "") or a submodule.
type Repo struct {
	Path          string
	Name          string
	DefaultBranch string
	OriginURL     string
}

// Wrapper reports whether r is the wrapper repository itself.
func (r Repo) Wrapper() bool { return r.Path == "" }

// RepoState describes the current git status of one repository inside an agent worktree.
type RepoState struct {
	Repository       string
	Path             string
	Branch           *string
	Head             string
	Dirty            bool
	UnpushedCommits  int
	InReleaseCommits int
	Pushed           bool

	// ProjectSlug is the project of the repository, "" for the workspace's own.
	ProjectSlug string

	unread  string   // why git could not tell it
	ignored []string // the ignored directories, if they were asked for
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	Leftover = apigen.UnpushedWork
)

// CleanupCheck describes what removing an agent worktree would lose and whether
// its harness is still busy.
type CleanupCheck struct {
	Dirty     []string
	Unpushed  []Leftover
	InRelease []Leftover
	Busy      bool
	Whole     bool // it is for all of the workspace, not for one agent
}

// Clean reports whether no uncommitted or unpushed work would be lost.
func (c CleanupCheck) Clean() bool {
	return len(c.Dirty) == 0 && len(c.Unpushed) == 0
}

// Delivered reports whether all work has reached the default branch.
func (c CleanupCheck) Delivered() bool {
	return c.Clean() && len(c.InRelease) == 0
}

// WithBusy returns a copy of c with Busy set.
func (c CleanupCheck) WithBusy(busy bool) CleanupCheck {
	c.Busy = busy
	return c
}

// AgentWorktreeError is a 4xx refusal produced by AgentWorktrees or AgentRuntime.
type AgentWorktreeError struct {
	Status  int
	Message string
}

func (e *AgentWorktreeError) Error() string { return e.Message }

func newAgentWorktreeError(status int, message string) *AgentWorktreeError {
	return &AgentWorktreeError{Status: status, Message: message}
}

// AgentWorktrees manages the base clone and per-agent worktrees created from it.
//
// 1:1 port of Java's AgentWorktrees (qits-1152, D1, D6, D22, qits-1688, qits-4213).
type AgentWorktrees struct {
	base        string
	agentsRoot  string
	wrapperName string
	logger      *slog.Logger
	until       time.Time // when the fetches of Ensure have to end, if ever
	// project is the slug of the project, "" when it is not known. other tells that it is not the
	// workspace's own (project_worktrees.go).
	project string
	other   bool

	mu   sync.Mutex
	list *repositoryList

	basesMu sync.Mutex
	bases   string                     // where the wrappers of all projects are, "" when there is only the own one
	others  map[string]*repositoryList // of the other projects, by directory
}

// NewAgentWorktrees constructs an AgentWorktrees manager rooted at base and agentsRoot.
func NewAgentWorktrees(base, agentsRoot, wrapperName string) *AgentWorktrees {
	return &AgentWorktrees{
		base:        base,
		agentsRoot:  agentsRoot,
		wrapperName: wrapperName,
		logger:      slog.Default(),
		others:      map[string]*repositoryList{},
		list: &repositoryList{
			base:        base,
			agentsRoot:  agentsRoot,
			wrapperName: wrapperName,
			now:         time.Now,
			logger:      slog.Default(),
		},
	}
}

// SetLogger overrides the logger used by AgentWorktrees.
func (w *AgentWorktrees) SetLogger(logger *slog.Logger) {
	if logger != nil {
		w.mu.Lock()
		w.logger = logger
		w.mu.Unlock()
		w.list.setLogger(logger)
	}
}

// Filled says that the wrappers of all projects are side by side, as in a workspace that was filled (filled.go).
func (w *AgentWorktrees) Filled() {
	w.basesMu.Lock()
	defer w.basesMu.Unlock()
	w.bases = filepath.Dir(w.base)
}

// Base returns the base clone directory (/workspace/base).
func (w *AgentWorktrees) Base() string { return w.base }

// AgentsRoot returns the agents worktree parent directory (/workspace/agents).
func (w *AgentWorktrees) AgentsRoot() string { return w.agentsRoot }

// WrapperName returns the wrapper repository directory/reported name.
func (w *AgentWorktrees) WrapperName() string { return w.wrapperName }

// AgentDir returns <agentsRoot>/<agentId>.
func (w *AgentWorktrees) AgentDir(agentID string) (string, error) {
	if err := requireValidAgentID(agentID); err != nil {
		return "", err
	}
	return filepath.Join(w.agentsRoot, agentID), nil
}

// WrapperDir returns <agentsRoot>/<agentId>/<wrapperName>.
func (w *AgentWorktrees) WrapperDir(agentID string) (string, error) {
	dir, err := w.AgentDir(agentID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, w.wrapperName), nil
}

// Exists reports whether agentID's wrapper worktree exists and is safely contained.
func (w *AgentWorktrees) Exists(agentID string) bool {
	if !ValidAgentID(agentID) || !w.Contained(agentID) {
		return false
	}
	wrapper, err := w.WrapperDir(agentID)
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(wrapper, ".git"))
	return err == nil
}

// Contained verifies that agentDir and wrapperDir are real directories (not symlinks)
// strictly under agentsRoot.
func (w *AgentWorktrees) Contained(agentID string) bool {
	agentDir, err := w.AgentDir(agentID)
	if err != nil {
		return false
	}
	wrapper := filepath.Join(agentDir, w.wrapperName)
	if isSymlink(agentDir) || isSymlink(wrapper) {
		return false
	}
	if !isRealDir(wrapper) {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(w.agentsRoot)
	if err != nil {
		return false
	}
	realWrapper, err := filepath.EvalSymlinks(wrapper)
	if err != nil {
		return false
	}
	return realWrapper == filepath.Join(realRoot, agentID, w.wrapperName)
}

// AgentIDs returns every valid agent directory name under agentsRoot, sorted.
func (w *AgentWorktrees) AgentIDs() []string {
	entries, err := os.ReadDir(w.agentsRoot)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !ValidAgentID(name) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(w.agentsRoot, name)); err == nil && fi.IsDir() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Repositories returns the base clone's repositories, wrapper first. The list follows the
// submodules that are initialised on disk, whoever initialised them.
func (w *AgentWorktrees) Repositories() []Repo {
	return w.list.get()
}

// Refresh drops the repository list and the origins recorded in it.
func (w *AgentWorktrees) Refresh() {
	w.list.refresh()
}

// unusable is why git would not take the .git of dir for a repository, nil when it does. git then asks the
// repository above dir instead, when there is one.
func unusable(dir string) error {
	gitDir := gitDirOf(dir)
	head, _ := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	common := gitDir
	if text, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if common = strings.TrimSpace(string(text)); !filepath.IsAbs(common) {
			common = filepath.Join(gitDir, common)
		}
	}
	if gitDir == "" || !headText.Match(head) || !isThere(common, "objects") || !isThere(common, "refs") {
		return errors.New("its .git is no repository")
	}
	return nil
}

var headText = regexp.MustCompile(`^(ref:\s*refs/|[0-9a-f]{40})`)

func repoOriginURL(repo string) string {
	out := Git(repo, "--work-tree=.", "config", "--get", "remote.origin.url") // its core.worktree can be gone
	if out.OK() && out.Line() != "" {
		return out.Line()
	}
	return ""
}

// IsConfinedSubmodulePath verifies a relative submodule path stays inside its worktree.
func IsConfinedSubmodulePath(p string) bool {
	if isJavaBlank(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == ".." || seg == "." {
			return false
		}
	}
	return true
}

// DefaultBranchOf returns origin/HEAD's branch name, falling back to "main".
func DefaultBranchOf(repo string) string {
	out := Git(repo, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	line := out.Line()
	if out.OK() && strings.HasPrefix(line, "origin/") && len(line) > len("origin/") {
		return strings.TrimPrefix(line, "origin/")
	}
	return "main"
}

// InstallGuards installs the commit guard hook in the base clone and every submodule, and
// in each submodule that shows up later. In a filled workspace it does so for every project.
func (w *AgentWorktrees) InstallGuards() {
	for _, list := range w.wrappers() {
		list.installGuards()
	}
}

// GuardOthers installs the commit guard in what showed up in the other projects' checkouts since. Nothing else reads
// their lists while the agents work.
func (w *AgentWorktrees) GuardOthers() {
	for _, list := range w.wrappers()[1:] {
		list.guardNew()
	}
}

// DirOf returns the base clone directory for repo.
func (w *AgentWorktrees) DirOf(repo Repo) string {
	if repo.Wrapper() {
		return w.base
	}
	return filepath.Join(w.base, repo.Path)
}

// Ensure creates agentID's wrapper worktree on wrapperBranch and detached submodule
// worktrees from the base clone. Idempotent: existing worktrees are left untouched, but one whose
// checkout was cut off is completed.
func (w *AgentWorktrees) Ensure(agentID, wrapperBranch string) (string, error) {
	return w.ensureUntil(agentID, wrapperBranch, time.Time{})
}

// ensureUntil is Ensure whose fetches end at the time until; the zero time is no limit.
func (w *AgentWorktrees) ensureUntil(agentID, wrapperBranch string, until time.Time) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.until = until
	if err := requireValidAgentID(agentID); err != nil {
		return "", err
	}
	if err := w.requireBranch(wrapperBranch); err != nil {
		return "", err
	}
	repos := w.Repositories()
	wrapper := repos[0]
	if wrapperBranch == wrapper.DefaultBranch {
		return "", newAgentWorktreeError(http.StatusBadRequest,
			"wrapperBranch must not be the default branch '"+wrapper.DefaultBranch+"'")
	}
	agentDir := filepath.Join(w.agentsRoot, agentID)
	dir := filepath.Join(agentDir, w.wrapperName)
	if err := os.MkdirAll(w.agentsRoot, 0o755); err != nil {
		return "", err
	}
	if isSymlink(agentDir) || isSymlink(dir) {
		return "", newAgentWorktreeError(http.StatusConflict, "the agent's directory is a symbolic link")
	}
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		return "", err
	}
	w.dropScaffold(w.base, dir, wrapper)
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		if err := w.addWrapper(dir, wrapperBranch, wrapper); err != nil {
			return "", err
		}
	} else if err := w.completeWorktree(dir, wrapper); err != nil {
		return "", newAgentWorktreeError(http.StatusConflict,
			"the wrapper worktree was cut off while it was made, and it could not be completed: "+err.Error())
	}
	for _, repo := range repos[1:] {
		w.addSubmodule(dir, repo)
	}
	return dir, nil
}

// completeWorktree completes repo's worktree at dir if git worktree add was cut off.
func (w *AgentWorktrees) completeWorktree(dir string, repo Repo) error {
	if !neverCheckedOut(dir) {
		return nil
	}
	did, err := completeCheckout(dir, scratchOf(w.base), "", time.Time{}, func(commit string) { w.fetchMissing(repo, commit) })
	if err != nil {
		return err
	}
	w.logger.Warn("a worktree that was cut off is completed", "reason", daemonlog.Killed, "repository", repo.Name, "path", repo.Path, "target", dir, "err", did)
	return nil
}

// dropScaffold is the function of that name, with a log.
func (w *AgentWorktrees) dropScaffold(repository, target string, repo Repo) {
	if dropped, err := dropScaffold(repository, target); err != nil {
		w.logger.Warn("could not remove a worktree that was cut off", "reason", daemonlog.Killed, "repository", repo.Name, "path", repo.Path, "target", target, "err", err)
	} else if dropped {
		w.logger.Warn("a worktree that was cut off before it had a commit is made again", "reason", daemonlog.Killed, "repository", repo.Name, "path", repo.Path, "target", target)
	}
}

func (w *AgentWorktrees) addWrapper(dir, wrapperBranch string, wrapper Repo) error {
	Git(w.base, "worktree", "prune")
	if tampered := GitConfigViolations(w.base, wrapper.OriginURL); len(tampered) == 0 {
		GitNetworkTimeout(w.base, WorkspaceCredential(), timeLeft(w.until),
			"fetch", "--no-recurse-submodules", "--quiet", "origin",
			"+refs/heads/"+wrapperBranch+":refs/remotes/origin/"+wrapperBranch)
	} else {
		w.logger.Warn("not fetching branch: base clone config tampered", "branch", wrapperBranch, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
	}
	var added GitOut
	switch {
	case HasRef(w.base, "refs/heads/"+wrapperBranch):
		w.fetchMissing(wrapper, "refs/heads/"+wrapperBranch)
		added = Git(w.base, "worktree", "add", dir, wrapperBranch)
	case HasRef(w.base, "refs/remotes/origin/"+wrapperBranch):
		w.fetchMissing(wrapper, "refs/remotes/origin/"+wrapperBranch)
		added = Git(w.base, "worktree", "add", "--track", "-b", wrapperBranch, dir, "origin/"+wrapperBranch)
	default:
		w.fetchMissing(wrapper, startPointFor(w.base, wrapper))
		added = Git(w.base, "worktree", "add", "--no-track", "-b", wrapperBranch, dir, startPointFor(w.base, wrapper))
	}
	if !added.OK() {
		return newAgentWorktreeError(http.StatusConflict,
			"could not create the wrapper worktree on "+wrapperBranch+": "+added.Message())
	}
	return nil
}

func (w *AgentWorktrees) addSubmodule(wrapperDir string, repo Repo) {
	target := filepath.Join(wrapperDir, repo.Path)
	w.dropScaffold(w.DirOf(repo), target, repo)
	if _, err := os.Stat(filepath.Join(target, ".git")); err == nil {
		if err := w.completeWorktree(target, repo); err != nil {
			w.logger.Warn("could not complete a worktree that was cut off", "reason", daemonlog.GitFailed, "repository", repo.Name, "path", repo.Path, "target", target, "err", err)
		}
		return
	}
	if !isDirEmpty(target) {
		w.logger.Debug("no worktree for submodule: not an empty gitlink directory", "repository", repo.Name, "path", repo.Path, "target", target)
		return
	}
	repository := w.DirOf(repo)
	Git(repository, "worktree", "prune")
	start := startPointFor(repository, repo)
	w.fetchMissing(repo, start)
	added := Git(repository, "worktree", "add", "--detach", target, start)
	if !added.OK() {
		w.logger.Warn("no worktree for submodule", "reason", gitReason(added), "repository", repo.Name, "path", repo.Path, "target", target, "err", added.Message())
	}
}

// missingPerFetch bounds the objects one fetch names on its command line.
const missingPerFetch = 2000

// fetchMissing fetches the file contents of commit that repo's clone does not hold
// (PartialCloneFilter). A checkout would ask for them itself, but it runs with no
// credential, as it can run programs that the clone's config names (qits-4792). What
// cannot be fetched is a warning: the checkout then says what it misses.
func (w *AgentWorktrees) fetchMissing(repo Repo, commit string) {
	repository := w.DirOf(repo)
	listed := GitRunWithLimit(repository, nil, DefaultGitExecTimeout, 0,
		"rev-list", "--objects", "--no-walk", "--missing=print", commit, "--")
	var missing []string
	for line := range strings.Lines(listed.Stdout) {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "?"); ok {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return
	}
	if tampered := GitConfigViolations(repository, repo.OriginURL); len(tampered) > 0 {
		w.logger.Warn("not fetching missing file contents: clone config tampered", "repository", repo.Name, "path", repo.Path, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
		return
	}
	for ids := range slices.Chunk(missing, missingPerFetch) {
		// As git does for a fetch of its own: told of the commits here, the git host takes
		// their contents for held and sends nothing.
		args := append([]string{"-c", "fetch.negotiationAlgorithm=noop", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no",
			PartialCloneFilter, "origin"}, ids...)
		if fetched := GitNetworkTimeout(repository, WorkspaceCredential(), timeLeft(w.until), args...); !fetched.OK() {
			w.logger.Warn("could not fetch missing file contents", "reason", gitReason(fetched), "repository", repo.Name, "path", repo.Path, "err", fetched.Message())
			return
		}
	}
}

func startPointFor(repository string, repo Repo) string {
	remote := "refs/remotes/origin/" + repo.DefaultBranch
	if HasRef(repository, remote) {
		return remote
	}
	return "HEAD"
}

// Status returns the current RepoState for every materialized repository in agentID's worktree.
func (w *AgentWorktrees) Status(agentID string) []RepoState {
	dir, err := w.WrapperDir(agentID)
	if err != nil {
		return []RepoState{}
	}
	out := []RepoState{}
	for _, repo := range w.Repositories() {
		wt := dir
		if !repo.Wrapper() {
			wt = filepath.Join(dir, repo.Path)
		}
		if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
			continue
		}
		state := repoWorktreeState(repo, wt)
		if w.other {
			state.ProjectSlug = w.project
		}
		out = append(out, state)
	}
	return out
}

func repoWorktreeState(repo Repo, worktree string, statusArgs ...string) RepoState {
	status := Git(worktree, append([]string{"--no-optional-locks", "status", "--porcelain=v2", "--branch", "--ignore-submodules=all"}, statusArgs...)...)
	var branch *string
	head := ""
	dirty := false
	for _, line := range strings.Split(status.Stdout, "\n") {
		if strings.HasPrefix(line, "# branch.oid ") {
			head = strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
		} else if strings.HasPrefix(line, "# branch.head ") {
			name := strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			if name != "(detached)" {
				b := name
				branch = &b
			}
		} else if !isJavaBlank(line) && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "! ") {
			dirty = true
		}
	}
	if head == "(initial)" {
		head = ""
	}
	counted := Git(worktree, NotOnOriginArgsFor("HEAD")...)
	unpushed := parseGitCount(counted)
	inRelease, unread := 0, ""
	if err := unusable(worktree); err != nil {
		unread = err.Error() // git answers for the repository above it
	} else if !status.OK() {
		unread = gitsWord(status.Stderr)
	} else if head != "" && !counted.OK() {
		unread = gitsWord(counted.Stderr)
	}
	if head != "" {
		inRelease = max(0, notOnDefaultCount(repo, worktree)-unpushed)
	}
	pushed := false
	if branch != nil {
		remote := Git(worktree, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+*branch)
		pushed = remote.OK() && remote.Line() == head
	}
	return RepoState{
		Repository:       repo.Name,
		Path:             repo.Path,
		Branch:           branch,
		Head:             head,
		Dirty:            dirty,
		UnpushedCommits:  unpushed,
		InReleaseCommits: inRelease,
		Pushed:           pushed,
		unread:           unread,
		ignored:          ignoredDirs(status.Stdout),
	}
}

// statesOf is repoWorktreeState of the checkouts of repos in dir, by their directories, several at once: that is most of
// the time that a cleanup check takes.
func statesOf(dir string, repos []Repo) map[string]RepoState {
	var mu sync.Mutex
	var wg sync.WaitGroup
	states, slots := map[string]RepoState{}, make(chan struct{}, looksAtOnce)
	for _, repo := range repos {
		wt := filepath.Join(dir, repo.Path)
		if !hasGit(wt) {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			state := repoWorktreeState(repo, wt, "--ignored=matching")
			mu.Lock()
			defer mu.Unlock()
			states[wt] = state
		})
	}
	wg.Wait()
	return states
}

// NotOnOriginArgsFor returns `rev-list --count <commit> --not --remotes=origin --glob=refs/origin-tags/*`.
func NotOnOriginArgsFor(commit string) []string {
	args := make([]string, 0, 3+len(NotOnOriginArgs))
	args = append(args, "rev-list", "--count", commit)
	args = append(args, NotOnOriginArgs...)
	return args
}

func notOnDefaultCount(repo Repo, worktree string) int {
	mainRef := "refs/remotes/origin/" + repo.DefaultBranch
	var out GitOut
	if HasRef(worktree, mainRef) {
		out = Git(worktree, "rev-list", "--count", "HEAD", "--not", mainRef)
	} else {
		out = Git(worktree, "rev-list", "--count", "HEAD")
	}
	if !out.OK() {
		return 1
	}
	n, err := strconv.Atoi(out.Line())
	if err != nil {
		return 1
	}
	return n
}

func parseGitCount(out GitOut) int {
	if !out.OK() {
		return 0
	}
	n, err := strconv.Atoi(out.Line())
	if err != nil {
		return 0
	}
	return n
}

// CleanupCheck inspects uncommitted changes, unpushed commits, and in-release commits
// across every repository in agentID's worktree, refreshing origin best-effort when commits
// sit off the default branch. It looks at every checkout the agent has, also at those that the base clone's list
// lacks, and at all refs of the clones that go with the worktree. What it cannot read is dirty, with the reason:
// nobody can tell that nothing is lost there.
func (w *AgentWorktrees) CleanupCheck(agentID string) CleanupCheck {
	check, _ := w.cleanupCheck(agentID, w.Repositories(), w.beside(agentID), time.Now().Add(askOrigins))
	return check
}

// beside lists the directories next to agentID's wrapper worktree: they go with the agent too.
func (w *AgentWorktrees) beside(agentID string) []string {
	dir, err := w.AgentDir(agentID)
	if err != nil {
		return nil
	}
	var dirs []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() && e.Name() != w.wrapperName {
			dirs = append(dirs, filepath.Join(dir, e.Name()))
		}
	}
	return dirs
}

// cleanupCheck is CleanupCheck with the repositories that the base clone has, none when it is gone, and with the
// directories beside the wrapper worktree in which clones are looked for. It ends its fetches at the time until, and lists the git directories it looked at.
func (w *AgentWorktrees) cleanupCheck(agentID string, repos []Repo, beside []string, until time.Time) (CleanupCheck, map[string]bool) {
	seen := map[string]bool{} // git directories
	dirty := []string{}
	unpushed := []Leftover{}
	inRelease := []Leftover{}
	dir, err := w.WrapperDir(agentID)
	if err != nil {
		return CleanupCheck{Dirty: dirty, Unpushed: unpushed, InRelease: inRelease}, seen
	}
	unread := []string{}
	cannotRead := func(path, why, how string) {
		if text := notRead(path, why+"; "+how); !slices.Contains(unread, text) {
			unread = append(unread, text)
		}
	}
	// own adds what is only in a clone of the agent's own.
	own := func(name, path, gitDir, how string) bool {
		seen[gitDir] = true
		left, asked, err := w.unheld(name, gitDir, until)
		if err != nil {
			cannotRead(path, err.Error(), how)
		}
		for _, l := range left {
			if !asked {
				l.Repository += " (its origin could not be asked)"
			}
			unpushed = append(unpushed, l)
		}
		return err == nil && len(left) == 0
	}
	ignored := []string{}
	var states map[string]RepoState // by directory, those that are read already
	look := func(repo Repo, listed, submodule bool) {
		wt := filepath.Join(dir, repo.Path)
		if !hasGit(wt) {
			return
		}
		gitDir := namedGitDir(wt)
		seen[gitDir] = true
		if ownClone(gitDir) && !isThere(gitDir, "index") && w.nothingIn(wt, until) {
			return
		}
		st, known := states[wt]
		if !known {
			st = repoWorktreeState(repo, wt, "--ignored=matching")
		}
		if st.unread != "" {
			cannotRead(repo.Path, st.unread, way(wt))
			return
		}
		for _, sub := range st.ignored {
			ignored = append(ignored, filepath.Join(wt, sub))
		}
		if ownClone(gitDir) {
			if own(st.Repository, repo.Path, gitDir, way(wt)) {
				st.InReleaseCommits += st.UnpushedCommits // held by a tag
			}
			st.UnpushedCommits = 0
			if st.InReleaseCommits > 0 && recordedIn(wt, st.Head) {
				st.InReleaseCommits = 0
			} else if submodule && st.InReleaseCommits > 0 && w.refreshOrigin(repo, wt, V(st.Branch), until) {
				st.InReleaseCommits = notOnDefaultCount(repo, wt)
			}
		} else if listed && st.UnpushedCommits+st.InReleaseCommits > 0 && w.refreshOrigin(repo, w.DirOf(repo), V(st.Branch), until) {
			st = repoWorktreeState(repo, wt)
		}
		if left := leftBehind(gitDir); len(left) > 0 && !ownClone(gitDir) {
			unpushed = append(unpushed, Leftover{Repository: st.Repository, Branch: S(inReflog), Commits: int64(len(left))})
		}
		if st.Dirty && ownClone(gitDir) && !isThere(gitDir, "index") {
			st.Repository += " (git was killed while it made this checkout; delete " + wt + " if no file there was edited)"
		}
		if st.Dirty {
			dirty = append(dirty, st.Repository)
		}
		if st.UnpushedCommits > 0 {
			unpushed = append(unpushed, Leftover{
				Repository: st.Repository,
				Branch:     st.Branch,
				Commits:    int64(st.UnpushedCommits),
			})
		}
		if submodule && st.InReleaseCommits > 0 {
			inRelease = append(inRelease, Leftover{
				Repository: st.Repository,
				Branch:     st.Branch,
				Commits:    int64(st.InReleaseCommits),
			})
		}
	}
	states = statesOf(dir, repos)
	for _, repo := range repos {
		look(repo, true, true)
	}
	if len(repos) == 0 {
		look(Repo{Name: w.wrapperName, DefaultBranch: "main"}, false, true)
	}
	has, broken := submodulePaths(dir)
	for _, path := range has {
		if !slices.ContainsFunc(repos, func(r Repo) bool { return r.Path == path }) {
			look(describeRepo(dir, path, w.wrapperName), false, true)
		}
	}
	for _, b := range broken {
		if wt := filepath.Join(dir, b.path); b.path == "" || !w.nothingIn(wt, until) {
			cannotRead(b.path, b.why, way(wt))
		}
		seen[namedGitDir(filepath.Join(dir, b.path))] = true
	}
	// What else is in the agent's directory goes too, beside the wrapper and below what git ignores.
	ignored = append(ignored, beside...)
	clones, all := checkoutsBelow(ignored, maxLookedInto, time.Now().Add(lookForClones))
	if !all {
		w.logger.Warn("not every ignored directory of an agent could be searched for clones; it is not known whether one is left in them",
			"reason", daemonlog.Timeout, "agentId", agentID)
	}
	for _, clone := range clones {
		// Packages can bring a .git that names nothing.
		if path, err := filepath.Rel(dir, clone); err == nil && isThere(namedGitDir(clone)) && !seen[namedGitDir(clone)] {
			look(Repo{Path: path, Name: path, DefaultBranch: DefaultBranchOf(clone)}, false, false)
		}
	}
	// Clones without a checkout, after a git submodule deinit for example.
	for _, path := range append([]string{""}, append(has, clones...)...) {
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		for _, gitDir := range clonesBelow(namedGitDir(path)) {
			if name := without(Basename(repoOriginURL(gitDir)), gitDir); !seen[gitDir] {
				own(name, name, gitDir, "repair it, or delete it if nothing in it is needed")
			}
		}
	}
	slices.Sort(unread)
	return CleanupCheck{Dirty: append(dirty, unread...), Unpushed: unpushed, InRelease: inRelease}, seen
}

// refreshOrigin fetches repo's default branch, tags and branch into repository, until the time until. The guard does not
// look at the configs of submodules, so git must not fetch those.
func (w *AgentWorktrees) refreshOrigin(repo Repo, repository, branch string, until time.Time) bool {
	if tampered := GitConfigViolations(repository, repo.OriginURL); len(tampered) > 0 {
		w.logger.Warn("not fetching repo: config tampered", "repository", repo.Name, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
		return false
	}
	fetched := GitNetworkTimeout(repository, WorkspaceCredential(), timeLeft(until),
		"fetch", "--no-recurse-submodules", "--quiet", "origin",
		"+refs/heads/"+repo.DefaultBranch+":refs/remotes/origin/"+repo.DefaultBranch,
		OriginTagsRefspec).OK()
	if branch != "" && branch != repo.DefaultBranch {
		if GitNetworkTimeout(repository, WorkspaceCredential(), timeLeft(until),
			"fetch", "--no-recurse-submodules", "--quiet", "origin",
			"+refs/heads/"+branch+":refs/remotes/origin/"+branch).OK() {
			fetched = true
		}
	}
	return fetched
}

// Remove deletes agentID's submodule worktrees, wrapper worktree, local branches,
// and agent directory.
func (w *AgentWorktrees) Remove(agentID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	agentDir, err := w.AgentDir(agentID)
	if err != nil {
		return err
	}
	w.removeWorktrees(filepath.Join(agentDir, w.wrapperName))
	return os.RemoveAll(agentDir)
}

// removeOther deletes agentID's worktrees of another project, and nothing else of the agent.
func (w *AgentWorktrees) removeOther(agentID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	dir, err := w.WrapperDir(agentID)
	if err != nil {
		return err
	}
	w.removeWorktrees(dir)
	return os.RemoveAll(dir)
}

// removeWorktrees takes the worktrees at and below dir out of the base clone, with their branches.
func (w *AgentWorktrees) removeWorktrees(dir string) {
	repos := w.Repositories()
	sort.Slice(repos, func(i, j int) bool {
		di := 0
		if repos[i].Path != "" {
			di = len(strings.Split(repos[i].Path, "/"))
		}
		dj := 0
		if repos[j].Path != "" {
			dj = len(strings.Split(repos[j].Path, "/"))
		}
		return di > dj
	})
	for _, repo := range repos {
		wt := dir
		if !repo.Wrapper() {
			wt = filepath.Join(dir, repo.Path)
		}
		repository := w.DirOf(repo)
		if _, err := os.Stat(filepath.Join(wt, ".git")); err == nil {
			branch := GitOut{Exit: 1}
			if !ownClone(gitDirOf(wt)) { // the base clone can have a branch of that name, with other work
				branch = Git(wt, "symbolic-ref", "--quiet", "--short", "HEAD")
			}
			if removed := Git(repository, "worktree", "remove", "--force", wt); !removed.OK() {
				_ = os.RemoveAll(wt)
			}
			if branch.OK() && branch.Line() != "" && branch.Line() != repo.DefaultBranch {
				Git(repository, "branch", "-D", branch.Line())
			}
		}
		Git(repository, "worktree", "prune")
	}
}

// RemoveAgentDirOnly deletes only a standing agent's metadata directory, never the base clone.
func (w *AgentWorktrees) RemoveAgentDirOnly(agentID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	agentDir, err := w.AgentDir(agentID)
	if err != nil {
		return err
	}
	return os.RemoveAll(agentDir)
}

// Marker returns a cheap SHA-256 fingerprint of agentID's wrapper worktree git status.
func (w *AgentWorktrees) Marker(agentID string) string {
	dir, err := w.WrapperDir(agentID)
	if err != nil {
		return ""
	}
	return w.MarkerFor(dir)
}

// MarkerFor returns a cheap SHA-256 fingerprint of dir's git status.
func (w *AgentWorktrees) MarkerFor(dir string) string {
	status := Git(dir, "--no-optional-locks", "status", "--porcelain=v2", "--branch", "-uall")
	sum := sha256.Sum256([]byte(status.Stdout))
	return hex.EncodeToString(sum[:])
}

// HasRef reports whether ref exists in repository.
func HasRef(repository, ref string) bool {
	return Git(repository, "rev-parse", "--verify", "--quiet", ref).OK()
}

func requireValidAgentID(agentID string) error {
	if !ValidAgentID(agentID) {
		return newAgentWorktreeError(http.StatusBadRequest, fmt.Sprintf("Invalid agentId: %s", agentID))
	}
	return nil
}

func (w *AgentWorktrees) requireBranch(branch string) error {
	if isJavaBlank(branch) || strings.HasPrefix(branch, "-") ||
		!Git(w.base, "check-ref-format", "--branch", branch).OK() {
		return newAgentWorktreeError(http.StatusBadRequest, fmt.Sprintf("Invalid wrapperBranch: %s", branch))
	}
	return nil
}

func isDirEmpty(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}
