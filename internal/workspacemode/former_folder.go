package workspacemode

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// Claude Code names its folder of sessions and memory after the working directory. In a filled
// workspace (filled.go) that is /workspace/base/<slug> and no longer /workspace/base, or /workspace for the
// desk, so an agent there takes over what the former folder holds. The volume is shared with workspaces
// that still use the former one, so nothing there is moved or deleted. Its memory is only read. A session is
// hard-linked: what the agent goes on to write is in the former folder too.

const (
	memoryIndexFile = "MEMORY.md"
	// memoryTaken and the former folder name the file that says that its memory was taken over. It is a
	// memory file itself, so that it reaches the project's other machines with the memory: taken over
	// again there, what an agent has deleted since would be back.
	memoryTaken = "qits-taken-over"
)

// formerBase is where the checkout of a filled workspace was before workspaces were filled, else blank.
func (r *Runtime) formerBase() string {
	switch {
	case !r.filled:
		return ""
	case r.cfg.ReleaseCheckout:
		return r.workspaceDir
	}
	return filepath.Dir(r.baseDir)
}

// claudeFolder is the name of Claude Code's folder for a working directory.
func claudeFolder(directory string) string {
	return nonAlnumPattern.ReplaceAllString(directory, "-")
}

// takeOverFormerFolder gives an agent in the filled checkout the memory and the session it had at the
// former path. It runs before each launch and not once at the start, as qits-workspaces brings the
// memory only then. What fails is a warning: the agent starts anyway.
func (r *AgentRuntime) takeOverFormerFolder(agent *runtimeAgent) {
	if r.formerBase == "" || agent.directory != r.worktrees.Base() ||
		(!agent.harness.IsZero() && agent.harness != apigen.AgentTypeClaude) {
		return
	}
	if r.memory != nil {
		if err := r.memory.takeOver(claudeFolder(r.formerBase), claudeFolder(agent.directory)); err != nil {
			r.logger.Warn("the memory of the former path could not be taken over",
				"reason", daemonlog.Because(err, daemonlog.IOFailed), "agentId", agent.agentID, "err", err)
		}
	}
	if agent.sessionID != "" {
		if err := r.sessionFiles.link(r.formerBase, agent.directory, agent.sessionID); err != nil {
			r.logger.Warn("the session of the former path could not be taken over",
				"reason", daemonlog.Because(err, daemonlog.IOFailed), "agentId", agent.agentID, "sessionId", agent.sessionID, "err", err)
		}
	}
}

// keptAtFormerBase tells whether a Kimi session belongs to the former path. Kimi refuses to resume it
// anywhere else, and its state names absolute paths, so it is not taken over.
func (r *AgentRuntime) keptAtFormerBase(directory, session string) bool {
	if r.formerBase == "" || directory != r.worktrees.Base() {
		return false
	}
	info, err := os.Stat(filepath.Join(r.claudeMount, ".kimi-code",
		codingagents.NewKimiCodeAgent().SubagentsDir(r.formerBase, session)))
	return err == nil && info.IsDir()
}

