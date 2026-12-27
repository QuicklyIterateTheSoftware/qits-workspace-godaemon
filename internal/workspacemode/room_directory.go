package workspacemode

import (
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// The refinement sessions of all projects run in one workspace, that of the project qits (qits-5430). One
// whose item is of another project starts in the checkout of that project (other_projects.go), to read its
// CLAUDE.md and its code.

// projectCheckout is the checkout of another project, false when there is none now.
func (r *AgentRuntime) projectCheckout(slug string) (string, bool) {
	if r.otherProjects == "" || !projectSlug.MatchString(slug) {
		return "", false
	}
	dir := filepath.Join(r.otherProjects, slug)
	info, err := os.Lstat(dir)
	return dir, err == nil && info.IsDir() && hasGit(dir)
}

// standingDirectoryLocked is where a standing agent starts, and stays while its harness runs. It notes in
// agent.project whose checkout that is. What cannot be had is a warning, and the agent starts in the
// workspace's own checkout.
func (r *AgentRuntime) standingDirectoryLocked(agent *runtimeAgent, project string) string {
	if agent.directory != "" && r.runningLocked(agent) != nil {
		return agent.directory
	}
	agent.project = ""
	// Kimi resumes a session in no other directory, and the project's checkout may be missing at a later
	// start: its sessions stay in the one that is always there. So do those of a harness not known yet.
	if project == "" || agent.harness.IsZero() || agent.harness == apigen.AgentTypeKimi {
		return r.worktrees.Base()
	}
	dir, there := r.projectCheckout(project)
	switch {
	case there:
		agent.project = project
		return dir
	case !projectSlug.MatchString(project):
		r.logger.Warn("an agent's project is no slug; it starts in the workspace's own checkout",
			"reason", daemonlog.InvalidInput, "agentId", agent.agentID)
	default:
		r.logger.Warn("there is no checkout of an agent's project; it starts in the workspace's own",
			"reason", daemonlog.IOFailed, "agentId", agent.agentID, "project", project)
	}
	return r.worktrees.Base()
}

// StandingPath is the checkout that a standing agent works in.
func (r *AgentRuntime) StandingPath(agentID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.standingPathLocked(agentID)
}

func (r *AgentRuntime) standingPathLocked(agentID string) string {
	if agent := r.agents[agentID]; agent != nil && agent.directory != "" {
		return agent.directory
	}
	// Not started since the daemon was. The file names a slug and no path, since agents can write it.
	if stored, ok := r.readMetadata(agentID); ok {
		if dir, there := r.projectCheckout(stored.Project); there {
			return dir
		}
	}
	return r.worktrees.Base()
}

// bringSession gives the agent's directory the Claude session that it had in another one: the workspace's
// own checkout, or the project's when that one is missing now. It is linked, as takeOverFormerFolder does, so
// it is one file wherever the agent goes on. Antigravity names nothing by path.
func (r *AgentRuntime) bringSession(agent *runtimeAgent) {
	if agent.sessionID == "" || (!agent.harness.IsZero() && agent.harness != apigen.AgentTypeClaude) {
		return
	}
	from := r.sessionFiles.folderOf(agent.sessionID)
	if from == "" || from == claudeFolder(agent.directory) {
		return
	}
	if err := r.sessionFiles.link(from, agent.directory, agent.sessionID); err != nil {
		r.logger.Warn("the session of another directory could not be taken over",
			"reason", daemonlog.Because(err, daemonlog.IOFailed), "agentId", agent.agentID, "sessionId", agent.sessionID, "err", err)
	}
}

// folderOf is the folder of Claude Code that holds the session, "" when none does. Of several it is the one
// that was written last.
func (s *SessionFiles) folderOf(session string) string {
	file, ok := s.MainFile("", session)
	if !ok {
		return ""
	}
	projects := filepath.Join(s.claudeMount, ".claude", "projects")
	entries, _ := os.ReadDir(projects)
	found, written := "", time.Time{}
	for _, e := range entries {
		info, err := os.Lstat(filepath.Join(projects, e.Name(), filepath.Base(file)))
		// link takes a directory, and only such a name is its own folder's.
		if err != nil || info.Mode()&fs.ModeType != 0 || claudeFolder(e.Name()) != e.Name() {
			continue
		}
		if found == "" || info.ModTime().After(written) {
			found, written = e.Name(), info.ModTime()
		}
	}
	return found
}
