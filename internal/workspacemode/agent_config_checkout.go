package workspacemode

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

const (
	// DefaultAgentConfigRoot is the default root holding per-agent config checkouts.
	DefaultAgentConfigRoot = "/workspace/agent-config"
	// AgentConfigRepository is the platform repository name for per-agent config.
	AgentConfigRepository = "qits-agent-config"
)

// AgentConfigSyncedPaths are the only paths ever committed from an agent config checkout.
var AgentConfigSyncedPaths = []string{"memory", "skills", "settings.json"}

var (
	agentIDPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	repositoryPathPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}/[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	qualifiedIDPattern    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)
)

// ValidAgentID reports whether agentId matches AgentWorktrees.AGENT_ID.
func ValidAgentID(agentID string) bool {
	return agentIDPattern.MatchString(agentID)
}

// ValidRepositoryPath reports whether path is a safe "<projectId>/<repoName>" two-segment path.
func ValidRepositoryPath(path string) bool {
	return repositoryPathPattern.MatchString(path)
}

// QualifiedWorkID reports whether workRef matches "<project>-<number>".
func QualifiedWorkID(workRef string) bool {
	return qualifiedIDPattern.MatchString(workRef)
}

// readableWorkIDPattern is QualifiedWorkID's, for the project slugs with a hyphen too.
var readableWorkIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*-[0-9]+$`)

// workQualifiedIDOf is the readable id of an agent's work item: the entityId its start gave, or the
// workId when that is one already. Nil without a work item, and never a UUID, which the host may
// have sent for either.
func workQualifiedIDOf(workID, entityID string) *string {
	if isJavaBlank(workID) {
		return nil
	}
	for _, id := range []string{entityID, workID} {
		if readableWorkIDPattern.MatchString(id) && uuid.Validate(id) != nil {
			return &id
		}
	}
	return nil
}

// AgentConfigCommitMessage formats the commit subject for an agent config sync commit.
func AgentConfigCommitMessage(workRef, agentID string) string {
	if QualifiedWorkID(workRef) {
		return "chore(" + workRef + "): agent memories, skills and plugins"
	}
	return "chore(agent-config): " + agentID
}

// AgentConfig identifies the agent-config repository row and "<projectId>/<repoName>" path.
type AgentConfig struct {
	RepositoryID   string
	RepositoryPath string
}

// RepositoryName returns the last segment of RepositoryPath.
func (c AgentConfig) RepositoryName() string {
	if idx := strings.LastIndexByte(c.RepositoryPath, '/'); idx >= 0 {
		return c.RepositoryPath[idx+1:]
	}
	return c.RepositoryPath
}

type rememberedAgentConfig struct {
	config     AgentConfig
	branch     string
	credential map[string]string
	identity   map[string]string
	message    string
}

// AgentConfigCheckout manages each agent's separate git-dir/work-tree checkout of qits-agent-config
// at <root>/<agentId>/{git,tree}. The work tree never contains a .git directory.
type AgentConfigCheckout struct {
	root    string
	gitBase string
	emit    func(Message)
	logger  *slog.Logger
	// projectID and projectSlug are the workspace's own project.
	projectID, projectSlug string

	mu         sync.Mutex
	remembered map[string]rememberedAgentConfig
	locks      map[string]*sync.Mutex
	closed     bool
	bgCh       chan string
	bgDone     chan struct{}
}

// NewAgentConfigCheckout constructs an AgentConfigCheckout rooted at root using gitBase.
func NewAgentConfigCheckout(root, gitBase string, emit func(Message)) *AgentConfigCheckout {
	trimmed := ""
	if !isJavaBlank(gitBase) {
		trimmed = TrimTrailingSlash(strings.TrimSpace(gitBase))
	}
	if emit == nil {
		emit = func(Message) {}
	}
	c := &AgentConfigCheckout{
		root:       root,
		gitBase:    trimmed,
		emit:       emit,
		logger:     slog.Default(),
		remembered: map[string]rememberedAgentConfig{},
		locks:      map[string]*sync.Mutex{},
		bgCh:       make(chan string, 64),
		bgDone:     make(chan struct{}),
	}
	go c.backgroundLoop()
	return c
}

// SetLogger overrides the logger used by checkout operations.
func (c *AgentConfigCheckout) SetLogger(logger *slog.Logger) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if logger != nil {
		c.logger = logger
	}
}

func (c *AgentConfigCheckout) getLogger() *slog.Logger {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logger
}

func (c *AgentConfigCheckout) agentDir(agentID string) (string, error) {
	if !ValidAgentID(agentID) {
		return "", fmt.Errorf("invalid agentId: %s", agentID)
	}
	return filepath.Join(c.root, agentID), nil
}

func (c *AgentConfigCheckout) gitDir(agentID string) string {
	return filepath.Join(c.root, agentID, "git")
}

func (c *AgentConfigCheckout) treeDir(agentID string) string {
	return filepath.Join(c.root, agentID, "tree")
}

func (c *AgentConfigCheckout) lockFor(agentID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	l, ok := c.locks[agentID]
	if !ok {
		l = &sync.Mutex{}
		c.locks[agentID] = l
	}
	return l
}

func (c *AgentConfigCheckout) setRemembered(agentID string, r rememberedAgentConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remembered[agentID] = r
}

func (c *AgentConfigCheckout) getRemembered(agentID string) (rememberedAgentConfig, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.remembered[agentID]
	return r, ok
}

func (c *AgentConfigCheckout) deleteRemembered(agentID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.remembered, agentID)
}

// Tree returns the agent's work tree path if a valid non-symlink checkout exists.
func (c *AgentConfigCheckout) Tree(agentID string) (string, bool) {
	if !ValidAgentID(agentID) {
		return "", false
	}
	agentDir := filepath.Join(c.root, agentID)
	if isSymlink(agentDir) {
		return "", false
	}
	if !isRealDir(c.gitDir(agentID)) || !isRealDir(c.treeDir(agentID)) {
		return "", false
	}
	return c.treeDir(agentID), true
}

// Ensure creates the agent's checkout if absent and remembers its sync metadata.
// Existing checkouts are returned as-is without resetting local uncommitted memories.
func (c *AgentConfigCheckout) Ensure(agentID, wrapperBranch string, config AgentConfig, env map[string]string, workRef string) (string, bool) {
	if !ValidAgentID(agentID) || !ValidRepositoryPath(config.RepositoryPath) {
		c.getLogger().Warn("no agent config checkout for invalid input", "reason", daemonlog.InvalidInput, "agentId", agentID, "path", config.RepositoryPath)
		return "", false
	}
	cred := map[string]string{}
	if env != nil {
		if tok := env["QITS_TOKEN"]; !isJavaBlank(tok) {
			cred["QITS_TOKEN"] = tok
		}
	}
	c.setRemembered(agentID, rememberedAgentConfig{
		config:     config,
		branch:     wrapperBranch,
		credential: cred,
		identity:   OnlyEnv(env, GitIdentity),
		message:    AgentConfigCommitMessage(workRef, agentID),
	})

	mu := c.lockFor(agentID)
	mu.Lock()
	defer mu.Unlock()

	if pathExistsNoFollow(c.gitDir(agentID)) {
		return c.Tree(agentID)
	}
	if c.gitBase == "" {
		c.getLogger().Warn("no git base URL configured; skipping agent config checkout", "reason", daemonlog.NotConfigured, "agentId", agentID, "repository", AgentConfigRepository)
		return "", false
	}
	if failure := c.checkout(agentID, wrapperBranch, c.repoURL(config), cred); failure != "" {
		c.getLogger().Warn("could not check out agent config repository", "reason", daemonlog.GitFailed, "agentId", agentID, "repository", AgentConfigRepository, "branch", wrapperBranch, "err", failure)
		_ = os.RemoveAll(filepath.Join(c.root, agentID))
		return "", false
	}
	return c.Tree(agentID)
}

func (c *AgentConfigCheckout) checkout(agentID, branch, repoURL string, cred map[string]string) string {
	agentDir := filepath.Join(c.root, agentID)
	gitDir := c.gitDir(agentID)
	treeDir := c.treeDir(agentID)
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		return err.Error()
	}
	cloned := GitNetwork(agentDir, cred, "clone", "--quiet", "--bare", repoURL, gitDir)
	if !cloned.OK() {
		return cloned.Message()
	}
	for _, kv := range [][2]string{
		{"core.bare", "false"},
		{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
	} {
		if set := Git(agentDir, "--git-dir="+gitDir, "config", kv[0], kv[1]); !set.OK() {
			return set.Message()
		}
	}
	fetched := GitNetwork(agentDir, cred, "--git-dir="+gitDir, "fetch", "--quiet", "origin")
	if !fetched.OK() {
		return fetched.Message()
	}
	var checkedOut GitOut
	if hasGitRef(gitDir, "refs/remotes/origin/"+branch) {
		checkedOut = c.inTree(agentID, nil, "checkout", "--quiet", "-B", branch, "origin/"+branch)
	} else if hasGitRef(gitDir, "refs/remotes/origin/main") {
		checkedOut = c.inTree(agentID, nil, "checkout", "--quiet", "--no-track", "-B", branch, "origin/main")
	} else {
		checkedOut = c.inTree(agentID, nil, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	}
	if !checkedOut.OK() {
		return checkedOut.Message()
	}
	return ""
}

func (c *AgentConfigCheckout) repoURL(config AgentConfig) string {
	return c.gitBase + "/" + config.RepositoryPath
}

// Sync commits the three synced paths (if changed) and pushes the branch if ahead of origin.
func (c *AgentConfigCheckout) Sync(agentID string) {
	if !ValidAgentID(agentID) {
		return
	}
	agent, ok := c.getRemembered(agentID)
	if !ok {
		c.getLogger().Debug("no agent config remembered; nothing to sync", "agentId", agentID)
		return
	}
	mu := c.lockFor(agentID)
	mu.Lock()
	defer mu.Unlock()
	if _, ok := c.Tree(agentID); !ok {
		return
	}
	c.commit(agentID, agent)
	c.push(agentID, agent)
}

// SyncLater schedules Sync on the background worker goroutine.
func (c *AgentConfigCheckout) SyncLater(agentID string) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}
	select {
	case c.bgCh <- agentID:
	default:
		// If channel is full, run synchronously on a helper check only? Drop gracefully to avoid blocking hook.
		c.getLogger().Warn("agent config sync queue full; dropping request", "reason", daemonlog.QueueFull, "agentId", agentID)
	}
}

func (c *AgentConfigCheckout) backgroundLoop() {
	defer close(c.bgDone)
	for agentID := range c.bgCh {
		c.Sync(agentID)
	}
}

func (c *AgentConfigCheckout) commit(agentID string, agent rememberedAgentConfig) {
	paths := c.presentSyncedPaths(agentID)
	if len(paths) == 0 {
		return
	}
	addArgs := append([]string{"add", "-A", "--"}, paths...)
	if added := c.inTree(agentID, nil, addArgs...); !added.OK() {
		c.getLogger().Warn("staging agent config failed", "reason", gitReason(added), "agentId", agentID, "err", added.Message())
		return
	}
	if c.inTree(agentID, nil, "diff", "--cached", "--quiet").Exit != 1 {
		return
	}
	name := resolveIdentity(agent.identity, "GIT_AUTHOR_NAME", "qits workspace daemon")
	email := resolveIdentity(agent.identity, "GIT_AUTHOR_EMAIL", "workspace-daemon@qits.invalid")
	committed := c.inTree(
		agentID,
		agent.identity,
		"-c", "user.name="+name,
		"-c", "user.email="+email,
		"-c", "commit.gpgsign=false",
		"commit", "--quiet", "-m", agent.message,
	)
	if !committed.OK() {
		c.getLogger().Warn("committing agent config failed", "reason", gitReason(committed), "agentId", agentID, "err", committed.Message())
	}
}

func (c *AgentConfigCheckout) push(agentID string, agent rememberedAgentConfig) {
	if c.ahead(agentID, agent.branch) == 0 {
		return
	}
	gitDir := c.gitDir(agentID)
	if tampered := GitConfigViolations(gitDir, c.repoURL(agent.config)); len(tampered) > 0 {
		c.getLogger().Warn("refusing to push tampered agent config checkout", "agentId", agentID, "reason", daemonlog.GitConfigTampered, "configKeys", gitConfigKeyNames(tampered))
		return
	}
	ref := "refs/heads/" + agent.branch
	agentDir := filepath.Join(c.root, agentID)
	pushed := GitNetwork(agentDir, agent.credential, "--git-dir="+gitDir, "push", "--no-recurse-submodules", "--quiet", "origin", ref+":"+ref)
	if !pushed.OK() {
		c.getLogger().Info("pushing agent config failed", "reason", gitReason(pushed), "agentId", agentID, "err", pushed.Message())
		return
	}
	sha := Git(agentDir, "--git-dir="+gitDir, "rev-parse", ref)
	c.emit(AgentBranchPushed{
		AgentID:     S(agentID),
		Repository:  S(agent.config.RepositoryName()),
		Branch:      S(agent.branch),
		SHA:         S(sha.Line()),
		ProjectSlug: c.slugOf(agent.config),
	})
}

// SetProject says which project the workspace is of. Its slug goes with the pushes to that project.
func (c *AgentConfigCheckout) SetProject(id, slug string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.projectID, c.projectSlug = id, slug
}

// slugOf is the slug of the project that has the repository, nil when it is not the workspace's own.
func (c *AgentConfigCheckout) slugOf(config AgentConfig) *string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, _, _ := strings.Cut(config.RepositoryPath, "/"); id != c.projectID {
		return nil
	}
	return optStrPtr(c.projectSlug)
}

// Dirty reports whether the agent config checkout has uncommitted changes under SyncedPaths
// or local commits not yet on any origin/* ref.
func (c *AgentConfigCheckout) Dirty(agentID string) bool {
	if _, ok := c.Tree(agentID); !ok {
		return false
	}
	mu := c.lockFor(agentID)
	mu.Lock()
	defer mu.Unlock()
	args := append([]string{"--no-optional-locks", "status", "--porcelain", "-uall", "--"}, AgentConfigSyncedPaths...)
	out := c.inTree(agentID, nil, args...)
	if out.OK() && !isJavaBlank(out.Stdout) {
		return true
	}
	head := c.inTree(agentID, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	return head.OK() && c.ahead(agentID, head.Line()) > 0
}

// Remove deletes the agent's checkout directory and forgets its remembered sync state.
func (c *AgentConfigCheckout) Remove(agentID string) {
	if !ValidAgentID(agentID) {
		return
	}
	mu := c.lockFor(agentID)
	mu.Lock()
	defer mu.Unlock()
	_ = os.RemoveAll(filepath.Join(c.root, agentID))
	c.deleteRemembered(agentID)
}

// Close stops accepting SyncLater requests and waits up to 2s for background syncs to finish.
func (c *AgentConfigCheckout) Close() {
	c.CloseWithGrace(2 * time.Second)
}

// CloseWithGrace stops accepting SyncLater requests and waits up to grace for completion.
func (c *AgentConfigCheckout) CloseWithGrace(grace time.Duration) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	close(c.bgCh)
	c.mu.Unlock()

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-c.bgDone:
	case <-timer.C:
	}
}

func (c *AgentConfigCheckout) ahead(agentID, branch string) int {
	out := c.inTree(agentID, nil, "rev-list", "--count", "refs/heads/"+branch, "--not", "--remotes=origin")
	if !out.OK() {
		return 0
	}
	n, err := strconv.Atoi(out.Line())
	if err != nil {
		return 0
	}
	return n
}

func (c *AgentConfigCheckout) presentSyncedPaths(agentID string) []string {
	treeDir := c.treeDir(agentID)
	var out []string
	for _, p := range AgentConfigSyncedPaths {
		if pathExistsNoFollow(filepath.Join(treeDir, p)) || c.inTree(agentID, nil, "ls-files", "--", p).Line() != "" {
			out = append(out, p)
		}
	}
	return out
}

func (c *AgentConfigCheckout) inTree(agentID string, identity map[string]string, args ...string) GitOut {
	argv := make([]string, 0, len(args)+2)
	argv = append(argv, "--git-dir="+c.gitDir(agentID), "--work-tree="+c.treeDir(agentID))
	argv = append(argv, args...)
	return GitCommitting(c.treeDir(agentID), identity, argv...)
}

func hasGitRef(gitDir, ref string) bool {
	return Git(gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", ref).OK()
}

func resolveIdentity(agent map[string]string, variable, fallback string) string {
	if v := agent[variable]; !isJavaBlank(v) {
		return v
	}
	if v := os.Getenv(variable); !isJavaBlank(v) {
		return v
	}
	return fallback
}

func pathExistsNoFollow(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func isRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}
