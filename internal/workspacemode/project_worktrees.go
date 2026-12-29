package workspacemode

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/redact"
)

// An agent can hold items of several projects (qits-5430). Beside the worktree of the workspace's own project,
// <agents>/<agentId>/<wrapper>, it then has one in each of the others, <agents>/<agentId>/<slug>-<slug>, made from the
// checkout that the filling put at <bases>/<slug> (filled.go). Which ones an agent has is read from the disk each
// time, so a restart forgets none.

var (
	// startWaitsForProjects is how long a start waits for the worktrees in other projects. qits-workspaces
	// gives a call 30 s, and the own worktree and the launch need some of them. What is not done by then is
	// made while the agent works.
	startWaitsForProjects = 10 * time.Second
	// askWaitsForProjects is the same for the call that asks for nothing else.
	askWaitsForProjects = 20 * time.Second
	// projectFetches bounds what the making of one project's worktrees asks the git host for, and
	// freshenFor the part of it that brings the project's checkouts up to date.
	projectFetches = 2 * time.Minute
	freshenFor     = 8 * time.Second
	// waitForMaking is how long a forced removal waits for worktrees that are being made.
	waitForMaking = 10 * time.Second
)

// ProjectWorktrees has the agents' worktrees in all projects: the workspace's own and the others.
type ProjectWorktrees struct {
	own *AgentWorktrees
	// bases holds the other projects' checkouts by slug; "" where there are none.
	bases string
	// gitBase is what their origins have to begin with, "" for any.
	gitBase string
	logger  *slog.Logger

	mu     sync.Mutex
	others map[string]*AgentWorktrees
	making map[string]int           // agent and project, while the worktrees are being made
	agents map[string]*sync.RWMutex // held for writing by the removal of an agent, else for reading
}

// ProjectWorktree is an agent's worktree in one project.
type ProjectWorktree struct{ Slug, Directory string }

// MissingProjectWorktree explains why an agent has no worktree in a requested project.
type MissingProjectWorktree struct {
	Slug   string
	Code   apigen.AgentProjectWorktreeMissingCode
	Reason string
}

type projectWorktreeError struct {
	code   apigen.AgentProjectWorktreeMissingCode
	reason string
}

func (e *projectWorktreeError) Error() string { return e.reason }

func classifyProjectError(slug string, err error) MissingProjectWorktree {
	var pe *projectWorktreeError
	if errors.As(err, &pe) {
		return MissingProjectWorktree{Slug: slug, Code: pe.code, Reason: pe.reason}
	}
	return MissingProjectWorktree{
		Slug:   slug,
		Code:   apigen.AgentProjectWorktreeMissingCodeFailed,
		Reason: projectMissingReason(err),
	}
}

func projectMissingReason(err error) string {
	text := strings.TrimSpace(redact.ForLog(os.Environ()).Text(err.Error()))
	if text == "" {
		return "could not make the worktree"
	}
	const maxReason = 500
	if len(text) > maxReason {
		text = strings.TrimSpace(strings.ToValidUTF8(text[:maxReason], "")) + "..."
	}
	return text
}

func standingMissing(slugs []string) []MissingProjectWorktree {
	var missing []MissingProjectWorktree
	for i, slug := range slugs {
		if slices.Contains(slugs[:i], slug) {
			continue
		}
		missing = append(missing, MissingProjectWorktree{
			Slug:   slug,
			Code:   apigen.AgentProjectWorktreeMissingCodeStandingAgent,
			Reason: "a standing agent gets no worktrees in projects",
		})
	}
	return missing
}

// NewProjectWorktrees has own, the worktrees of the project ownSlug ("" when it is not known), and those of the
// projects with a checkout below bases ("" for none).
func NewProjectWorktrees(own *AgentWorktrees, ownSlug, bases, gitBase string, logger *slog.Logger) *ProjectWorktrees {
	if logger == nil {
		logger = slog.Default()
	}
	own.project = ownSlug
	if gitBase = strings.TrimSpace(gitBase); gitBase != "" {
		gitBase = TrimTrailingSlash(gitBase) + "/"
	}
	return &ProjectWorktrees{own: own, bases: bases, gitBase: gitBase, logger: logger,
		others: map[string]*AgentWorktrees{}, making: map[string]int{}, agents: map[string]*sync.RWMutex{}}
}

