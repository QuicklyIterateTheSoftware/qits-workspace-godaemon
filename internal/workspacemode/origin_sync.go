package workspacemode

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

// AgentCredentialEnv is the sole env var read from an agent's environment for git pushes.
const AgentCredentialEnv = "QITS_TOKEN"

// OriginSync warning and per-head failure backoff defaults.
const (
	OriginWarnInterval          = 10 * time.Minute
	OriginFailureBackoffInitial = 30 * time.Second
	OriginFailureBackoffMax     = 10 * time.Minute
)

// PushOutcome classifies the result of one branch push attempt.
type PushOutcome int

const (
	PushOutcomePushed PushOutcome = iota
	PushOutcomeDiverged
	PushOutcomeFailed
	PushOutcomeRetryLater
	// PushOutcomeRefused is the git host's own refusal of the push.
	PushOutcomeRefused
)

func (o PushOutcome) String() string {
	switch o {
	case PushOutcomePushed:
		return "PUSHED"
	case PushOutcomeDiverged:
		return "DIVERGED"
	case PushOutcomeFailed:
		return "FAILED"
	case PushOutcomeRetryLater:
		return "RETRY_LATER"
	case PushOutcomeRefused:
		return "REFUSED"
	default:
		return "UNKNOWN"
	}
}

// WorktreeInfo represents one entry from `git worktree list --porcelain`.
type WorktreeInfo struct {
	Path   string
	Head   string
	Branch string
}

// PushResult holds the outcome and redacted diagnostic message for one push.
type PushResult struct {
	Outcome PushOutcome
	Message string
	// Reason is what an agent is told of a refused or diverged push.
	Reason string
}

type syncTarget struct {
	dir       string
	path      string
	name      string
	originURL string
	origins   []string
	where     string // unique among all projects
	project   string // its slug, "" when it is not known
	worktrees *AgentWorktrees
}

type failingHead struct {
	head     string
	failures int
	retryAt  time.Time
}

type syncWarning struct {
	fingerprint string
	at          time.Time
	count       int
}

// OriginSync keeps the base clone and agent branches synchronized with origin
// using TWO independent goroutines so a stalled fetch never blocks pushes (qits-2365).
//
// 1:1 port of Java's OriginSync.
type OriginSync struct {
	worktrees        *AgentWorktrees
	projects         *ProjectWorktrees
	agentEnvironment func(agentID string) (map[string]string, bool)
	emit             func(Message)
	autoPush         bool
	fetchInterval    time.Duration
	pushPoll         time.Duration
	coalesce         time.Duration
	maxAttempts      int
	backoffInitial   time.Duration
	backoffMax       time.Duration
	now              func() time.Time
	gitTimeout       time.Duration
	logger           *slog.Logger
	spans            *telemetry.Spans
	provisionEnv     ProvisionEnv

	standingMu     sync.RWMutex
	standingAgents func() []string

	fetchWake chan struct{}
	pushWake  chan struct{}
	stopCh    chan struct{}
	closed    atomic.Bool
	wg        sync.WaitGroup

	fetchPending atomic.Bool
	pushPending  atomic.Bool

	stateMu  sync.Mutex
	handled  map[string]string
	pushers  map[string]string  // the standing agent whose token pushed an item's branch last
	tried    map[string]pushTry // what came last of a token that is not the only one
	failing  map[string]failingHead
	refused  map[string]string // the head whose refusal was reported
	warnings map[string]syncWarning
	warned   map[string]struct{}
}

// OriginSyncConfig configures OriginSync.
type OriginSyncConfig struct {
	Worktrees *AgentWorktrees
	// Projects also has the worktrees in the other projects; nil for Worktrees alone.
	Projects         *ProjectWorktrees
	AgentEnvironment func(agentID string) (map[string]string, bool)
	Emit             func(Message)
	AutoPush         bool
	FetchInterval    time.Duration
	PushPoll         time.Duration
	Coalesce         time.Duration
	MaxAttempts      int
	BackoffInitial   time.Duration
	BackoffMax       time.Duration
	GitTimeout       time.Duration
	Now              func() time.Time
	Logger           *slog.Logger
	Spans            *telemetry.Spans
	// ProvisionEnv lets a sync initialise submodules that origin adds after provisioning.
	ProvisionEnv ProvisionEnv
}

