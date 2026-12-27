package workspacemode

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/telemetry"
)

// Provisioner constants mirroring Java's Provisioner.
const (
	ProvisionWorkspaceDir              = "/workspace"
	ProvisionBaseDir                   = "/workspace/base"
	MaxSubmoduleDepth                  = 10
	UnusableCheckoutPrefix             = "the existing checkout at "
	PartialCloneFilter                 = "--filter=blob:none"
	DefaultLowSpeedLimitBytesPerSecond = 1000
	DefaultLowSpeedTimeSeconds         = 300
	provisionReadBufferSize            = 4096
	provisionCaptureTimeout            = 30 * time.Second
)

// LowSpeedLimitBytesPerSecond and LowSpeedTimeSeconds configure GIT_HTTP_LOW_SPEED_*
// for streaming clones and GitNetwork calls.
var (
	LowSpeedLimitBytesPerSecond atomic.Int64
	LowSpeedTimeSeconds         atomic.Int64
)

func init() {
	LowSpeedLimitBytesPerSecond.Store(DefaultLowSpeedLimitBytesPerSecond)
	LowSpeedTimeSeconds.Store(DefaultLowSpeedTimeSeconds)
}

// ProvisionEnv carries the identity and coordinates for self-provisioning.
type ProvisionEnv struct {
	WorkspaceID string
	RepoID      string
	ProjectID   string
	RepoName    string
	GitBaseURL  string
}

// Submodule represents a parsed .gitmodules entry.
type Submodule struct {
	Name string
	Path string
}

// Provision clones and submodule-materializes ProvisionBaseDir, emitting streamed output
// and exactly one terminal Provisioned or ProvisionFailed message.
func Provision(env ProvisionEnv, emit func(Message)) bool {
	return ProvisionDir(ProvisionBaseDir, env, emit)
}

// ProvisionDir clones and submodule-materializes workspaceDir using env.
// It never panics; failures emit ProvisionFailed and return false.
func ProvisionDir(workspaceDir string, env ProvisionEnv, emit func(Message)) (ok bool) {
	return provisionDir(context.Background(), nil, workspaceDir, env, emit)
}

// provisionDir is ProvisionDir with a span for the whole and for each large step.
func provisionDir(ctx context.Context, spans *telemetry.Spans, workspaceDir string, env ProvisionEnv, emit func(Message)) (ok bool) {
	return provisionWith(ctx, spans, workspaceDir, env, emit, func(ctx context.Context, gitBase string) string {
		return provisionRoot(ctx, spans, workspaceDir, gitBase, env, emit)
	})
}

// provisionWith reports what provision made of workspaceDir. provision returns why it failed.
func provisionWith(ctx context.Context, spans *telemetry.Spans, workspaceDir string, env ProvisionEnv, emit func(Message), provision func(ctx context.Context, gitBase string) string) (ok bool) {
	ctx, span := spans.Start(ctx, telemetry.Provision, "repository", env.RepoName)
	defer span.End()
	defer func() {
		if r := recover(); r != nil {
			emit(ProvisionFailed{
				WorkspaceID: S(env.WorkspaceID),
				Message:     S("self-provision error: " + daemonlog.Panic(r)),
			})
			ok = false
		}
	}()
	gitBase := GitBase(env, emit)
	if gitBase == "" {
		span.Fail(daemonlog.NotConfigured)
		emit(ProvisionFailed{
			WorkspaceID: S(env.WorkspaceID),
			Message: S("no git host: qits.workspace-daemon.git-base-url" +
				" (QITS_WORKSPACE_DAEMON_GIT_BASE_URL) is unset"),
		})
		return false
	}
	if failure := provision(ctx, gitBase); failure != "" {
		span.Fail(daemonlog.GitFailed)
		emit(ProvisionFailed{
			WorkspaceID: S(env.WorkspaceID),
			Message:     S(failure),
		})
		return false
	}
	emit(Provisioned{
		WorkspaceID: S(env.WorkspaceID),
		Head:        S(repoHead(workspaceDir)),
	})
	span.Succeed()
	return true
}