// projectsOr is projects, or the workspace's own project alone.
func projectsOr(projects *ProjectWorktrees, own *AgentWorktrees) *ProjectWorktrees {
	if projects == nil && own != nil {
		return NewProjectWorktrees(own, own.project, "", "", nil)
	}
	return projects
}

// slugOfWrapper is the slug of the project whose wrapper is called name, "" when it is no wrapper's name.
func slugOfWrapper(name string) string {
	slug := name[:len(name)/2]
	if name != slug+"-"+slug || !projectSlug.MatchString(slug) {
		return ""
	}
	return slug
}

func (p *ProjectWorktrees) isOwn(slug string) bool {
	return slug != "" && (slug == p.own.project || slug+"-"+slug == p.own.WrapperName())
}

// other has the worktrees of another project, or says why its checkout cannot be used.
func (p *ProjectWorktrees) other(slug string) (*AgentWorktrees, error) {
	if p.bases == "" {
		return nil, &projectWorktreeError{
			code:   apigen.AgentProjectWorktreeMissingCodeNoOtherProjects,
			reason: "this workspace has no checkouts of other projects",
		}
	}
	base := filepath.Join(p.bases, slug)
	err := func() error {
		// A link could name any directory.
		for _, dir := range []string{base, filepath.Join(base, ".git")} {
			if !isRealDir(dir) {
				return &projectWorktreeError{
					code:   apigen.AgentProjectWorktreeMissingCodeNoCheckout,
					reason: "this workspace has no checkout of project " + slug,
				}
			}
		}
		return unusable(base)
	}()
	p.mu.Lock()
	if err != nil {
		delete(p.others, slug) // one that comes back is a new clone
		p.mu.Unlock()
		return nil, err
	}
	known := p.others[slug]
	p.mu.Unlock()
	if known == nil {
		// From here on the recorded origins are what the config guard compares with.
		if origin := repoOriginURL(base); !strings.HasPrefix(origin, p.gitBase) {
			return nil, &projectWorktreeError{
				code:   apigen.AgentProjectWorktreeMissingCodeOriginNotAtGitHost,
				reason: "its origin is not at the git host",
			}
		}
		p.mu.Lock()
		if known = p.others[slug]; known == nil {
			known = p.unchecked(slug)
			p.others[slug] = known
		}
		p.mu.Unlock()
		p.own.GuardOthers() // one that came since has none yet
	}
	return known, nil
}

// unchecked is other for a checkout that may be gone.
func (p *ProjectWorktrees) unchecked(slug string) *AgentWorktrees {
	w := NewAgentWorktrees(filepath.Join(p.bases, slug), p.own.AgentsRoot(), slug+"-"+slug)
	w.SetLogger(p.logger)
	w.project, w.other, w.list.originBase = slug, true, p.gitBase
	return w
}

// othersOf lists the other projects in which the agent has a worktree, also those whose checkout is gone. A
// directory counts by its name and by its .git, which names a worktree of the project's checkout. What does
// not count is looked at like any directory beside the own wrapper (AgentWorktrees.beside).
func (p *ProjectWorktrees) othersOf(agentID string) []string {
	if p.bases == "" {
		return nil
	}
	real, _ := filepath.EvalSymlinks(p.bases)
	var slugs []string
	for _, dir := range p.own.beside(agentID) {
		slug := slugOfWrapper(filepath.Base(dir))
		if slug == "" || slug == p.own.project {
			continue
		}
		gitDir := filepath.Clean(namedGitDir(dir))
		for _, bases := range []string{p.bases, cmp.Or(real, p.bases)} {
			if filepath.Dir(gitDir) == filepath.Join(bases, slug, ".git", "worktrees") {
				slugs = append(slugs, slug)
				break
			}
		}
	}
	return slugs
}

// itemWorktreesOf is where `qits worktree` of a standing agent makes its worktrees, beside the checkout at base:
// worktrees/<item>/<repository>, those of every project together.
func itemWorktreesOf(base string) string { return filepath.Join(filepath.Dir(base), "worktrees") }