// NewOriginSync constructs an OriginSync instance.
func NewOriginSync(cfg OriginSyncConfig) *OriginSync {
	emit := cfg.Emit
	if emit == nil {
		emit = func(Message) {}
	}
	agentEnv := cfg.AgentEnvironment
	if agentEnv == nil {
		agentEnv = func(string) (map[string]string, bool) { return nil, false }
	}
	coalesce := max(time.Duration(0), cfg.Coalesce)
	maxAttempts := max(1, cfg.MaxAttempts)
	backoffInit := max(time.Duration(0), cfg.BackoffInitial)
	backoffMax := max(backoffInit, cfg.BackoffMax)
	gitTimeout := cfg.GitTimeout
	if gitTimeout <= 0 {
		gitTimeout = DefaultGitExecTimeout
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &OriginSync{
		worktrees:        cfg.Worktrees,
		projects:         projectsOr(cfg.Projects, cfg.Worktrees),
		agentEnvironment: agentEnv,
		emit:             emit,
		autoPush:         cfg.AutoPush,
		fetchInterval:    cfg.FetchInterval,
		pushPoll:         cfg.PushPoll,
		coalesce:         coalesce,
		maxAttempts:      maxAttempts,
		backoffInitial:   backoffInit,
		backoffMax:       backoffMax,
		gitTimeout:       gitTimeout,
		now:              now,
		logger:           logger,
		spans:            cfg.Spans,
		provisionEnv:     cfg.ProvisionEnv,
		fetchWake:        make(chan struct{}, 1),
		pushWake:         make(chan struct{}, 1),
		stopCh:           make(chan struct{}),
		handled:          make(map[string]string),
		pushers:          make(map[string]string),
		tried:            make(map[string]pushTry),
		failing:          make(map[string]failingHead),
		refused:          make(map[string]string),
		warnings:         make(map[string]syncWarning),
		warned:           make(map[string]struct{}),
	}
}

// SetStandingAgents wires a lookup returning the active standing agents.
func (s *OriginSync) SetStandingAgents(fn func() []string) {
	s.standingMu.Lock()
	s.standingAgents = fn
	s.standingMu.Unlock()
}

func (s *OriginSync) getStandingAgents() []string {
	s.standingMu.RLock()
	fn := s.standingAgents
	s.standingMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// Start launches the independent fetch and auto-push background goroutines.
func (s *OriginSync) Start() {
	s.wg.Add(1)
	go s.fetchLoop()
	if s.autoPush {
		s.wg.Add(1)
		go s.pushLoop()
	}
}

func (s *OriginSync) fetchLoop() {
	defer s.wg.Done()
	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if s.fetchInterval > 0 {
		ticker = time.NewTicker(s.fetchInterval)
		defer ticker.Stop()
		tickCh = ticker.C
	}
	for {
		select {
		case <-s.stopCh:
			return
		case <-tickCh:
			s.guarded("fetch", func() { _ = s.FetchAll() })
		case <-s.fetchWake:
			s.fetchPending.Store(false)
			s.guarded("fetch", func() { _ = s.FetchAll() })
		}
	}
}

func (s *OriginSync) pushLoop() {
	defer s.wg.Done()
	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if s.pushPoll > 0 {
		ticker = time.NewTicker(s.pushPoll)
		defer ticker.Stop()
		tickCh = ticker.C
	}
	for {
		select {
		case <-s.stopCh:
			return
		case <-tickCh:
			s.guarded("push", func() { _ = s.PushCycle() })
		case <-s.pushWake:
			if s.coalesce > 0 {
				t := time.NewTimer(s.coalesce)
				select {
				case <-s.stopCh:
					t.Stop()
					return
				case <-t.C:
				}
			}
			s.pushPending.Store(false)
			s.guarded("push", func() { _ = s.PushCycle() })
		}
	}
}

// RequestFetch coalesces and triggers an immediate fetch on the fetch goroutine.
func (s *OriginSync) RequestFetch() {
	if s.closed.Load() {
		return
	}
	if s.fetchPending.CompareAndSwap(false, true) {
		select {
		case s.fetchWake <- struct{}{}:
		default:
		}
	}
}

// Nudge coalesces and triggers an auto-push cycle after Coalesce delay.
func (s *OriginSync) Nudge() {
	if !s.autoPush || s.closed.Load() {
		return
	}
	if s.pushPending.CompareAndSwap(false, true) {
		select {
		case s.pushWake <- struct{}{}:
		default:
		}
	}
}

// Close stops both goroutines and waits for them to return.
func (s *OriginSync) Close() {
	if s.closed.CompareAndSwap(false, true) {
		close(s.stopCh)
	}
	s.wg.Wait()
}

func (s *OriginSync) guarded(what string, work func()) {
	if s.closed.Load() {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			if s.warnDue("cycle:"+what, fmt.Sprint(r)) {
				s.logger.Warn("origin sync cycle panicked", "reason", daemonlog.Panicked, "cycle", what, "panic", daemonlog.Panic(r))
			}
		}
	}()
	work()
}

// FetchAll runs `git fetch --prune origin` (branches + refs/origin-tags/*) in the
// base clone, every submodule, and every agent-local submodule checkout. So it does for each other
// project in which an agent has a worktree, and when standing agents are active, for every other
// usable project checkout below bases.
func (s *OriginSync) FetchAll() int {
	s.worktrees.GuardOthers()
	standing := len(s.getStandingAgents()) > 0
	var targets []syncTarget
	for _, w := range s.projectsToFetch(standing) {
		for _, repo := range w.Repositories() {
			targets = append(targets, repoTarget(w, repo))
		}
		for _, agentID := range w.AgentIDs() {
			targets = append(targets, s.agentLocalTargets(w, agentID)...)
		}
	}
	failures := 0
	for _, target := range targets {
		if tampered := GitConfigViolationsMulti(target.dir, target.origins); len(tampered) > 0 {
			failures++
			if s.warnDue("fetch:"+target.where, fmt.Sprint(tampered)) {
				s.logger.Warn("not fetching: git config tampered", "reason", daemonlog.GitConfigTampered,
					"repository", target.name, "target", target.where, "configKeys", gitConfigKeyNames(tampered))
			}
			continue
		}
		s.cleared("fetch:" + target.where)
		fetched := GitNetworkTimeout(target.dir, WorkspaceCredential(), s.gitTimeout,
			"fetch", "--no-recurse-submodules", "--prune", "--quiet", "origin",
			"+refs/heads/*:refs/remotes/origin/*",
			OriginTagsRefspec)
		if fetched.OK() {
			s.cleared("fetch-failed:" + target.where)
			if len(s.getStandingAgents()) > 0 && s.isBaseRepoTarget(target) {
				s.fastForwardIfCleanDefaultBranch(target)
			}
		} else {
			failures++
			if s.closed.Load() {
				continue
			}
			msg := RedactURLUserInfo(fetched.Message())
			if s.warnDue("fetch-failed:"+target.where, msg) {
				s.logger.Warn("fetch failed", "reason", gitReason(fetched),
					"repository", target.name, "target", target.where, "err", msg)
			}
		}
	}
	return failures
}

// PushCycle inspects all worktrees and agent-local checkouts and pushes every
// non-default branch with commits not yet on origin, using each agent's own credential.
func (s *OriginSync) PushCycle() []AgentBranchPushed {
	var pushed []AgentBranchPushed
	if !s.autoPush {
		return pushed
	}
	for _, w := range s.inUse() {
		pushed = append(pushed, s.pushProject(w)...)
	}
	return pushed
}

// inUse is the workspace's own project and the others in which an agent has a worktree.
func (s *OriginSync) inUse() []*AgentWorktrees {
	return s.reportProjects(s.projects.inUse)
}

func (s *OriginSync) projectsToFetch(standing bool) []*AgentWorktrees {
	if standing {
		return s.reportProjects(s.projects.all)
	}
	return s.reportProjects(s.projects.inUse)
}

func (s *OriginSync) reportProjects(fn func() ([]*AgentWorktrees, map[string]error)) []*AgentWorktrees {
	projects, lost := fn()
	for slug, err := range lost {
		if s.warnDue("project:"+slug, err.Error()) {
			s.logger.Warn("an agent has a worktree of a project whose checkout cannot be used; nothing is pushed from it",
				"reason", daemonlog.GitFailed, "project", slug, "err", err)
		}
	}
	return projects
}

// pushProject is PushCycle for the worktrees of one project.
func (s *OriginSync) pushProject(w *AgentWorktrees) []AgentBranchPushed {
	var pushed []AgentBranchPushed
	agentsRoot, _ := filepath.Abs(w.AgentsRoot())
	baseAbs, _ := filepath.Abs(w.Base())
	itemWorktreesRoot := itemWorktreesOf(baseAbs)
	standing := s.getStandingAgents()
	repos := w.Repositories()

	for _, repo := range repos {
		repository := w.DirOf(repo)
		for _, wt := range ListWorktrees(repository) {
			p, _ := filepath.Abs(wt.Path)
			if wt.Branch == "" || wt.Branch == repo.DefaultBranch {
				continue
			}
			if p != agentsRoot && strings.HasPrefix(p, agentsRoot+string(filepath.Separator)) {
				rel, err := filepath.Rel(agentsRoot, p)
				if err != nil {
					continue
				}
				agentID := strings.Split(rel, string(filepath.Separator))[0]
				if !ValidAgentID(agentID) || !w.Contained(agentID) || p != expectedWorktree(w, agentID, repo) {
					continue
				}
				if done := s.pushIfNew(repoTarget(w, repo), agentID, wt.Branch, wt.Head); done != nil {
					pushed = append(pushed, *done)
					s.emit(*done)
				}
			} else if len(standing) > 0 && p != itemWorktreesRoot &&
				strings.HasPrefix(p, itemWorktreesRoot+string(filepath.Separator)) {
				rel, err := filepath.Rel(itemWorktreesRoot, p)
				if err != nil {
					continue
				}
				parts := strings.Split(rel, string(filepath.Separator))
				if len(parts) == 2 && !isSymlink(p) {
					if done := s.pushOfItem(repoTarget(w, repo), standing, wt.Branch, wt.Head); done != nil {
						pushed = append(pushed, *done)
						s.emit(*done)
					}
				}
			}
		}
	}

	wrapperDefault := ""
	if len(repos) > 0 {
		wrapperDefault = repos[0].DefaultBranch
	}
	for _, agentID := range w.AgentIDs() {
		for _, local := range s.agentLocalTargets(w, agentID) {
			branch := Git(local.dir, "symbolic-ref", "--quiet", "--short", "HEAD")
			head := Git(local.dir, "rev-parse", "--verify", "--quiet", "HEAD")
			if !branch.OK() || !head.OK() || branch.Line() == "" ||
				branch.Line() == wrapperDefault ||
				branch.Line() == DefaultBranchOf(local.dir) {
				continue
			}
			if done := s.pushIfNew(local, agentID, branch.Line(), head.Line()); done != nil {
				pushed = append(pushed, *done)
				s.emit(*done)
			}
		}
	}
	return pushed
}

// pushIfNew pushes head with the token of the agent, whose branch it is.
func (s *OriginSync) pushIfNew(target syncTarget, agentID, branch, head string) *AgentBranchPushed {
	try := s.tryPush(target, agentID, branch, head, true)
	if try.refused != nil {
		try.refused()
	}
	return try.pushed
}

// pushOfItem is pushIfNew for the worktree of an item, which one of the standing agents holds. Which one is not known
// here when workers share the workspace (qits-5553), but the git host lets only its token push the branch. So each is
// tried, first the one that pushed the branch last. A refusal is told only when none could push (toldOf).
func (s *OriginSync) pushOfItem(target syncTarget, standing []string, branch, head string) *AgentBranchPushed {
	if len(standing) == 1 {
		return s.pushIfNew(target, standing[0], branch, head)
	}
	key := target.project + "\x00" + target.path + "\x00" + branch
	last := s.pushers[key]
	standing = slices.Clone(standing)
	slices.SortStableFunc(standing, func(a, b string) int {
		switch last {
		case a:
			return -1
		case b:
			return 1
		}
		return 0
	})
	var tries []pushTry
	unsure, fresh := false, false
	for _, agentID := range standing {
		try := s.tryPush(target, agentID, branch, head, false)
		if try.pushed != nil {
			s.pushers[key] = agentID
		}
		if try.settled {
			return try.pushed
		}
		unsure = unsure || try.answer == notAnswered
		fresh = fresh || try.fresh
		tries = append(tries, try)
	}
	if fresh {
		for _, try := range toldOf(tries, last, unsure) {
			try.refused()
		}
	}
	return nil
}

// toldOf are the tries whose agents hear that the host refused the branch. Nobody hears of it who may have nothing to do
// with it, or it would go and repair the worktree of another.
func toldOf(tries []pushTry, last string, unsure bool) []pushTry {
	with := func(a pushAnswer) (out []pushTry) {
		for _, try := range tries {
			if try.answer == a {
				out = append(out, try)
			}
		}
		return out
	}
	if holders := with(refusedHolder); len(holders) > 0 {
		return holders
	}
	if unsure {
		return nil // the one that got no answer may be the holder
	}
	told := with(divergedPush)
	if len(told) == 0 {
		told = with(outOfScope)
	}
	if i := slices.IndexFunc(told, func(try pushTry) bool { return try.agentID == last }); i >= 0 {
		return told[i : i+1]
	}
	return told
}

type pushAnswer int

const (
	notAnswered   pushAnswer = iota // or not asked yet
	outOfScope                      // the branch is not the agent's
	divergedPush                    // git says so before the host looks at the token
	refusedHolder                   // the host lets the agent push the branch, but not this
)

// pushTry is what came of a push with one agent's token.
type pushTry struct {
	agentID, head string
	pushed        *AgentBranchPushed
	settled       bool // no other token is needed for this head
	fresh         bool // the host was asked now, not in an earlier cycle
	answer        pushAnswer
	refused       func() // logs and reports that the host refused it
}

// tryPush pushes head with the token of the agent, unless that is done, or waits after a failure. only: no other token
// is tried after it.
func (s *OriginSync) tryPush(target syncTarget, agentID, branch, head string, only bool) (try pushTry) {
	key := agentID + "\x00" + target.project + "\x00" + target.path + "\x00" + branch
	if !only {
		defer func() {
			if try.answer != notAnswered || try.fresh {
				earlier := try
				earlier.fresh = false
				s.tried[key] = earlier
			} else if try.settled {
				delete(s.tried, key)
			}
		}()
	}
	s.stateMu.Lock()
	if s.handled[key] == head {
		s.stateMu.Unlock()
		if earlier, ok := s.tried[key]; ok && !only && earlier.head == head {
			return earlier // diverged
		}
		return pushTry{settled: true}
	}
	if f, ok := s.failing[key]; ok && f.head == head && s.now().Before(f.retryAt) {
		s.stateMu.Unlock()
		if earlier, ok := s.tried[key]; ok && !only && earlier.head == head {
			return earlier
		}
		return try
	}
	s.stateMu.Unlock()

	ahead := Git(target.dir, NotOnOriginArgsFor(head)...)
	if ahead.OK() && ahead.Line() == "0" {
		s.stateMu.Lock()
		s.handled[key] = head
		s.stateMu.Unlock()
		return pushTry{settled: true}
	}

	env, ok := s.agentEnvironment(agentID)
	token := ""
	if ok {
		token = env[AgentCredentialEnv]
	}
	if isJavaBlank(token) {
		s.logger.Debug("not pushing branch: agent credential unknown", "branch", branch, "agentId", agentID)
		return try
	}
	if tampered := GitConfigViolationsMulti(target.dir, target.origins); len(tampered) > 0 {
		if s.warnDue("push:"+target.where, fmt.Sprint(tampered)) {
			s.logger.Warn("not pushing: git config tampered", "reason", daemonlog.GitConfigTampered,
				"repository", target.name, "target", target.where, "configKeys", gitConfigKeyNames(tampered))
		}
		return pushTry{settled: true}
	}
	s.cleared("push:" + target.where)
	if !HasRef(target.dir, "refs/remotes/origin/"+branch) && s.givenUp(target, token, branch, head) {
		s.stateMu.Lock()
		s.handled[key] = head
		s.stateMu.Unlock()
		s.logger.Info("not pushing a given-up branch back", "branch", branch,
			"repository", target.name, "target", target.where, "agentId", agentID)
		return pushTry{settled: true}
	}

	ctx, span := s.spans.Start(context.Background(), telemetry.Push,
		"agentId", agentID, "repository", target.name, "branch", branch)
	defer span.End()
	res := s.Push(target.dir, map[string]string{AgentCredentialEnv: token}, branch)
	if s.closed.Load() {
		span.Cancel()
		return pushTry{settled: true}
	}
	span.Set("result", res.Outcome.String())
	subject := fmt.Sprintf("push-failed:%s:%s:%s", agentID, target.where, branch)
	switch res.Outcome {
	case PushOutcomePushed, PushOutcomeDiverged:
		if res.Outcome == PushOutcomePushed {
			span.Succeed()
		} else {
			span.Fail(daemonlog.PushRefused)
		}
		s.stateMu.Lock()
		s.handled[key] = head
		delete(s.failing, key)
		s.stateMu.Unlock()
		s.cleared(subject)
	case PushOutcomeRefused, PushOutcomeFailed, PushOutcomeRetryLater:
		s.stateMu.Lock()
		f := s.failing[key]
		failures := 1
		if f.head == head {
			failures = f.failures + 1
		}
		wait := failureBackoff(failures)
		s.failing[key] = failingHead{head: head, failures: failures, retryAt: s.now().Add(wait)}
		s.stateMu.Unlock()
		reason := daemonlog.PushTransient
		switch res.Outcome {
		case PushOutcomeRefused:
			reason = daemonlog.PushRefused
		case PushOutcomeFailed:
			reason = daemonlog.PushNoAnswer
		}
		span.Set("failures", failures)
		if res.Outcome == PushOutcomeRefused && !only {
			span.Cancel() // the item can be another agent's
		} else {
			span.Fail(reason)
		}
		warn := func() {
			if s.warnDue(subject, res.Outcome.String()+" "+res.Message) {
				s.logger.WarnContext(ctx, "push failed", "reason", reason, "branch", branch,
					"repository", target.name, "target", target.where, "agentId", agentID,
					"failures", failures, "retrySeconds", int(wait.Seconds()), "err", res.Message)
			}
		}
		if res.Outcome != PushOutcomeRefused {
			warn()
			return pushTry{agentID: agentID, head: head, fresh: true}
		}
		answer := refusedHolder
		if isOutOfScope(res.Reason) {
			answer = outOfScope
		}
		return pushTry{agentID: agentID, head: head, fresh: true, answer: answer, refused: func() {
			warn()
			s.reportRefused(key, PushRefused, target, agentID, branch, head, res.Reason)
		}}
	}
	if res.Outcome == PushOutcomeDiverged {
		return pushTry{agentID: agentID, head: head, fresh: true, answer: divergedPush, refused: func() { s.reportRefused(key, PushDiverged, target, agentID, branch, head, res.Reason) }}
	}
	return pushTry{settled: true, pushed: &AgentBranchPushed{
		AgentID:     S(agentID),
		Repository:  S(target.name),
		Branch:      S(branch),
		SHA:         S(head),
		ProjectSlug: optStrPtr(target.project),
	}}
}

// givenUp reports whether the git host keeps head as refs/qits/given-up/<branch>/<head>: the branch
// was given up there, and pushing it back would undo that (qits-5452). qits-githost hides refs/qits/
// only for protocol v0/v1 and push advertisements, so v2 is forced. An unanswered question pushes as
// today: the push then goes into the failure backoff, and as the head is not handled the question is
// asked again next time. A new commit is a new head with no kept ref, so it is pushed: that is how a
// branch is taken back.
func (s *OriginSync) givenUp(target syncTarget, token, branch, head string) bool {
	ref := "refs/qits/given-up/" + branch + "/" + head
	out := GitNetworkTimeout(target.dir, map[string]string{AgentCredentialEnv: token}, s.gitTimeout,
		"-c", "protocol.version=2", "ls-remote", "--exit-code", "origin", ref)
	if !out.OK() {
		return false
	}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == ref {
			return true
		}
	}
	return false
}