func provisionRoot(ctx context.Context, spans *telemetry.Spans, workspaceDir, gitBase string, env ProvisionEnv, emit func(Message)) string {
	gitPath := filepath.Join(workspaceDir, ".git")
	if _, err := os.Stat(gitPath); err == nil {
		_ = os.RemoveAll(scratchOf(workspaceDir)) // its files are no config, but one can have the name
		emit(DaemonLog{
			Level:   S("INFO"),
			Message: S(workspaceDir + " already checked out — skipping root clone, re-checking submodules."),
		})
		tampered := GitConfigViolationsUnder(gitPath)
		if len(tampered) > 0 {
			if neverCheckedOut(workspaceDir) {
				return UnusableCheckoutPrefix + workspaceDir + " is a clone that was cut off during its checkout, and it is not" +
					fmt.Sprintf(" completed, as its git config carries settings the daemon never writes: %v", tampered)
			}
			emit(DaemonLog{
				Level:   S("WARN"),
				Message: S(fmt.Sprintf("the base clone's git config carries settings the daemon never writes, so it is not re-checked: %v", tampered)),
			})
			return ""
		}
		if captureGit(HeadCommitArgv(workspaceDir)).exit != 0 {
			return UnusableCheckoutPrefix +
				workspaceDir +
				" is not a usable checkout: it has no HEAD commit, the trace of a clone that was cut off"
		}
		removeStaleConfigLock(gitDirOf(workspaceDir), emit)
		dropHalfClones(workspaceDir, 0, emit) // git submodule sync fails on one
		if !AlignExistingCheckoutOrigin(workspaceDir, gitBase, env, emit) {
			return "could not align the existing checkout with its project-scoped origin"
		}
		if why := completeRoot(workspaceDir, time.Time{}, emit); why != "" {
			return why
		}
		captureGit(CompleteFetchesArgv(workspaceDir))
		provisionSubmodules(ctx, spans, gitBase, env, workspaceDir, emit)
		return ""
	}

	rootURL := RootURL(gitBase, env)
	emit(DaemonLog{
		Level:   S("INFO"),
		Message: S("self-cloning " + rootURL + " into " + workspaceDir),
	})
	cloneExit := cloneRoot(ctx, spans, rootURL, workspaceDir, emit)
	if cloneExit != 0 {
		return fmt.Sprintf("git clone exited %d (%s)", cloneExit, rootURL)
	}
	captureGit(CompleteFetchesArgv(workspaceDir))
	provisionSubmodules(ctx, spans, gitBase, env, workspaceDir, emit)
	return ""
}

// completeRoot completes the clone at workspaceDir if it was cut off during its checkout, and says why
// it could not, in the time until then. A clone that is whole costs one look for its index.
func completeRoot(workspaceDir string, until time.Time, emit func(Message)) string {
	if !neverCheckedOut(workspaceDir) {
		return ""
	}
	did, err := completeClone(workspaceDir, "", until)
	if err != nil {
		return UnusableCheckoutPrefix + workspaceDir +
			" is a clone that was cut off during its checkout, and it could not be completed: " + RedactURLUserInfo(err.Error())
	}
	emit(DaemonLog{
		Level:   S("WARN"),
		Message: S("the clone at " + workspaceDir + " was cut off during its checkout and is now completed: " + did),
	})
	return ""
}

func cloneRoot(ctx context.Context, spans *telemetry.Spans, rootURL, workspaceDir string, emit func(Message)) int {
	_, span := spans.Start(ctx, telemetry.ProvisionClone)
	defer span.End()
	exit := RunStreaming(CloneArgv(rootURL, workspaceDir), emit)
	span.Set("exitCode", exit)
	if exit == 0 {
		span.Succeed()
	} else {
		span.Fail(daemonlog.GitFailed)
	}
	return exit
}

// provisionSubmodules is materializeSubmodules with one span for all of them. One that fails is left
// out of the checkout, and the provisioning goes on.
func provisionSubmodules(ctx context.Context, spans *telemetry.Spans, gitBase string, env ProvisionEnv, dir string, emit func(Message)) {
	_, span := spans.Start(ctx, telemetry.ProvisionSubmodules)
	defer span.End()
	count, failed := 0, 0
	materializeSubmodulesWhere(gitBase, env, dir, 0, func(Submodule) bool {
		count++
		return true
	}, func(m Message) {
		if l, ok := m.(DaemonLog); ok && V(l.Level) == "WARN" {
			failed++
		}
		emit(m)
	})
	span.Set("count", count, "failed", failed)
	if failed == 0 {
		span.Succeed()
	} else {
		span.Fail(daemonlog.GitFailed)
	}
}

