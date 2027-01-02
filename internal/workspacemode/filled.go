package workspacemode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

// Every workspace is filled before this daemon starts (qits-5400, qits-6179): qits-workspaces links
// the checkouts of all projects from the node's mirror, /workspace/base/<slug> for each wrapper. The
// daemon then clones nothing and only brings them up to date. An unfilled workspace is no longer
// cloned and fails provisioning explicitly.

// filledFetches is how many repositories are fetched at once.
const filledFetches = 8

// filledUpdateTime is how long the workspace may wait for the git host before it is ready as it was
// filled. The whole provisioning has 15 minutes, and a host that hangs would use them all.
var filledUpdateTime = 2 * time.Minute

// filledCheckout returns the checkout of env's own wrapper below base, or "" when nothing filled base. Its
// origin tells which one it is. One whose wrapper was renamed since still has the project in it, and one
// whose origin somebody edited has the project's name; provisionFilled sets both right.
func filledCheckout(base string, env ProvisionEnv) string {
	if !NameAddressed(env) || isJavaBlank(env.GitBaseURL) || hasGit(base) {
		return ""
	}
	gitBase := TrimTrailingSlash(strings.TrimSpace(env.GitBaseURL))
	own, dirs := RootURL(gitBase, env), filledCheckouts(base)
	for _, dir := range dirs {
		if repoOriginURL(dir) == own {
			return dir
		}
	}
	slug := env.RepoName[:len(env.RepoName)/2]
	if env.RepoName != slug+"-"+slug {
		return "" // no wrapper, and only those are filled
	}
	for _, dir := range dirs {
		if strings.HasPrefix(repoOriginURL(dir), gitBase+"/"+env.ProjectID+"/") {
			return dir
		}
	}
	for _, dir := range dirs {
		if filepath.Base(dir) == slug && !strings.HasPrefix(repoOriginURL(dir), gitBase+"/") {
			return dir
		}
	}
	// The filling leaves a wrapper out that has no commit yet. It is cloned where the filling would have put
	// it, also when it left all of them out: an empty base is there only after a filling.
	entries, err := os.ReadDir(base)
	filled := len(dirs) > 0 || err == nil && len(entries) == 0
	if dir := filepath.Join(base, slug); filled && projectSlug.MatchString(slug) && !hasGit(dir) {
		return dir
	}
	return ""
}