// ofItems lists the other projects of which a standing agent has a worktree for an item. The .git of one names the
// checkout, or the clone in it, that it was made from.
func (p *ProjectWorktrees) ofItems() []string {
	real, _ := filepath.EvalSymlinks(p.bases)
	dirs, _ := filepath.Glob(filepath.Join(itemWorktreesOf(p.own.Base()), "*", "*"))
	var slugs []string
	for _, dir := range dirs {
		if !isRealDir(dir) {
			continue
		}
		gitDir := filepath.Clean(namedGitDir(dir))
		for _, bases := range []string{p.bases, cmp.Or(real, p.bases)} {
			slug, in, _ := strings.Cut(strings.TrimPrefix(gitDir, bases+"/"), "/")
			if projectSlug.MatchString(slug) && slug != p.own.project && strings.HasPrefix(in, ".git/") && gitDir == filepath.Join(bases, slug, in) {
				slugs = append(slugs, slug)
				break
			}
		}
	}
	return slugs
}

// inUse has the workspace's own project first, then each other one in which an agent has a worktree, a standing one too.
// lost are those whose checkout cannot be used.
func (p *ProjectWorktrees) inUse() (projects []*AgentWorktrees, lost map[string]error) {
	projects, lost = []*AgentWorktrees{p.own}, map[string]error{}
	if p.bases == "" {
		return projects, lost
	}
	slugs := p.ofItems()
	for _, agentID := range p.own.AgentIDs() {
		slugs = append(slugs, p.othersOf(agentID)...)
	}
	slices.Sort(slugs)
	for _, slug := range slices.Compact(slugs) {
		if w, err := p.other(slug); err != nil {
			lost[slug] = err
		} else {
			projects = append(projects, w)
		}
	}
	return projects, lost
}

// all has inUse first, then each other usable project checkout below bases.
// lost reports only projects in which an agent has a worktree whose checkout cannot be used.
func (p *ProjectWorktrees) all() (projects []*AgentWorktrees, lost map[string]error) {
	projects, lost = p.inUse()
	if p.bases == "" {
		return projects, lost
	}
	seen := make(map[string]bool, len(projects))
	for _, w := range projects {
		seen[filepath.Clean(w.Base())] = true
	}
	var slugs []string
	for _, dir := range filledCheckouts(p.bases) {
		if seen[filepath.Clean(dir)] {
			continue
		}
		slug := filepath.Base(dir)
		if p.isOwn(slug) {
			continue
		}
		if _, failed := lost[slug]; failed {
			continue
		}
		slugs = append(slugs, slug)
	}
	slices.Sort(slugs)
	for _, slug := range slices.Compact(slugs) {
		if w, err := p.other(slug); err == nil {
			projects = append(projects, w)
		}
	}
	return projects, lost
}

func (p *ProjectWorktrees) lockOf(agentID string) *sync.RWMutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.agents[agentID] == nil {
		p.agents[agentID] = &sync.RWMutex{}
	}
	return p.agents[agentID]
}

// makingOf tells whether worktrees of the agent are being made, in the project slug or, when it is "", in any.
func (p *ProjectWorktrees) makingOf(agentID, slug string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key := range p.making {
		if agent, project, _ := strings.Cut(key, "\x00"); agent == agentID && (slug == "" || project == slug) {
			return true
		}
	}
	return false
}

// made waits until no worktree of the agent is being made. It is false when one still is after wait.
func (p *ProjectWorktrees) made(agentID string, wait time.Duration) bool {
	for until := time.Now().Add(wait); p.makingOf(agentID, ""); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			return false
		}
	}
	return true
}