// CloneArgv builds the partial clone command line with --progress.
func CloneArgv(url, directory string) []string {
	return []string{"git", "clone", "--progress", PartialCloneFilter, url, directory}
}

// SubmoduleUpdateArgv builds the submodule update command line with --progress and partial clone.
func SubmoduleUpdateArgv(rel, path string) []string {
	return []string{"git", "-C", rel, "submodule", "update", "--init", "--progress", PartialCloneFilter, "--", path}
}

// HeadCommitArgv checks whether repository's HEAD resolves to a commit.
func HeadCommitArgv(repository string) []string {
	return []string{"git", "-C", repository, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"}
}

// CompleteFetchesArgv unsets remote.origin.partialclonefilter so later fetches download blobs.
func CompleteFetchesArgv(repository string) []string {
	return []string{"git", "-C", repository, "config", "--unset-all", "remote.origin.partialclonefilter"}
}

// GitBase returns the trimmed configured git base URL, or "" with a WARN DaemonLog if unset.
func GitBase(env ProvisionEnv, emit func(Message)) string {
	if strings.TrimSpace(env.GitBaseURL) != "" {
		return TrimTrailingSlash(strings.TrimSpace(env.GitBaseURL))
	}
	emit(DaemonLog{
		Level: S("WARN"),
		Message: S("No qits.workspace-daemon.git-base-url injected — refusing to self-clone. The git host" +
			" is qits-githost and its address is not derivable from the control socket's" +
			" (qits-workspaces'); whoever creates this container has to state it."),
	})
	return ""
}

// TrimTrailingSlash strips trailing '/' characters while preserving a single "/".
func TrimTrailingSlash(base string) string {
	out := base
	for len(out) > 1 && strings.HasSuffix(out, "/") {
		out = out[:len(out)-1]
	}
	return out
}

// NameAddressed reports whether both ProjectID and RepoName are present.
func NameAddressed(env ProvisionEnv) bool {
	return !isJavaBlank(env.ProjectID) && !isJavaBlank(env.RepoName)
}

// RootURL returns <gitBase>/<projectId>/<repoName> when NameAddressed, else <gitBase>/<repoId>.
func RootURL(gitBase string, env ProvisionEnv) string {
	if NameAddressed(env) {
		return gitBase + "/" + env.ProjectID + "/" + env.RepoName
	}
	return gitBase + "/" + env.RepoID
}

// SiblingURL rewrites a submodule URL to the sibling repository under the checkout's own scheme.
func SiblingURL(gitBase string, env ProvisionEnv, submoduleURL string) string {
	sibling := Basename(submoduleURL)
	if NameAddressed(env) {
		return gitBase + "/" + env.ProjectID + "/" + sibling
	}
	return gitBase + "/" + sibling
}

// ResolveSubmoduleURL resolves a relative submodule URL against parentUrl using git's rules.
func ResolveSubmoduleURL(rawURL, parentURL string) (string, bool) {
	if isJavaBlank(rawURL) {
		return "", false
	}
	rel := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") {
		return rel, true
	}
	if isJavaBlank(parentURL) {
		return "", false
	}
	remote := TrimTrailingSlash(strings.TrimSpace(parentURL))
	for {
		if strings.HasPrefix(rel, "./") {
			rel = rel[2:]
		} else if strings.HasPrefix(rel, "../") {
			slash := strings.LastIndexByte(remote, '/')
			if slash <= 0 || strings.HasSuffix(remote[:slash], "/") {
				return "", false
			}
			remote = remote[:slash]
			rel = rel[3:]
		} else {
			break
		}
	}
	if rel == "" || strings.HasSuffix(remote, ":") {
		return "", false
	}
	return remote + "/" + rel, true
}