// reportRefused tells qits-workspaces, once per head, that a push was refused for good. The head is
// tried again (failureBackoff), as the rule at the host may change, but not reported again.
func (s *OriginSync) reportRefused(key, kind string, target syncTarget, agentID, branch, head, reason string) {
	s.stateMu.Lock()
	reported := s.refused[key] == head
	s.refused[key] = head
	s.stateMu.Unlock()
	if reported {
		return
	}
	s.emit(AgentPushRefused{
		AgentID:     S(agentID),
		Repository:  S(target.name),
		Branch:      S(branch),
		SHA:         S(head),
		Kind:        S(kind),
		Reason:      S(reason),
		ProjectSlug: optStrPtr(target.project),
	})
}

// Push pushes a single branch with transient retry and never force-pushes diverged branches.
func (s *OriginSync) Push(repository string, credential map[string]string, branch string) PushResult {
	backoff := s.backoffInitial
	refspec := "refs/heads/" + branch + ":refs/heads/" + branch
	msg := "not attempted: the origin sync is closing"
	for attempt := 1; attempt <= s.maxAttempts && !s.closed.Load(); attempt++ {
		res := GitNetworkTimeout(repository, credential, s.gitTimeout, "push", "--no-recurse-submodules", "origin", refspec)
		if res.OK() {
			return PushResult{Outcome: PushOutcomePushed}
		}
		token := credential[AgentCredentialEnv]
		msg = redactPushOutput(res.Message(), token)
		if res.TimedOut() {
			return PushResult{Outcome: PushOutcomeRetryLater, Message: msg}
		}
		output := res.Stdout + "\n" + res.Stderr
		switch classifyPushRejection(output) {
		case rejectionNonFastForward:
			s.logger.Info("not pushing diverged branch", "branch", branch, "err", msg)
			return PushResult{Outcome: PushOutcomeDiverged, Message: msg, Reason: pushRefusalReason(output, token)}
		case rejectionRefused:
			return PushResult{Outcome: PushOutcomeRefused, Message: msg, Reason: pushRefusalReason(output, token)}
		case rejectionFatal:
			return PushResult{Outcome: PushOutcomeFailed, Message: msg}
		case rejectionTransient:
			if attempt < s.maxAttempts && backoff > 0 {
				t := time.NewTimer(backoff)
				select {
				case <-s.stopCh:
					t.Stop()
					return PushResult{Outcome: PushOutcomeRetryLater, Message: msg}
				case <-t.C:
				}
				backoff = min(s.backoffMax, backoff*2)
			}
		}
	}
	return PushResult{Outcome: PushOutcomeRetryLater, Message: msg}
}

