package workspacemode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

// A workspace can be filled before this daemon starts (qits-5400): qits-workspaces links the
// checkouts of all projects from the node's mirror, /workspace/base/<slug> for each wrapper. The
// daemon then clones nothing and only brings them up to date. A workspace that nothing filled keeps
// the one checkout in /workspace/base, or in /workspace for the desk.

// filledFetches is how many repositories are fetched at once.
const filledFetches = 8

// filledCheckout returns the checkout of env's own wrapper below base, or "" when nothing filled base.
func filledCheckout(base string, env ProvisionEnv) string {
	if !NameAddressed(env) || isJavaBlank(env.GitBaseURL) || hasGit(base) {
		return ""
	}
	own := RootURL(TrimTrailingSlash(strings.TrimSpace(env.GitBaseURL)), env)
	for _, dir := range filledCheckouts(base) {
		if repoOriginURL(dir) == own {
			return dir
		}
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

// provisionFilled is provisionDir for a filled workspace whose own wrapper is at own. move takes each
// checkout that nobody changed to the head of its default branch; without it only the refs are
// fetched, because the followers of the releases move the checkouts.
func provisionFilled(ctx context.Context, spans *telemetry.Spans, own string, move bool, env ProvisionEnv, emit func(Message)) bool {
	return provisionWith(ctx, spans, own, env, emit, func(_ context.Context, gitBase string) string {
		if captureGit(HeadCommitArgv(own)).exit != 0 {
			return UnusableCheckoutPrefix + own + " is not a usable checkout: it has no HEAD commit"
		}
		updateFilled(filepath.Dir(own), gitBase, move, env, emit)
		return ""
	})
}

// updateFilled fetches every repository below base, then moves the checkouts. What fails is a warning:
// the checkout stays usable as it was filled.
func updateFilled(base, gitBase string, move bool, env ProvisionEnv, emit func(Message)) {
	warn := func(format string, args ...any) {
		emit(DaemonLog{Level: S("WARN"), Message: S(RedactURLUserInfo(fmt.Sprintf(format, args...)))})
	}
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
		repos = append(repos, checkoutsIn(dir, 0)...)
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
			failures[i] = fetchPastNode(repo, gitBase)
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
	for _, w := range wrappers {
		if !usable[w.dir] {
			continue
		}
		if move {
			before := gitlinks(w.dir)
			if why := toDefaultBranch(w.dir); why != "" {
				emit(DaemonLog{Level: S("INFO"), Message: S(w.dir + " is not moved: " + why)})
			}
			settleSubmodules(w.dir, gitBase, w.env, before, usable, true, 0, emit)
		} else {
			settleSubmodules(w.dir, gitBase, w.env, nil, usable, false, 0, emit)
		}
	}
	emit(DaemonLog{Level: S("INFO"), Message: S(fmt.Sprintf(
		"the workspace was filled before the start; fetched %d repositories of %d projects", len(repos), len(wrappers)))})
}

// checkoutsIn lists dir and every submodule below it that has a checkout.
func checkoutsIn(dir string, depth int) []string {
	out := []string{dir}
	if depth >= MaxSubmoduleDepth {
		return out
	}
	for path := range gitlinks(dir) {
		if sub := filepath.Join(dir, path); hasGit(sub) {
			out = append(out, checkoutsIn(sub, depth+1)...)
		}
	}
	return out
}

// fetchPastNode fetches repo from the git host itself: the node's mirror, which git is routed to, is
// what the checkout was filled from and may be behind. It returns why it failed.
func fetchPastNode(repo, gitBase string) string {
	origin := repoOriginURL(repo)
	if !strings.HasPrefix(origin, gitBase+"/") {
		return "its origin is not at the git host"
	}
	if tampered := GitConfigViolations(repo, origin); len(tampered) > 0 {
		return fmt.Sprintf("its git config carries settings the daemon never writes: %v", gitConfigKeyNames(tampered))
	}
	// The longest url.<x>.insteadOf wins, so one with the whole address beats the node's routing.
	fetched := GitNetwork(repo, WorkspaceCredential(), "-c", "url."+origin+".insteadOf="+origin,
		"fetch", "--prune", "--quiet", "origin", "+refs/heads/*:refs/remotes/origin/*", OriginTagsRefspec)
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
	links := map[string]string{}
	for _, line := range strings.Split(Git(repo, "ls-files", "--stage", "-z").Stdout, "\x00") {
		// <mode> <commit> <stage>\t<path>
		entry, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(entry)
		if ok && len(fields) == 3 && fields[0] == "160000" && IsConfinedSubmodulePath(path) {
			links[path] = fields[1]
		}
	}
	return links
}

// unchanged tells whether nobody has edited or staged anything in repo. Its submodules answer for
// themselves.
func unchanged(repo string) bool {
	status := Git(repo, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	return status.OK() && status.Line() == "" &&
		Git(repo, "diff", "--cached", "--quiet", "--ignore-submodules=none").OK()
}

// toDefaultBranch moves a wrapper that nobody changed to the fetched head of its default branch, and
// says why it did not.
func toDefaultBranch(repo string) string {
	branch := DefaultBranchOf(repo)
	if on := Git(repo, "symbolic-ref", "--quiet", "--short", "HEAD"); on.Line() != branch {
		return "it is not on " + branch
	}
	if !unchanged(repo) {
		return "it has changes"
	}
	if merged := Git(repo, "merge", "--ff-only", "--quiet", "origin/"+branch); !merged.OK() {
		return gitsWord(merged.Message())
	}
	return ""
}

// settleSubmodules moves the submodules of repo that nobody touched to the commits repo now records,
// and adds those that have no checkout, at every depth. before are the commits it recorded until now:
// a submodule at another one, or on a branch, is somebody's work and stays. Without move none moves.
func settleSubmodules(repo, gitBase string, env ProvisionEnv, before map[string]string, usable map[string]bool, move bool, depth int, emit func(Message)) {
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
		MaterializeMissingSubmodules(gitBase, env, repo, emit)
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
		settleSubmodules(sub, gitBase, env, links, usable, free, depth+1, emit)
	}
}