// link gives a session of the directory from the same files in the directory to. Hard links, since a
// session can have hundreds of megabytes: they take no time and no space. A session has one agent, so
// no two processes write to it. The session's main file comes last: with it the session is there.
func (s *SessionFiles) link(from, to, session string) error {
	source, ok := s.MainFile(from, session)
	if !ok {
		return nil
	}
	target, _ := s.MainFile(to, session)
	if _, err := os.Lstat(target); err == nil {
		return nil
	}
	if info, err := os.Lstat(source); err != nil || !info.Mode().IsRegular() {
		return nil // no session of the former path
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	// Its subagents and tool results lie in a folder of its name.
	beside := strings.TrimSuffix(source, ".jsonl")
	err := filepath.WalkDir(beside, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		into := filepath.Join(strings.TrimSuffix(target, ".jsonl"), strings.TrimPrefix(path, beside))
		switch {
		case d.IsDir():
			return os.MkdirAll(into, 0o700)
		case d.Type().IsRegular():
			return linkOnce(path, into)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return linkOnce(source, target)
}

func linkOnce(source, target string) error {
	if err := os.Link(source, target); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// takeOver copies the memory of the folder from into the folder to, once. The folder to may have some
// already: the desk and the project's agents had a folder each, and now have the same. So a file of
// another text gets the former folder's name added, and so does the index.
func (m *MemoryFiles) takeOver(from, to string) error {
	taken := to + "/" + memoryTaken + from + ".md"
	if _, err := m.Read(taken); err == nil {
		return nil
	}
	dir, err := m.folder(from, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return !validMemoryFile(name) })
	if len(names) == 0 {
		return nil // and not noted: qits-workspaces may bring some later
	}
	slices.Sort(names)

	index, renamed := "", []string{}
	for _, name := range names {
		file, err := readMemoryFile(dir, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			m.logger.Warn("a memory file of the former path is not taken over", "reason", daemonlog.InvalidInput, "path", from+"/"+name)
			continue
		}
		if name == memoryIndexFile {
			index = file.raw
			continue
		}
		_, err = m.Write(to+"/"+name, file.raw, file.modifiedAt, nil)
		if errors.Is(err, errMemoryFileChanged) || errors.Is(err, errMemoryFileSkipped) { // there is one already
			if held, readErr := m.Read(to + "/" + name); readErr == nil && held.Sha256 == file.sha256 {
				continue
			}
			other := strings.TrimSuffix(name, ".md") + from + ".md"
			renamed = append(renamed, "]("+name, "]("+other)
			_, err = m.Write(to+"/"+other, file.raw, file.modifiedAt, nil)
		}
		if err = m.passOver(from+"/"+name, err); err != nil {
			return err
		}
	}
	err = m.addIndex(from, to, strings.NewReplacer(renamed...).Replace(index))
	if err = m.passOver(from+"/"+memoryIndexFile, err); err != nil {
		return err
	}
	_, err = m.Write(taken, "The platform keeps this file: the memory of the folder "+from+" was taken over into this one. "+
		"Without it that happens again.\n", time.Now(), nil)
	if errors.Is(err, errMemoryFileChanged) { // another workspace was as fast
		return nil
	}
	return err
}

// passOver logs a refusal of one file and goes on without it: else each launch would begin again, and bring
// back what an agent has deleted since. Any other error, such as a full disk, ends this attempt.
func (m *MemoryFiles) passOver(path string, err error) error {
	var refused *MemoryFileError
	switch {
	case errors.Is(err, errMemoryFileChanged): // an earlier attempt, or another workspace, wrote it
		return nil
	case errors.As(err, &refused) && !errors.Is(err, errNoMemoryVolume):
		m.logger.Warn("a memory file of the former path is not taken over", "reason", daemonlog.InvalidInput, "path", path, "err", err)
		return nil
	}
	return err
}

// addIndex gives the folder to the index of the folder from. When it has one already, the other becomes a
// file of its own and the index one line that links to it, the first, as Claude Code loads only about the
// first 200.
func (m *MemoryFiles) addIndex(from, to, index string) error {
	if index == "" {
		return nil
	}
	path := to + "/" + memoryIndexFile
	_, err := m.Write(path, index, time.Now(), nil)
	if !errors.Is(err, errMemoryFileChanged) && !errors.Is(err, errMemoryFileSkipped) {
		return err
	}
	other := strings.TrimSuffix(memoryIndexFile, ".md") + from + ".md"
	link := "- [More memory](" + other + "): the index of what was remembered in the folder " + from + "\n"
	for range 3 { // an agent may write it meanwhile
		held, readErr := m.held(to, memoryIndexFile)
		if readErr == nil && (held.raw == index || strings.Contains(held.raw, "]("+other+")")) {
			return nil
		}
		if _, err = m.Write(to+"/"+other, index, time.Now(), nil); err != nil && !errors.Is(err, errMemoryFileChanged) {
			return err
		}
		if readErr != nil {
			return readErr
		}
		if _, err = m.Write(path, link+held.raw, time.Now(), &held.sha256); !errors.Is(err, errMemoryFileChanged) {
			return err
		}
	}
	return err
}

// held is a file as it lies on the volume, unmasked.
func (m *MemoryFiles) held(folder, name string) (*memoryFile, error) {
	dir, err := m.folder(folder, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return readMemoryFile(dir, name)
}