// Ensure makes the agent's worktrees in the projects slugs, and completes those that it has in others. It returns when
// they are made, and after wait at the latest: the rest is made in the background. What fails is a warning and is
// reported in missing for each requested slug that has no worktree yet.
func (p *ProjectWorktrees) Ensure(agentID, wrapperBranch string, slugs []string, wait time.Duration) ([]ProjectWorktree, []MissingProjectWorktree) {
	all := slices.Concat(slugs, p.othersOf(agentID))
	slices.Sort(all)
	var failMu sync.Mutex
	failed := map[string]MissingProjectWorktree{}
	var made sync.WaitGroup
	for _, slug := range slices.Compact(all) {
		if !projectSlug.MatchString(slug) {
			// Not the text itself in a field that leaves the container: it is no slug.
			p.logger.Warn("no worktree in a project: that is no slug", "reason", daemonlog.InvalidInput, "agentId", agentID, "target", slug)
			failMu.Lock()
			failed[slug] = MissingProjectWorktree{
				Slug:   slug,
				Code:   apigen.AgentProjectWorktreeMissingCodeInvalidSlug,
				Reason: "not a valid project slug",
			}
			failMu.Unlock()
			continue
		}
		if p.isOwn(slug) {
			continue
		}
		key := agentID + "\x00" + slug
		p.mu.Lock()
		p.making[key]++
		p.mu.Unlock()
		made.Add(1)
		go func() {
			defer made.Done()
			defer func() {
				if r := recover(); r != nil {
					p.logger.Error("no worktree in a project", "reason", daemonlog.Panicked, "agentId", agentID, "project", slug, "panic", daemonlog.Panic(r))
					failMu.Lock()
					failed[slug] = MissingProjectWorktree{
						Slug:   slug,
						Code:   apigen.AgentProjectWorktreeMissingCodeFailed,
						Reason: projectMissingReason(fmt.Errorf("%v", daemonlog.Panic(r))),
					}
					failMu.Unlock()
				}
				p.mu.Lock()
				if p.making[key]--; p.making[key] == 0 {
					delete(p.making, key)
				}
				p.mu.Unlock()
			}()
			if err := p.ensure(agentID, wrapperBranch, slug); err != nil {
				m := classifyProjectError(slug, err)
				logReason := daemonlog.GitFailed
				if m.Code == apigen.AgentProjectWorktreeMissingCodeNoOtherProjects {
					logReason = daemonlog.NotConfigured
				}
				p.logger.Warn("no worktree in a project", "reason", logReason, "agentId", agentID, "project", slug, "err", err)
				failMu.Lock()
				failed[slug] = m
				failMu.Unlock()
			}
		}()
	}
	done := make(chan struct{})
	go func() { made.Wait(); close(done) }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		p.logger.Warn("the worktrees in other projects are still being made; nobody waits for them any more", "reason", daemonlog.Timeout, "agentId", agentID)
	}
	worktrees := p.Worktrees(agentID, slugs)
	have := make(map[string]bool, len(worktrees))
	for _, w := range worktrees {
		have[w.Slug] = true
	}
	failMu.Lock()
	defer failMu.Unlock()
	var missing []MissingProjectWorktree
	for i, slug := range slugs {
		if slices.Contains(slugs[:i], slug) || have[slug] {
			continue
		}
		switch {
		case p.makingOf(agentID, slug):
			missing = append(missing, MissingProjectWorktree{
				Slug:   slug,
				Code:   apigen.AgentProjectWorktreeMissingCodeMaking,
				Reason: "still being made",
			})
		case !failed[slug].Code.IsZero():
			missing = append(missing, failed[slug])
		default:
			reason := "worktree was not created"
			if !p.own.Exists(agentID) {
				reason = "the agent was removed meanwhile"
			}
			missing = append(missing, MissingProjectWorktree{
				Slug:   slug,
				Code:   apigen.AgentProjectWorktreeMissingCodeFailed,
				Reason: reason,
			})
		}
	}
	return worktrees, missing
}

func (p *ProjectWorktrees) ensure(agentID, wrapperBranch, slug string) error {
	lock := p.lockOf(agentID)
	lock.RLock()
	defer lock.RUnlock()
	if !p.own.Exists(agentID) {
		return errors.New("the agent was removed meanwhile")
	}
	w, err := p.other(slug)
	if err != nil {
		return err
	}
	until := time.Now().Add(projectFetches)
	if !w.Exists(agentID) && !p.used(slug) {
		w.freshen(time.Now().Add(freshenFor))
	}
	_, err = w.ensureUntil(agentID, wrapperBranch, until)
	return err
}

// used tells whether an agent has a worktree in the project: OriginSync keeps its checkouts up to date then.
func (p *ProjectWorktrees) used(slug string) bool {
	return slices.ContainsFunc(p.own.AgentIDs(), func(id string) bool { return slices.Contains(p.othersOf(id), slug) })
}