// AlignExistingCheckoutOrigin retargets a preserved checkout's origin to the project-scoped URL
// and recursively syncs submodules. One submodule that git cannot sync does not take the checkout away.
func AlignExistingCheckoutOrigin(workspaceDir, gitBase string, env ProvisionEnv, emit func(Message)) bool {
	if !NameAddressed(env) {
		return true
	}
	scopedOrigin := RootURL(gitBase, env)
	if RunStreaming([]string{"git", "-C", workspaceDir, "remote", "set-url", "origin", scopedOrigin}, emit) != 0 {
		return false
	}
	if exit := RunStreaming([]string{"git", "-C", workspaceDir, "submodule", "sync", "--recursive"}, emit); exit != 0 {
		if captureGit([]string{"git", "-C", workspaceDir, "ls-files", "--", ".gitmodules"}).exit != 0 {
			return false // the checkout itself is broken
		}
		syncEach(workspaceDir, 0, emit)
	}
	return true
}

// foreignOrigins holds, by its directory, the origin of each submodule that could not be given its own. Its
// repository is in no list while it still has that one, so nothing is pushed there.
var foreignOrigins sync.Map

// syncEach is git submodule sync --recursive for each submodule by itself: git stops at the first that fails, and
// those after it would keep the origin of another project or host.
func syncEach(repo string, depth int, emit func(Message)) {
	if depth >= MaxSubmoduleDepth {
		return
	}
	for _, sub := range declaredSubmodules(repo) {
		dir := filepath.Join(repo, sub.Path)
		if !IsConfinedSubmodulePath(sub.Path) || !hasGit(dir) {
			continue
		}
		removeStaleConfigLock(gitDirOf(dir), emit)
		synced := Git(repo, "submodule", "sync", "--", sub.Path)
		if !synced.OK() {
			url := captureGit([]string{"git", "config", "--file", filepath.Join(repo, ".gitmodules"), "--get", "submodule." + sub.Name + ".url"})
			want, _ := ResolveSubmoduleURL(url.stdout, repoOriginURL(repo))
			said := "git submodule sync fails for the submodule at " + dir + ": " + gitsWord(synced.Stderr)
			if has := repoOriginURL(dir); has != want {
				foreignOrigins.Store(dir, has)
				said += "; its origin is not that of the project, so it is neither fetched nor pushed, and new agents get no worktree of it"
			}
			emit(DaemonLog{Level: S("WARN"), Message: S(RedactURLUserInfo(said))})
		}
		if has, foreign := foreignOrigins.Load(dir); !foreign || has != repoOriginURL(dir) {
			syncEach(dir, depth+1, emit)
		}
	}
}

// declaredSubmodules are the entries of repo's .gitmodules.
func declaredSubmodules(repo string) []Submodule {
	gitmodules := filepath.Join(repo, ".gitmodules")
	if !isThere(gitmodules) {
		return nil
	}
	return ParseSubmodules(captureGit([]string{"git", "config", "--file", gitmodules, "--get-regexp", `^submodule\..*\.path$`}).stdout)
}

func materializeSubmodules(gitBase string, env ProvisionEnv, rel string, depth int, emit func(Message)) {
	materializeSubmodulesWhere(gitBase, env, rel, depth, func(Submodule) bool { return true }, emit)
}

// MaterializeMissingSubmodules initialises each submodule declared in rel's .gitmodules
// that has no checkout yet, and its nested submodules. It leaves initialised ones alone.
// It returns how many it initialised and how many it could not.
func MaterializeMissingSubmodules(gitBase string, env ProvisionEnv, rel string, emit func(Message)) (initialised, failed int) {
	checkedOut := func(path string) bool {
		_, err := os.Lstat(filepath.Join(rel, path, ".git"))
		return err == nil
	}
	var missing []string
	materializeSubmodulesWhere(gitBase, env, rel, 0, func(sub Submodule) bool {
		if checkedOut(sub.Path) {
			return false
		}
		missing = append(missing, sub.Path)
		return true
	}, func(m Message) {
		if l, ok := m.(DaemonLog); ok && V(l.Level) == "WARN" {
			failed++
		}
		emit(m)
	})
	for _, path := range missing {
		if checkedOut(path) {
			initialised++
		}
	}
	return initialised, failed
}