func repoTarget(w *AgentWorktrees, repo Repo) syncTarget {
	var origins []string
	if repo.OriginURL != "" {
		origins = []string{repo.OriginURL}
	}
	where := repo.Path
	if where == "" {
		where = "the wrapper"
	}
	return syncTarget{
		dir:       w.DirOf(repo),
		path:      repo.Path,
		name:      repo.Name,
		originURL: repo.OriginURL,
		origins:   origins,
		where:     whereIn(w, where),
		project:   w.project,
		worktrees: w,
	}
}

// whereIn names a place in a project's repositories, for the logs and as the key of what was logged.
func whereIn(w *AgentWorktrees, where string) string {
	if w.other {
		return w.project + ": " + where
	}
	return where
}

func (s *OriginSync) agentLocalTargets(w *AgentWorktrees, agentID string) []syncTarget {
	if !ValidAgentID(agentID) || !w.Exists(agentID) {
		return nil
	}
	repos := w.Repositories()
	if len(repos) == 0 || repos[0].OriginURL == "" {
		return nil
	}
	wrapperURL := repos[0].OriginURL
	rawWrapper, err := w.WrapperDir(agentID)
	if err != nil {
		return nil
	}
	wrapper, err := filepath.EvalSymlinks(rawWrapper)
	if err != nil {
		return nil
	}
	gitDir, ok := realGitDir(wrapper)
	if !ok {
		return nil
	}
	baseWorktrees, err := filepath.EvalSymlinks(filepath.Join(w.Base(), ".git", "worktrees"))
	if err != nil || filepath.Dir(gitDir) != baseWorktrees {
		return nil
	}
	modules := filepath.Join(gitDir, "modules")
	basePaths := make(map[string]struct{}, len(repos))
	for _, r := range repos {
		basePaths[r.Path] = struct{}{}
	}
	var found []syncTarget
	s.walkAgentLocal(w, agentID, wrapper, modules, basePaths, "", wrapperURL, 0, &found)
	return found
}