// freshen fetches the default branch of each repository. Nothing did since the start of the daemon, and the worktrees
// begin there. What cannot be fetched begins at what the checkout has.
func (w *AgentWorktrees) freshen(until time.Time) {
	repos := w.Repositories()
	failed := make([]bool, len(repos))
	slots := make(chan struct{}, filledFetches)
	var fetching sync.WaitGroup
	for i, repo := range repos {
		fetching.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; fetching.Done() }()
			failed[i] = !w.refreshOrigin(repo, w.DirOf(repo), "", until)
		}()
	}
	fetching.Wait()
	if n := len(slices.DeleteFunc(failed, func(f bool) bool { return !f })); n > 0 {
		w.logger.Warn("not every repository of a project could be fetched; an agent begins there at what its checkout has",
			"reason", daemonlog.GitFailed, "project", w.project, "failed", n, "count", len(repos))
	}
}

// Worktrees lists those of the asked projects in which the agent has a whole worktree now.
func (p *ProjectWorktrees) Worktrees(agentID string, slugs []string) []ProjectWorktree {
	out := []ProjectWorktree{}
	others := p.othersOf(agentID)
	for i, slug := range slugs {
		w := p.own
		if slices.Contains(slugs[:i], slug) {
			continue
		} else if !p.isOwn(slug) {
			if !slices.Contains(others, slug) || p.makingOf(agentID, slug) {
				continue
			}
			var err error
			if w, err = p.other(slug); err != nil {
				continue
			}
		}
		if dir, err := w.WrapperDir(agentID); err == nil && w.Exists(agentID) {
			out = append(out, ProjectWorktree{Slug: slug, Directory: dir})
		}
	}
	return out
}

// Status is AgentWorktrees.Status for all projects, the own one first.
func (p *ProjectWorktrees) Status(agentID string) []RepoState {
	out := p.own.Status(agentID)
	for _, slug := range p.othersOf(agentID) {
		if w, err := p.other(slug); err == nil {
			out = append(out, w.Status(agentID)...)
		} else { // the submodules cannot be listed; what is lost says the cleanup check
			dir, _ := p.unchecked(slug).WrapperDir(agentID)
			state := repoWorktreeState(Repo{Name: slug + "-" + slug, DefaultBranch: "main"}, dir)
			state.ProjectSlug, state.Dirty = slug, true
			out = append(out, state)
		}
	}
	return out
}

// CleanupCheck is AgentWorktrees.CleanupCheck for all projects. The texts of another project's repositories begin
// with its slug. Worktrees that are being made keep the agent busy.
func (p *ProjectWorktrees) CleanupCheck(agentID string) CleanupCheck {
	check, _ := p.checkAll(agentID, time.Now().Add(askOrigins))
	return check
}

// CleanupCheckOfLast is CleanupCheck for the last agent of the workspace, with which the base clones go too. standing is
// an agent that works in those and has no worktree. others are further agents that the workspace is deleted with; what is
// theirs has their id, and worktrees of theirs that are being made make it busy too. Both parts run at once, and share the time for the origins.
func (p *ProjectWorktrees) CleanupCheckOfLast(agentID string, standing bool, others ...string) CleanupCheck {
	until := time.Now().Add(askOrigins)
	check, checked := CleanupCheck{Dirty: []string{}, Unpushed: []Leftover{}, InRelease: []Leftover{}}, map[string]bool{}
	own, base := make(chan struct{}), make(chan baseWork, 1)
	go func() {
		base <- p.own.lookIntoBase(until, func() map[string]bool { <-own; return checked })
	}()
	func() {
		defer close(own) // a panic must not leave the other one waiting
		if !standing {
			check, checked = p.checkAll(agentID, until)
		}
		for _, id := range others { // one after the other: they share the clones that they fetch in
			its, seen := p.checkAll(id, until)
			maps.Copy(checked, seen)
			check.Busy = check.Busy || its.Busy
			for _, d := range its.Dirty {
				check.Dirty = append(check.Dirty, ofAgent(d, id))
			}
			for _, l := range its.Unpushed {
				l.Repository = ofAgent(l.Repository, id)
				check.Unpushed = append(check.Unpushed, l)
			}
			for _, l := range its.InRelease {
				l.Repository = ofAgent(l.Repository, id)
				check.InRelease = append(check.InRelease, l)
			}
		}
	}()
	work := <-base
	check.Dirty, check.Unpushed = append(check.Dirty, work.dirty...), append(check.Unpushed, work.unpushed...)
	return check
}

