package workspacemode

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// SIGKILLExit is 128 + SIGKILL(9): what a shell and the registry report for signal 9.
const SIGKILLExit = 137

// KillWatchOwner identifies who an agent command ran for and whether this daemon stopped it.
// StoppedBy is "remove", "yield", or "".
type KillWatchOwner struct {
	AgentID   string
	StoppedBy string
}

// AgentKillWatch scans CommandStore on command lifecycle transitions to detect
// agent harnesses killed by OOM/SIGKILL, emit AgentHarnessExit for every settled
// agent command, and read the harness's Remote Control log on exit.
//
// 1:1 port of Java's AgentKillWatch.
type AgentKillWatch struct {
	store           *commands.CommandStore
	cgroup          *CgroupMemory
	onKilled        func(commandID, hookEvent string, exitCode int, message string)
	owners          func(commandID string) *KillWatchOwner
	onExit          func(exit AgentHarnessExit)
	claudeConfigDir string
	now             func() time.Time
	logger          *slog.Logger

	mu        sync.Mutex
	baselines map[string]int64
	settled   map[string]struct{}
}

// NewAgentKillWatch creates an AgentKillWatch.
func NewAgentKillWatch(
	store *commands.CommandStore,
	cgroup *CgroupMemory,
	onKilled func(commandID, hookEvent string, exitCode int, message string),
	owners func(commandID string) *KillWatchOwner,
	onExit func(exit AgentHarnessExit),
	claudeConfigDir string,
) *AgentKillWatch {
	if owners == nil {
		owners = func(string) *KillWatchOwner { return nil }
	}
	if onExit == nil {
		onExit = func(AgentHarnessExit) {}
	}
	if onKilled == nil {
		onKilled = func(string, string, int, string) {}
	}
	return &AgentKillWatch{
		store:           store,
		cgroup:          cgroup,
		onKilled:        onKilled,
		owners:          owners,
		onExit:          onExit,
		claudeConfigDir: claudeConfigDir,
		now:             time.Now,
		logger:          slog.Default(),
		baselines:       make(map[string]int64),
		settled:         make(map[string]struct{}),
	}
}

// SetLogger overrides the logger used for exit and kill lines.
func (w *AgentKillWatch) SetLogger(logger *slog.Logger) {
	if logger != nil {
		w.mu.Lock()
		w.logger = logger
		w.mu.Unlock()
	}
}

// CommandsChanged baselines newly running agent commands and reports any agent
// command that finished since the previous scan.
func (w *AgentKillWatch) CommandsChanged() {
	if w == nil || w.store == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scanLocked()
}

func (w *AgentKillWatch) scanLocked() {
	cmds := w.store.ListByLaunchedAtDesc()
	present := make(map[string]struct{}, len(cmds))
	for _, cmd := range cmds {
		present[cmd.ID] = struct{}{}
		if cmd.AgentType == "" {
			continue
		}
		if _, done := w.settled[cmd.ID]; done {
			continue
		}
		if cmd.IsRunning() {
			if _, ok := w.baselines[cmd.ID]; !ok {
				baseline := int64(-1)
				if w.cgroup != nil {
					if v, readable := w.cgroup.OOMKills(); readable {
						baseline = v
					}
				}
				w.baselines[cmd.ID] = baseline
			}
			continue
		}
		w.settled[cmd.ID] = struct{}{}
		baseline, hadBaseline := w.baselines[cmd.ID]
		delete(w.baselines, cmd.ID)
		owner := w.owners(cmd.ID)
		remote := w.remoteOutcome(cmd, owner)
		w.logExit(cmd, owner, remote)
		at := w.now().UTC()
		w.onExit(killWatchExitFrame(cmd, owner, at, remote))
		if isAgentKilled(cmd) {
			w.reportKillLocked(cmd, baseline, hadBaseline)
		}
	}
	for id := range w.baselines {
		if _, ok := present[id]; !ok {
			delete(w.baselines, id)
		}
	}
	for id := range w.settled {
		if _, ok := present[id]; !ok {
			delete(w.settled, id)
		}
	}
}

func isAgentKilled(cmd commands.Command) bool {
	return cmd.Status == apigen.CommandStatusExited &&
		cmd.ExitCode != nil &&
		*cmd.ExitCode == SIGKILLExit
}

var (
	launchSessionSafePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	allDotsPattern           = regexp.MustCompile(`^\.+$`)
)

// killWatchLaunchSession returns the command's launch session id (the first entry
// of AgentSessions) when it is safe to use as a file name, or "" otherwise.
func killWatchLaunchSession(cmd commands.Command) string {
	if len(cmd.AgentSessions) == 0 {
		return ""
	}
	id := cmd.AgentSessions[0].SessionID
	if id == "" || !launchSessionSafePattern.MatchString(id) || allDotsPattern.MatchString(id) {
		return ""
	}
	return id
}