// materializeSubmodulesWhere updates the declared submodules that pick selects at the
// top level, then every submodule nested below them.
func materializeSubmodulesWhere(gitBase string, env ProvisionEnv, rel string, depth int, pick func(Submodule) bool, emit func(Message)) {
	if depth >= MaxSubmoduleDepth {
		return
	}
	gitmodules := rel + "/.gitmodules"
	var present []Submodule
	for _, sub := range declaredSubmodules(rel) {
		if !pick(sub) {
			continue
		}
		if captureGit([]string{"git", "-C", rel, "ls-files", "--error-unmatch", "--", sub.Path}).exit != 0 {
			continue
		}
		committedURL := captureGit([]string{"git", "config", "--file", gitmodules, "--get", "submodule." + sub.Name + ".url"})
		url := ""
		if committedURL.exit == 0 {
			url = strings.TrimSpace(committedURL.stdout)
		}
		if url != "" {
			RunStreaming([]string{"git", "-C", rel, "config", "submodule." + sub.Name + ".url", SiblingURL(gitBase, env, url)}, emit)
		}
		updateExit, said := updateSubmodule(rel, sub, emit)
		if updateExit != 0 {
			emit(DaemonLog{
				Level:   S("WARN"),
				Message: S(fmt.Sprintf("skipping submodule '%s' at %s (update exited %d): %s", sub.Name, rel+"/"+sub.Path, updateExit, said)),
			})
			continue
		}
		captureGit(CompleteFetchesArgv(rel + "/" + sub.Path))
		present = append(present, sub)
	}
	for _, sub := range present {
		materializeSubmodules(gitBase, env, rel+"/"+sub.Path, depth+1, emit)
	}
}

// submoduleRetryPauses are the waits before a failed submodule update is tried again.
var submoduleRetryPauses = []time.Duration{time.Second, 3 * time.Second}

// updateSubmodule updates sub, again when it fails: a clone or a fetch that breaks off once
// leaves a submodule without its files, which keeps a checkout that follows the releases from
// moving at all. One that was fetched but never checked out is checked out by force while it is empty: git
// takes it for up to date when its HEAD is the wanted commit already, and with `update = merge`,
// which the wrapper's .gitmodules says, also when its HEAD is a later one. One with files is
// completed first. It returns the last exit code and git's last word on it.
func updateSubmodule(rel string, sub Submodule, emit func(Message)) (int, string) {
	for try := 0; ; try++ {
		var said strings.Builder
		argv := SubmoduleUpdateArgv(rel, sub.Path)
		var failed error
		if dir := filepath.Join(rel, sub.Path); neverCheckedOut(dir) && neverMoved(gitDirOf(dir)) && onlyGit(dir) {
			if try == 0 {
				_ = removeStaleLocks(gitDirOf(dir)) // what cannot be removed, git names below
			}
			argv = slices.Insert(argv, slices.Index(argv, "--init"), "--checkout", "--force")
		} else if failed = completeSubmodule(rel, sub.Path, time.Time{}, emit); failed != nil {
			said.WriteString(failed.Error())
		}
		exit := 1
		if failed == nil {
			exit = RunStreaming(argv, func(m Message) {
				if c, ok := m.(CommandChunk); ok && c.Stream == StreamStderr {
					said.WriteString(V(c.Text))
				}
				emit(m)
			})
		}
		if exit == 0 || try == len(submoduleRetryPauses) {
			return exit, gitsWord(said.String())
		}
		emit(DaemonLog{
			Level:   S("INFO"),
			Message: S(fmt.Sprintf("submodule '%s' failed (update exited %d), trying again: %s", sub.Name, exit, gitsWord(said.String()))),
		})
		time.Sleep(submoduleRetryPauses[try])
	}
}

// gitsWord is why git gave up: its last fatal line, else its last line; progress rewrites one
// line with \r.
func gitsWord(text string) string {
	last := "git said nothing"
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		line = strings.TrimSpace(line)
		if line != "" && (!strings.HasPrefix(last, "fatal: ") || strings.HasPrefix(line, "fatal: ")) {
			last = line
		}
	}
	return last
}