func (s *OriginSync) walkAgentLocal(
	w *AgentWorktrees,
	agentID, wrapper, modules string,
	basePaths map[string]struct{},
	parent, parentURL string,
	depth int,
	found *[]syncTarget,
) {
	if depth >= MaxSubmoduleDepth {
		return
	}
	parentDir := wrapper
	if parent != "" {
		parentDir = filepath.Join(wrapper, parent)
	}
	gitmodules := filepath.Join(parentDir, ".gitmodules")
	listed := Git(wrapper, "config", "--file", gitmodules, "--get-regexp", `^submodule\..*\.path$`)
	if !listed.OK() {
		return
	}
	var accepted []syncTarget
	for _, sub := range ParseSubmodules(listed.Stdout) {
		if !IsConfinedSubmodulePath(sub.Path) {
			continue
		}
		relPath := sub.Path
		if parent != "" {
			relPath = parent + "/" + sub.Path
		}
		dir := filepath.Join(wrapper, relPath)
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		if _, isBase := basePaths[relPath]; isBase && (inBaseModules(w, dir) || !gitDirUnder(dir, modules)) {
			continue
		}
		where := whereIn(w, relPath+" (agent "+agentID+")")
		urlOut := Git(wrapper, "config", "--file", gitmodules, "submodule."+sub.Name+".url")
		var expected string
		var ok bool
		if urlOut.OK() {
			expected, ok = ResolveSubmoduleURL(urlOut.Line(), parentURL)
		}
		if !ok {
			if s.warnDue("local:"+where, "unresolvable") {
				s.logger.Warn("not syncing: the .gitmodules url is unresolvable",
					"reason", daemonlog.SubmoduleInvalid, "agentId", agentID, "target", where)
			}
			continue
		}
		if !ownCheckout(dir, filepath.Join(wrapper, relPath), modules) {
			if s.warnDue("local:"+where, "not its own") {
				s.logger.Warn("not syncing: the checkout is not where this agent's git put it",
					"reason", daemonlog.SubmoduleInvalid, "agentId", agentID, "target", where)
			}
			continue
		}
		s.cleared("local:" + where)
		accepted = append(accepted, syncTarget{
			dir:       dir,
			path:      relPath,
			name:      Basename(expected),
			originURL: expected,
			origins:   acceptedOrigins(expected),
			where:     where,
			project:   w.project,
		})
	}
	for _, t := range accepted {
		*found = append(*found, t)
		s.walkAgentLocal(w, agentID, wrapper, modules, basePaths, t.path, t.originURL, depth+1, found)
	}
}