// ofAgent marks an entry of a check as that of another agent. qits-workspaces looks for the mark.
func ofAgent(entry, agentID string) string { return entry + " (agent " + agentID + ")" }

// checkAll is CleanupCheck whose fetches end at the time until. It lists the git directories it looked at.
func (p *ProjectWorktrees) checkAll(agentID string, until time.Time) (CleanupCheck, map[string]bool) {
	slugs := p.othersOf(agentID)
	// At the same time, as the caller waits 30 s for all of them.
	checks, looked := make([]CleanupCheck, len(slugs)), make([]map[string]bool, len(slugs))
	var checking sync.WaitGroup
	for i, slug := range slugs {
		checking.Add(1)
		go func() {
			defer checking.Done()
			defer func() {
				if r := recover(); r != nil {
					checks[i] = CleanupCheck{Dirty: []string{slug + ": " + notRead("", daemonlog.Panic(r))}}
				}
			}()
			checks[i], looked[i] = p.checkOther(agentID, slug, until)
		}()
	}
	beside := slices.DeleteFunc(p.own.beside(agentID), func(dir string) bool {
		return slices.Contains(slugs, slugOfWrapper(filepath.Base(dir)))
	})
	all, seen := p.own.cleanupCheck(agentID, p.own.Repositories(), beside, until)
	checking.Wait()
	for i, check := range checks {
		all.Dirty = append(all.Dirty, check.Dirty...)
		all.Unpushed = append(all.Unpushed, check.Unpushed...)
		all.InRelease = append(all.InRelease, check.InRelease...)
		maps.Copy(seen, looked[i])
	}
	return all.WithBusy(p.makingOf(agentID, "")), seen
}

func (p *ProjectWorktrees) checkOther(agentID, slug string, until time.Time) (CleanupCheck, map[string]bool) {
	var repos []Repo
	w, err := p.other(slug)
	if err != nil {
		w = p.unchecked(slug)
	} else {
		repos = w.Repositories()
	}
	check, seen := w.cleanupCheck(agentID, repos, nil, until)
	for i := range check.Dirty {
		check.Dirty[i] = slug + ": " + check.Dirty[i]
	}
	for _, left := range [][]Leftover{check.Unpushed, check.InRelease} {
		for i := range left {
			left[i].ProjectSlug = slug
		}
	}
	return check, seen
}

// Remove deletes the agent's worktrees in all projects. The own one goes last: until then the agent is known, and
// a removal that was cut off can be asked for again.
func (p *ProjectWorktrees) Remove(agentID string) error {
	lock := p.lockOf(agentID)
	lock.Lock()
	defer lock.Unlock()
	for _, slug := range p.othersOf(agentID) {
		w, err := p.other(slug)
		if err != nil {
			// There is no clone to take it out of. git would ask the repository around it, if any.
			if err := os.RemoveAll(filepath.Join(p.own.AgentsRoot(), agentID, slug+"-"+slug)); err != nil {
				return err
			}
		} else if err := w.removeOther(agentID); err != nil {
			return err
		}
	}
	return p.own.Remove(agentID)
}

// worktreeFrom is a worktree that somebody has of the clone at dir or of a submodule in it, "" when there is none.
func worktreeFrom(dir string) string {
	gitDir := namedGitDir(dir)
	for _, clone := range append([]string{gitDir}, clonesBelow(gitDir)...) {
		entries, _ := os.ReadDir(filepath.Join(clone, "worktrees"))
		for _, e := range entries {
			text, err := os.ReadFile(filepath.Join(clone, "worktrees", e.Name(), "gitdir"))
			if git := strings.TrimSpace(string(text)); err == nil && filepath.IsAbs(git) && isThere(git) {
				return filepath.Dir(git)
			}
		}
	}
	return ""
}