// ParseSubmodules parses `git config --get-regexp` output lines of the form
// `submodule.<name>.path <path>`.
func ParseSubmodules(output string) []Submodule {
	var out []Submodule
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		space := strings.IndexByte(line, ' ')
		if space < 0 {
			continue
		}
		key := line[:space]
		path := strings.TrimSpace(line[space+1:])
		if !strings.HasPrefix(key, "submodule.") || !strings.HasSuffix(key, ".path") || path == "" {
			continue
		}
		name := key[len("submodule.") : len(key)-len(".path")]
		if name != "" {
			out = append(out, Submodule{Name: name, Path: path})
		}
	}
	return out
}

// Basename extracts the addressable repository name from a submodule URL.
func Basename(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	for len(u) > 1 && strings.HasSuffix(u, "/") {
		u = u[:len(u)-1]
	}
	if slash := strings.LastIndexByte(u, '/'); slash >= 0 {
		u = u[slash+1:]
	}
	if colon := strings.LastIndexByte(u, ':'); colon >= 0 {
		u = u[colon+1:]
	}
	return strings.TrimSuffix(u, ".git")
}

func repoHead(workspaceDir string) string {
	rev := captureGit([]string{"git", "-C", workspaceDir, "rev-parse", "HEAD"})
	if rev.exit == 0 {
		return strings.TrimSpace(rev.stdout)
	}
	return ""
}

// RunStreaming executes argv with git safety flags, scrubbed environment plus workspace
// credential, and GIT_HTTP_LOW_SPEED_* limits, streaming stdout/stderr as CommandChunk frames.
func RunStreaming(argv []string, emit func(Message)) int {
	safeArgv := safeGitArgv(argv)
	if len(safeArgv) == 0 {
		return 127
	}
	cmd := exec.Command(safeArgv[0], safeArgv[1:]...)
	if info, err := os.Stat(ProvisionWorkspaceDir); err == nil && info.IsDir() {
		cmd.Dir = ProvisionWorkspaceDir
	}
	env := GitEnvironment(envSliceToMap(os.Environ()), WorkspaceCredential())
	env["GIT_HTTP_LOW_SPEED_LIMIT"] = strconv.Itoa(int(LowSpeedLimitBytesPerSecond.Load()))
	env["GIT_HTTP_LOW_SPEED_TIME"] = strconv.Itoa(int(LowSpeedTimeSeconds.Load()))
	cmd.Env = envMapToSlice(env)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: S(ProvisionCorrelationID), Stream: StreamStderr, Text: S(err.Error())})
		return 127
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: S(ProvisionCorrelationID), Stream: StreamStderr, Text: S(err.Error())})
		return 127
	}
	if err := cmd.Start(); err != nil {
		emit(CommandChunk{CorrelationID: S(ProvisionCorrelationID), Stream: StreamStderr, Text: S(err.Error())})
		return 127
	}

	var wg sync.WaitGroup
	var emitMu sync.Mutex
	pump := func(stream io.ReadCloser, channel string) {
		defer wg.Done()
		defer stream.Close()
		buf := make([]byte, provisionReadBufferSize)
		for {
			n, readErr := stream.Read(buf)
			if n > 0 {
				text := string(buf[:n])
				emitMu.Lock()
				emit(CommandChunk{
					CorrelationID: S(ProvisionCorrelationID),
					Stream:        channel,
					Text:          S(text),
				})
				emitMu.Unlock()
			}
			if readErr != nil {
				return
			}
		}
	}
	wg.Add(1)
	go pump(stderrPipe, StreamStderr)
	wg.Add(1)
	pump(stdoutPipe, StreamStdout)
	err = cmd.Wait()
	wg.Wait()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		return 127
	}
	return 0
}

type capturedGit struct {
	exit   int
	stdout string
}

func safeGitArgv(argv []string) []string {
	if len(argv) == 0 || argv[0] != "git" {
		return argv
	}
	out := make([]string, 0, len(argv)+len(gitSafetyArgs))
	out = append(out, "git")
	out = append(out, gitSafetyArgs...)
	out = append(out, argv[1:]...)
	return out
}

func captureGit(argv []string) capturedGit {
	if len(argv) == 0 || argv[0] != "git" {
		return capturedGit{exit: -1}
	}
	out := GitRun(ProvisionWorkspaceDir, WorkspaceCredential(), provisionCaptureTimeout, argv[1:]...)
	return capturedGit{exit: out.Exit, stdout: out.Stdout}
}