// filledCheckouts lists the wrappers below base.
func filledCheckouts(base string) []string {
	entries, _ := os.ReadDir(base)
	var dirs []string
	for _, e := range entries {
		if dir := filepath.Join(base, e.Name()); e.IsDir() && projectSlug.MatchString(e.Name()) && hasGit(dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func hasGit(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// failUnfilledProvision fails provisioning when the workspace was not filled from the node's git mirror before start.
func failUnfilledProvision(ctx context.Context, spans *telemetry.Spans, env ProvisionEnv, emit func(Message)) {
	_, span := spans.Start(ctx, telemetry.Provision, "repository", env.RepoName)
	defer span.End()
	span.Fail(daemonlog.NotConfigured)
	emit(ProvisionFailed{
		WorkspaceID: S(env.WorkspaceID),
		Message:     S("workspace was not filled from the node's git mirror before start"),
	})
}

// provisionFilled is provisionDir for a filled workspace whose own wrapper is at own. move takes each
// checkout that nobody changed to the head of its default branch; without it only the refs are
// fetched, because the followers of the releases move the checkouts.
func provisionFilled(ctx context.Context, spans *telemetry.Spans, own string, move bool, env ProvisionEnv, emit func(Message)) bool {
	return provisionWith(ctx, spans, own, env, emit, func(ctx context.Context, gitBase string) string {
		if !hasGit(own) {
			if why := provisionRoot(ctx, spans, own, gitBase, env, emit); why != "" {
				return why
			}
			updateFilled(filepath.Dir(own), gitBase, move, env, emit)
			return ""
		}
		_ = os.RemoveAll(scratchOf(own))
		if captureGit(HeadCommitArgv(own)).exit != 0 {
			return UnusableCheckoutPrefix + own + " is not a usable checkout: it has no HEAD commit"
		}
		removeStaleConfigLock(gitDirOf(own), emit)
		if origin := repoOriginURL(own); origin != RootURL(gitBase, env) {
			if tampered := GitConfigViolationsUnder(filepath.Join(own, ".git")); len(tampered) > 0 {
				emit(DaemonLog{Level: S("WARN"), Message: S(fmt.Sprintf("the origin of %s is not set right, as its git config carries settings the daemon never writes: %v", own, tampered))})
			} else {
				dropHalfClones(own, 0, emit) // git submodule sync fails on one
				if !AlignExistingCheckoutOrigin(own, gitBase, env, emit) {
					return "could not align the existing checkout with its project-scoped origin"
				}
			}
		}
		if why := completeRoot(own, time.Time{}, emit); why != "" {
			return why
		}
		updateFilled(filepath.Dir(own), gitBase, move, env, emit)
		return ""
	})
}

// updateFilled completes what was cut off, fetches every repository below base, then moves the checkouts. What fails is a warning:
// the checkout stays usable as it was filled. It returns after filledUpdateTime and the moves, which are
// local; submodules that are still being cloned then come later.
func updateFilled(base, gitBase string, move bool, env ProvisionEnv, emit func(Message)) {
	warn := func(format string, args ...any) {
		emit(DaemonLog{Level: S("WARN"), Message: S(RedactURLUserInfo(fmt.Sprintf(format, args...)))})
	}
	deadline := time.Now().Add(filledUpdateTime)
	type wrapper struct {
		dir string
		env ProvisionEnv
	}
	var wrappers []wrapper
	var repos []string
	for _, dir := range filledCheckouts(base) {
		rest, below := strings.CutPrefix(repoOriginURL(dir), gitBase+"/")
		project, name, named := strings.Cut(rest, "/")
		if !below || !named || project == "" || name == "" || strings.Contains(name, "/") {
			warn("%s is left as it is: its origin is no project's wrapper at the git host", dir)
			continue
		}
		its := env
		its.ProjectID, its.RepoName = project, name
		wrappers = append(wrappers, wrapper{dir, its})
		dropHalfClones(dir, 0, emit)
		if why := completeRoot(dir, deadline, emit); why != "" {
			warn("%s", why)
		}
		repos = append(repos, checkoutsIn(dir, 0, deadline, emit)...)
	}

	failures := make([]string, len(repos))
	slots := make(chan struct{}, filledFetches)
	var wg sync.WaitGroup
	for i, repo := range repos {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() {
				if r := recover(); r != nil {
					failures[i] = daemonlog.Panic(r)
				}
				<-slots
				wg.Done()
			}()
			failures[i] = fetchPastNode(repo, gitBase, time.Until(deadline))
		}()
	}
	wg.Wait()
	usable := map[string]bool{}
	for i, repo := range repos {
		usable[repo] = failures[i] == ""
		if failures[i] != "" {
			warn("%s stays as it was filled: %s", repo, failures[i])
		}
	}
	var lacking []func()
	missing := func(repo string, its ProvisionEnv) {
		lacking = append(lacking, func() { MaterializeMissingSubmodules(gitBase, its, repo, emit) })
	}
	for _, w := range wrappers {
		if !usable[w.dir] {
			continue
		}
		if move {
			before := gitlinks(w.dir)
			if why := toDefaultBranch(w.dir); why != "" {
				emit(DaemonLog{Level: S("INFO"), Message: S(w.dir + " is not moved: " + why)})
			}
			settleSubmodules(w.dir, w.env, before, usable, true, 0, missing, emit)
		} else {
			settleSubmodules(w.dir, w.env, nil, usable, false, 0, missing, emit)
		}
	}
	added := make(chan struct{})
	go func() {
		defer close(added)
		defer func() {
			if r := recover(); r != nil {
				warn("submodules could not be added: %s", daemonlog.Panic(r))
			}
		}()
		for _, add := range lacking {
			add()
		}
	}()
	select {
	case <-added:
	case <-time.After(time.Until(deadline)):
		if len(lacking) > 0 {
			warn("submodules that the mirror lacked are still being cloned; the workspace is ready without them")
		}
	}
	emit(DaemonLog{Level: S("INFO"), Message: S(fmt.Sprintf(
		"the workspace was filled before the start; fetched %d repositories of %d projects", len(repos), len(wrappers)))})
}

// checkoutsIn lists dir and every submodule below it that has a checkout, and completes those that were cut off
// while there is time.
func checkoutsIn(dir string, depth int, until time.Time, emit func(Message)) []string {
	out := []string{dir}
	if depth >= MaxSubmoduleDepth {
		return out
	}
	for path := range gitlinks(dir) {
		if sub := filepath.Join(dir, path); hasGit(sub) {
			if err := completeSubmodule(dir, path, until, emit); err != nil {
				emit(DaemonLog{Level: S("WARN"), Message: S("the submodule at " + sub + " is left as it is: " + err.Error())})
			}
			out = append(out, checkoutsIn(sub, depth+1, until, emit)...)
		}
	}
	return out
}

// fetchPastNode fetches repo from the git host itself: the node's mirror, which git is routed to, is
// what the checkout was filled from and may be behind. It returns why it failed.
func fetchPastNode(repo, gitBase string, timeout time.Duration) string {
	if timeout <= 0 {
		return "there was no time left to fetch it"
	}
	origin := repoOriginURL(repo)
	if !strings.HasPrefix(origin, gitBase+"/") {
		return "its origin is not at the git host"
	}
	if tampered := GitConfigViolations(repo, origin); len(tampered) > 0 {
		return fmt.Sprintf("its git config carries settings the daemon never writes: %v", gitConfigKeyNames(tampered))
	}
	// Each submodule has its own fetch: one that git starts from here would go to the mirror and could fail.
	// The longest url.<x>.insteadOf wins, so one with the whole address beats the node's routing.
	fetched := GitNetworkTimeout(repo, WorkspaceCredential(), timeout, "-c", "url."+origin+".insteadOf="+origin,
		"fetch", "--no-recurse-submodules", "--prune", "--quiet", "origin", "+refs/heads/*:refs/remotes/origin/*", OriginTagsRefspec)
	if !fetched.OK() {
		return "git fetch: " + gitsWord(fetched.Message())
	}
	return ""
}

// gitlinks are the commits the index of repo records for its submodules, by path.
func gitlinks(repo string) map[string]string {
	if _, err := os.Lstat(filepath.Join(repo, ".gitmodules")); err != nil {
		return nil
	}
	links, _ := readGitlinks(repo)
	return links
}

// readGitlinks is gitlinks for a repo that can lack its .gitmodules, with git's reason when the index cannot be read.
func readGitlinks(repo string) (map[string]string, error) {
	links := map[string]string{}
	listed := GitRunWithLimit(repo, nil, DefaultGitExecTimeout, 0, "ls-files", "--stage", "-z")
	if !listed.OK() {
		return links, fmt.Errorf("%s", gitsWord(listed.Stderr))
	}
	for line := range strings.SplitSeq(listed.Stdout, "\x00") {
		// <mode> <commit> <stage>\t<path>
		entry, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(entry)
		if ok && len(fields) == 3 && fields[0] == "160000" && IsConfinedSubmodulePath(path) {
			links[path] = fields[1]
		}
	}
	return links, nil
}

// unchanged tells whether nobody has edited or staged anything in repo. Its submodules answer for
// themselves.
func unchanged(repo string) bool {
	status := Git(repo, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	return status.OK() && status.Line() == "" &&
		Git(repo, "diff", "--cached", "--quiet", "--ignore-submodules=none").OK()
}

// lacksCommit is a submodule below repo whose checkout lacks the commit that repo records for it at
// revision, "" when each can follow.
func lacksCommit(repo, revision string, depth int) string {
	if depth >= MaxSubmoduleDepth {
		return ""
	}
	now := gitlinks(repo)
	for _, entry := range strings.Split(Git(repo, "ls-tree", "-r", "-z", revision).Stdout, "\x00") {
		// <mode> <type> <commit>\t<path>
		meta, path, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		sub := filepath.Join(repo, path)
		if len(fields) != 3 || fields[0] != "160000" || fields[2] == now[path] || !IsConfinedSubmodulePath(path) || !hasGit(sub) {
			continue
		}
		if !Git(sub, "cat-file", "-e", fields[2]+"^{commit}").OK() {
			return sub
		}
		if lacking := lacksCommit(sub, fields[2], depth+1); lacking != "" {
			return lacking
		}
	}
	return ""
}

// toDefaultBranch moves a wrapper that nobody changed to the fetched head of its default branch, and
// says why it did not. All or nothing: a submodule left behind by the wrapper would be taken for somebody's
// work at every later start.
func toDefaultBranch(repo string) string {
	branch := DefaultBranchOf(repo)
	if on := Git(repo, "symbolic-ref", "--quiet", "--short", "HEAD"); on.Line() != branch {
		return "it is not on " + branch
	}
	if !unchanged(repo) {
		return "it has changes"
	}
	if lacking := lacksCommit(repo, "origin/"+branch, 0); lacking != "" {
		return "the commit that it now records for " + lacking + " could not be fetched"
	}
	if merged := Git(repo, "merge", "--ff-only", "--quiet", "origin/"+branch); !merged.OK() {
		return gitsWord(merged.Message())
	}
	return ""
}

// settleSubmodules moves the submodules of repo that nobody touched to the commits repo now records,
// and hands to missing each repository in which some have no checkout, at every depth. before are the commits it recorded until now:
// a submodule at another one, or on a branch, is somebody's work and stays. Without move none moves.
func settleSubmodules(repo string, env ProvisionEnv, before map[string]string, usable map[string]bool, move bool, depth int, missing func(string, ProvisionEnv), emit func(Message)) {
	if depth >= MaxSubmoduleDepth {
		return
	}
	now := gitlinks(repo)
	var present []string
	for path := range now {
		if hasGit(filepath.Join(repo, path)) {
			present = append(present, path)
		}
	}
	if len(present) < len(now) {
		missing(repo, env)
	}
	for _, path := range present {
		sub := filepath.Join(repo, path)
		if !usable[sub] {
			continue // its config was refused or its commits are not here
		}
		links := gitlinks(sub)
		free := move && Git(sub, "rev-parse", "HEAD").Line() == before[path] && !Git(sub, "symbolic-ref", "--quiet", "HEAD").OK()
		if free && before[path] != now[path] {
			if !unchanged(sub) {
				free = false
			} else if moved := Git(sub, "checkout", "--quiet", "--detach", now[path]); !moved.OK() {
				free = false
				emit(DaemonLog{Level: S("WARN"), Message: S(sub + " is not moved to " + now[path] + ": " + gitsWord(moved.Message()))})
			}
		}
		settleSubmodules(sub, env, links, usable, free, depth+1, missing, emit)
	}
}
