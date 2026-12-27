package workspacemode

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// itemOf is a worktree as `qits worktree` makes it for an item, from the clone at the path clone below the bases.
func (x *manyProjects) itemOf(item, repository string, clone ...string) string {
	x.t.Helper()
	dir := x.path("worktrees", item, repository)
	runTestGit(x.t, x.path(clone...), "worktree", "add", "--quiet", "--no-track", "-b", "ticket/"+item, dir, "origin/main")
	return dir
}

// A standing agent works on items of every project (qits-5421).
func TestAStandingAgentsWorkIsPushedInEveryProject(t *testing.T) {
	x := newManyProjects(t)
	dirs := map[string]string{ // by the repository at the git host
		"p-1/whole-whole": x.itemOf("whole-3", "whole-whole", "whole"),
		"p-1/part":        x.itemOf("whole-3", "part", "whole", "components/part"),
		"p-2/other-other": x.itemOf("other-4", "other-other", "other"),
		"p-2/part":        x.itemOf("other-4", "part", "other", "components/part"),
	}
	heads := map[string]string{}
	for repository, dir := range dirs {
		heads[repository] = x.commit(dir)
	}
	branch := func(repository string) string {
		item := "whole-3"
		if strings.HasPrefix(repository, "p-2") {
			item = "other-4"
		}
		return strings.TrimSpace(runTestGit(t, filepath.Join(x.git, repository), "for-each-ref", "--format=%(objectname)", "refs/heads/ticket/"+item))
	}
	x.sync.PushCycle()
	for repository := range dirs {
		if at := branch(repository); at != "" {
			t.Errorf("without a standing agent %s was pushed: %s", repository, at)
		}
	}
	x.sync.SetStandingAgents(func() []string { return []string{"stand-1"} })
	pushed := x.sync.PushCycle()
	for repository, head := range heads {
		if at := branch(repository); at != head {
			t.Errorf("%s is at %q, not at %s", repository, at, head)
		}
	}
	var said []string
	for _, p := range pushed {
		said = append(said, V(p.AgentID)+" "+V(p.ProjectSlug)+" "+V(p.Repository))
	}
	slices.Sort(said)
	if !slices.Equal(said, []string{"stand-1 other other-other", "stand-1 other part", "stand-1 whole part", "stand-1 whole whole-whole"}) {
		t.Errorf("told %q", said)
	}
	if again := x.sync.PushCycle(); len(again) != 0 {
		t.Errorf("pushed again: %v", again)
	}
}

func TestAnItemsWorktreeHasItsProjectFetched(t *testing.T) {
	x := newManyProjects(t)
	x.itemOf("other-4", "part", "other", "components/part") // the wrapper's was removed
	newest := x.push("p-2/part", newFile(t))
	x.sync.FetchAll()
	if at := strings.TrimSpace(runTestGit(t, x.path("other", "components/part"), "rev-parse", "origin/main")); at != newest {
		t.Errorf("origin/main is at %s, not at %s", at, newest)
	}
}

func TestOnlyAWorktreeOfACheckoutPutsItsProjectInUse(t *testing.T) {
	x := newManyProjects(t)
	writeTestFile(t, x.path("worktrees", "other-1", "a", ".git"), "gitdir: "+x.path("..", "elsewhere", ".git/worktrees/a")+"\n")
	writeTestFile(t, x.path("worktrees", "other-1", "b", ".git"), "gitdir: "+x.path("other", "components")+"\n")
	writeTestFile(t, x.path("worktrees", "other-1", "c", "README.md"), "")
	x.itemOf("whole-3", "whole-whole", "whole")
	if projects, lost := x.rt.projects.inUse(); len(projects) != 1 || len(lost) != 0 {
		t.Errorf("in use: %v, %v", projects, lost)
	}
}

// The check of the whole workspace, which the end of a worker asks for, sees the worktrees of every project.
func TestAnItemsWorkInAnotherProjectIsLeftOver(t *testing.T) {
	x := newManyProjects(t)
	x.commit(x.itemOf("other-4", "part", "other", "components/part"))
	left := func() string {
		check := x.rt.projects.CleanupCheckOfLast("stand-1", true)
		var said []string
		for _, l := range check.Unpushed {
			said = append(said, l.Repository+" "+V(l.Branch))
		}
		return strings.Join(append(said, check.Dirty...), ", ")
	}
	if said := left(); !strings.Contains(said, "ticket/other-4") {
		t.Errorf("left %q", said)
	}
	x.sync.SetStandingAgents(func() []string { return []string{"stand-1"} })
	x.sync.PushCycle()
	if said := left(); said != "" {
		t.Errorf("left after the push %q", said)
	}
}