func (w *AgentKillWatch) remoteOutcome(cmd commands.Command, owner *KillWatchOwner) *codingagents.RemoteControlOutcome {
	if w.claudeConfigDir == "" || owner == nil || owner.AgentID == "" {
		return nil
	}
	agentType, ok := codingagents.ParseAgentType(cmd.AgentType)
	if ok && agentType == apigen.AgentTypeAgy {
		mount := filepath.Dir(w.claudeConfigDir)
		outcome, found := codingagents.AgyRemoteControlOutcome(mount, cmd.ID)
		codingagents.PruneAgyRemoteControlLogs(mount, w.now())
		if !found {
			return nil
		}
		return &outcome
	}
	if !ok || agentType != apigen.AgentTypeClaude {
		return nil
	}
	session := killWatchLaunchSession(cmd)
	if session == "" {
		return nil
	}
	logPath := codingagents.ResolveRemoteControlLog(w.claudeConfigDir, codingagents.ContainerCwd, session)
	outcome, found := codingagents.ReadRemoteControlLog(logPath)
	if !found {
		return nil
	}
	codingagents.CompactRemoteControlLog(logPath)
	return &outcome
}

func killWatchExitFrame(
	cmd commands.Command,
	owner *KillWatchOwner,
	at time.Time,
	remote *codingagents.RemoteControlOutcome,
) AgentHarnessExit {
	var agentID *string
	var by string
	if owner != nil {
		if owner.AgentID != "" {
			agentID = S(owner.AgentID)
		}
		by = owner.StoppedBy
	}
	stoppedBy := StoppedBySelf
	switch by {
	case "remove":
		stoppedBy = StoppedByDaemonRemove
	case "yield":
		stoppedBy = StoppedByDaemonYield
	default:
		if isAgentKilled(cmd) {
			stoppedBy = StoppedByKilled
		}
	}
	var status *string
	if !cmd.Status.IsZero() {
		status = S(cmd.Status.String())
	}
	var exitCode *int
	if cmd.ExitCode != nil {
		ec := *cmd.ExitCode
		exitCode = &ec
	}
	var agentType *string
	if cmd.AgentType != "" {
		agentType = S(cmd.AgentType)
	}
	frame := AgentHarnessExit{
		AgentID:   agentID,
		CommandID: S(cmd.ID),
		AgentType: agentType,
		Status:    status,
		ExitCode:  exitCode,
		StoppedBy: S(stoppedBy),
		At:        &at,
	}
	if remote != nil {
		if remote.Session != "" {
			frame.RemoteSession = S(remote.Session)
		}
		if remote.Archive != "" {
			frame.RemoteArchive = S(remote.Archive)
		}
	}
	return frame
}

func (w *AgentKillWatch) logExit(cmd commands.Command, owner *KillWatchOwner, remote *codingagents.RemoteControlOutcome) {
	if owner == nil {
		owner = &KillWatchOwner{}
	}
	exitCode := -1
	if cmd.ExitCode != nil {
		exitCode = *cmd.ExitCode
	}
	archive := ""
	if remote != nil {
		archive = remote.Archive
	}
	w.logger.Info("agent harness exited", "agentId", owner.AgentID, "harness", cmd.AgentType,
		"kind", cmd.Kind.String(), "commandId", cmd.ID, "status", cmd.Status.String(), "exitCode", exitCode,
		"stoppedBy", owner.StoppedBy, "remoteArchive", archive)
	if remote != nil && !remote.Archived() {
		w.logger.Warn("remote session was not archived", "reason", daemonlog.RemoteSessionOpen,
			"agentId", owner.AgentID, "commandId", cmd.ID, "remoteSession", remote.Session, "remoteArchive", archive)
	}
}

func (w *AgentKillWatch) reportKillLocked(cmd commands.Command, baseline int64, hadBaseline bool) {
	var oomNow int64
	var hasNow bool
	if w.cgroup != nil {
		oomNow, hasNow = w.cgroup.OOMKills()
	}
	before := int64(0)
	if hadBaseline {
		before = baseline
	}
	oom := hasNow && before >= 0 && oomNow > before
	limit := ""
	capBytes := int64(0)
	if w.cgroup != nil {
		if known, ok := w.cgroup.LimitBytes(); ok {
			capBytes = known
			limit = ", memory cap " + DescribeMemoryBytes(capBytes)
		}
	}
	how := "SIGKILL"
	event := EventKilled
	reason := daemonlog.Killed
	if oom {
		how = "the out-of-memory killer"
		event = EventOomKilled
		reason = daemonlog.OOMKilled
	}
	message := fmt.Sprintf("the %s agent (%s command %s) was killed by %s (exit code %d%s)",
		cmd.AgentType, cmd.Kind, cmd.ID, how, SIGKILLExit, limit)
	w.logger.Warn("agent harness was killed", "reason", reason, "harness", cmd.AgentType,
		"kind", cmd.Kind.String(), "commandId", cmd.ID, "exitCode", SIGKILLExit, "memoryCapBytes", capBytes)
	w.onKilled(cmd.ID, event, SIGKILLExit, message)
}