func acceptedOrigins(expected string) []string {
	if strings.HasSuffix(expected, ".git") && len(expected) > len(".git") {
		return []string{expected, strings.TrimSuffix(expected, ".git")}
	}
	return []string{expected}
}

func ownCheckout(dir, expected, modules string) bool {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil || realDir != expected {
		return false
	}
	return gitDirUnder(dir, modules)
}

func inBaseModules(w *AgentWorktrees, dir string) bool {
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(dotGit)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return false
	}
	first := scanner.Text()
	if !strings.HasPrefix(first, "gitdir:") {
		return false
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(first, "gitdir:"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	baseModules, _ := filepath.Abs(filepath.Join(w.Base(), ".git", "modules"))
	if strings.HasPrefix(gitDir, baseModules+string(filepath.Separator)) || gitDir == baseModules {
		return true
	}
	if realBase, err := filepath.EvalSymlinks(baseModules); err == nil {
		return strings.HasPrefix(gitDir, realBase+string(filepath.Separator)) || gitDir == realBase
	}
	return false
}

func gitDirUnder(dir, modules string) bool {
	gd, ok := realGitDir(dir)
	return ok && gd != modules && strings.HasPrefix(gd, modules+string(filepath.Separator))
}

func realGitDir(dir string) (string, bool) {
	out := Git(dir, "rev-parse", "--absolute-git-dir")
	if !out.OK() || out.Line() == "" {
		return "", false
	}
	real, err := filepath.EvalSymlinks(out.Line())
	if err != nil {
		return "", false
	}
	return real, true
}

// ListWorktrees parses `git worktree list --porcelain` for repository.
func ListWorktrees(repository string) []WorktreeInfo {
	out := Git(repository, "worktree", "list", "--porcelain")
	if !out.OK() {
		return nil
	}
	var list []WorktreeInfo
	var path, head, branch string
	for _, line := range strings.Split(out.Stdout+"\n", "\n") {
		if line == "" {
			if path != "" {
				list = append(list, WorktreeInfo{Path: path, Head: head, Branch: branch})
			}
			path, head, branch = "", "", ""
		} else if strings.HasPrefix(line, "worktree ") {
			path = strings.TrimPrefix(line, "worktree ")
		} else if strings.HasPrefix(line, "HEAD ") {
			head = strings.TrimPrefix(line, "HEAD ")
		} else if strings.HasPrefix(line, "branch refs/heads/") {
			branch = strings.TrimPrefix(line, "branch refs/heads/")
		}
	}
	return list
}

// RedactURLUserInfo masks userinfo credentials embedded in URLs before logging.
func RedactURLUserInfo(msg string) string {
	return redact.URLUserInfo(msg)
}

func failureBackoff(failures int) time.Duration {
	wait := OriginFailureBackoffInitial
	for i := 1; i < failures && wait < OriginFailureBackoffMax; i++ {
		wait *= 2
	}
	return min(OriginFailureBackoffMax, wait)
}

func (s *OriginSync) isBaseRepoTarget(target syncTarget) bool {
	w := target.worktrees
	if w == nil {
		w = s.worktrees
	}
	baseAbs, _ := filepath.Abs(w.Base())
	dirAbs, _ := filepath.Abs(target.dir)
	return dirAbs == baseAbs || strings.HasPrefix(dirAbs, baseAbs+string(filepath.Separator))
}

func (s *OriginSync) fastForwardIfCleanDefaultBranch(target syncTarget) {
	defaultBranch := DefaultBranchOf(target.dir)
	if isJavaBlank(defaultBranch) {
		return
	}
	branch := Git(target.dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if !branch.OK() || branch.Line() != defaultBranch {
		return
	}
	status := Git(target.dir, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	if !status.OK() || !isJavaBlank(status.Stdout) {
		return
	}
	if merged := Git(target.dir, "merge", "--ff-only", "--quiet", "origin/"+defaultBranch); !merged.OK() {
		s.logger.Debug("could not fast-forward default branch",
			"repository", target.name, "target", target.where, "branch", defaultBranch, "err", merged.Message())
		return
	}
	s.initNewSubmodules(target)
}

func provisionEnvForTarget(gitBase string, baseEnv ProvisionEnv, target syncTarget) (ProvisionEnv, bool) {
	if target.worktrees == nil || !target.worktrees.other {
		return baseEnv, true
	}
	gitBase = TrimTrailingSlash(strings.TrimSpace(gitBase))
	if gitBase == "" {
		return ProvisionEnv{}, false
	}
	origin := TrimTrailingSlash(strings.TrimSpace(target.originURL))
	rest, below := strings.CutPrefix(origin, gitBase+"/")
	project, name, named := strings.Cut(rest, "/")
	if !below || !named || isJavaBlank(project) || isJavaBlank(name) || strings.Contains(name, "/") {
		return ProvisionEnv{}, false
	}
	env := baseEnv
	env.ProjectID = project
	env.RepoName = name
	return env, true
}

// initNewSubmodules initialises submodules that origin added after provisioning (qits-4346).
// It uses the provisioner's own steps and never touches an initialised submodule.
// It runs on every tick: with nothing missing it costs one git config read.
// A failure is a warning; the next tick tries again.
func (s *OriginSync) initNewSubmodules(target syncTarget) {
	gitBase := TrimTrailingSlash(strings.TrimSpace(s.provisionEnv.GitBaseURL))
	if gitBase == "" {
		return
	}
	env, ok := provisionEnvForTarget(gitBase, s.provisionEnv, target)
	if !ok {
		return
	}
	dir, err := filepath.Abs(target.dir)
	if err != nil {
		return
	}
	var problems []string
	initialised, failed := MaterializeMissingSubmodules(gitBase, env, dir, func(m Message) {
		if l, ok := m.(DaemonLog); ok && V(l.Level) == "WARN" {
			problems = append(problems, V(l.Message))
		}
	})
	subject := "submodules:" + target.where
	if failed > 0 {
		if said := strings.Join(problems, "; "); s.warnDue(subject, said) {
			s.logger.Warn("could not initialise new submodules", "reason", daemonlog.GitFailed,
				"repository", target.name, "target", target.where, "failed", failed, "err", said)
		}
	} else {
		s.cleared(subject)
	}
	if initialised > 0 {
		w := target.worktrees
		if w == nil {
			w = s.worktrees
		}
		w.InstallGuards()
	}
}

func expectedWorktree(w *AgentWorktrees, agentID string, repo Repo) string {
	wrapper, _ := w.WrapperDir(agentID)
	wrapper, _ = filepath.Abs(wrapper)
	if repo.Wrapper() {
		return wrapper
	}
	return filepath.Clean(filepath.Join(wrapper, repo.Path))
}

// warnDue reports, and counts, whether a warning about subject is to be logged now: a new one, or a
// repeated one after OriginWarnInterval.
func (s *OriginSync) warnDue(subject, fingerprint string) bool {
	now := s.now()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	last, has := s.warnings[subject]
	if !has || last.fingerprint != fingerprint || now.Sub(last.at) >= OriginWarnInterval {
		count := 1
		if has {
			count = last.count + 1
		}
		s.warnings[subject] = syncWarning{fingerprint: fingerprint, at: now, count: count}
		s.warned[subject] = struct{}{}
		return true
	}
	return false
}

func (s *OriginSync) cleared(subject string) {
	s.stateMu.Lock()
	delete(s.warnings, subject)
	s.stateMu.Unlock()
}

// WarningCount returns how many warnings subject has emitted since last cleared.
func (s *OriginSync) WarningCount(subject string) int {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.warnings[subject].count
}
