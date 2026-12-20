package projectmode

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

const (
	// DefaultWorkspaceDir is where the wrapper checkout lives in every agent container.
	DefaultWorkspaceDir = "/workspace"
	// MaxSubmoduleDepth is the cycle backstop for bounded submodule traversal.
	MaxSubmoduleDepth = 10

	provisionBufferSize = 4096
	captureTimeout      = 30 * time.Second
)

// ProvisionEnv holds the identity and coordinates used to self-provision the workspace checkout.
type ProvisionEnv struct {
	ProjectID        string
	RepoName         string
	GitBaseURL       string
	GitAuthorization string
}

// Submodule is one entry parsed from a checkout's .gitmodules.
type Submodule struct {
	Name string
	Path string
}

// scrubDaemonEnv strips delivery and loopback API tokens from base while preserving QITS_TOKEN
// and QITS_TOKEN_SUBJECT so git's credential helper and `qits checkout-daemon` can authenticate
// as the container (mirrors Java DaemonSecrets.scrubDaemon).
func scrubDaemonEnv(base []string) []string {
	drop := map[string]struct{}{
		secrets.DeliveryToken:          {},
		secrets.DeliveryTokenSubject:   {},
		secrets.ProjectsDaemonAPIToken: {},
		secrets.WorkspaceDaemonAPIToken: {},
	}
	out := make([]string, 0, len(base))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, blocked := drop[key]; blocked {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}

// Provision clones and submodule-materializes /workspace from env, emitting streamed output and
// exactly one terminal Provisioned or ProvisionFailed frame. Returns true when Provisioned was
// emitted. Never panics.
func Provision(env ProvisionEnv, emit func(Message)) bool {
	return ProvisionInto(DefaultWorkspaceDir, env, emit)
}

// ProvisionInto is Provision targeting an explicit workspace directory (useful for tests).
func ProvisionInto(workspaceDir string, env ProvisionEnv, emit func(Message)) (ok bool) {
	if emit == nil {
		emit = func(Message) {}
	}
	defer func() {
		if r := recover(); r != nil {
			emit(ProvisionFailed{
				ProjectID: env.ProjectID,
				Message:   "self-provision error: unexpected panic",
			})
			ok = false
		}
	}()

	if !NameAddressed(env) {
		emit(ProvisionFailed{
			ProjectID: env.ProjectID,
			Message: "no clone url: QITS_PROJECTS_DAEMON_REPO_NAME is required, because the wrapper is" +
				" cloned by its qits-githost repository name",
		})
		return false
	}

	gitBase, hasBase := GitBase(env, emit)
	if !hasBase {
		emit(ProvisionFailed{
			ProjectID: env.ProjectID,
			Message: "no git host: qits.projects-daemon.git-base (QITS_PROJECTS_DAEMON_GIT_BASE) is" +
				" unset",
		})
		return false
	}

	if _, err := os.Stat(filepath.Join(workspaceDir, ".git")); err == nil {
		emit(DaemonLog{
			Level:   "INFO",
			Message: workspaceDir + " already checked out — skipping root clone, re-checking submodules.",
		})
		RealignOrigin(workspaceDir, gitBase, env, emit)
		MaterializeSubmodules(gitBase, env, workspaceDir, ".", 0, emit)
		emit(Provisioned{ProjectID: env.ProjectID, Head: headOf(workspaceDir)})
		return true
	}

	rootURL := RootURL(gitBase, env)
	emit(DaemonLog{Level: "INFO", Message: "self-cloning " + rootURL + " into " + workspaceDir})
	cloneExit := runStreaming(
		[]string{"git", "clone", rootURL, workspaceDir},
		GitEnvironment(env),
		workspaceDir,
		emit,
	)
	if cloneExit != 0 {
		emit(ProvisionFailed{
			ProjectID: env.ProjectID,
			Message:   "git clone exited " + itoa(cloneExit) + " (" + rootURL + ")",
		})
		return false
	}
	MaterializeSubmodules(gitBase, env, workspaceDir, ".", 0, emit)
	emit(Provisioned{ProjectID: env.ProjectID, Head: headOf(workspaceDir)})
	return true
}

// RealignOrigin updates a preserved checkout's origin URL and recursively syncs cached submodule
// URLs when the configured git base moved since the checkout was first cloned. Never fails the
// provision: failures emit WARN logs and return.
func RealignOrigin(root, gitBase string, env ProvisionEnv, emit func(Message)) {
	if emit == nil {
		emit = func(Message) {}
	}
	wanted := RootURL(gitBase, env)
	current := capture([]string{"git", "-C", root, "remote", "get-url", "origin"}, root)
	if current.exitCode != 0 {
		emit(DaemonLog{
			Level: "WARN",
			Message: "could not read the existing checkout's origin (git remote get-url exited " +
				itoa(current.exitCode) + ") — leaving it pointing wherever it was cloned from",
		})
		return
	}
	existing := strings.TrimSpace(current.stdout)
	if SameRemote(existing, wanted) {
		return
	}
	emit(DaemonLog{
		Level: "INFO",
		Message: "existing checkout's origin moved: " + existing + " -> " + wanted +
			" (re-syncing submodule urls)",
	})
	setExit := runStreaming(
		[]string{"git", "-C", root, "remote", "set-url", "origin", wanted},
		nil,
		root,
		emit,
	)
	if setExit != 0 {
		emit(DaemonLog{
			Level:   "WARN",
			Message: "git remote set-url origin exited " + itoa(setExit) + " — origin still " + existing,
		})
		return
	}
	syncExit := runStreaming(
		[]string{"git", "-C", root, "submodule", "sync", "--recursive"},
		nil,
		root,
		emit,
	)
	if syncExit != 0 {
		emit(DaemonLog{
			Level: "WARN",
			Message: "git submodule sync --recursive exited " + itoa(syncExit) +
				" — the submodules' cached urls still name " + existing,
		})
	}
}

// SameRemote reports whether two remote URLs address the same repository (ignoring trailing slash
// and .git suffix).
func SameRemote(a, b string) bool {
	return normalizeRemote(a) == normalizeRemote(b)
}

func normalizeRemote(raw string) string {
	out := strings.TrimSpace(raw)
	if len(out) > 1 && strings.HasSuffix(out, "/") {
		out = out[:len(out)-1]
	}
	out = strings.TrimSuffix(out, ".git")
	return out
}

// GitBase returns the trimmed configured git base URL, or ("", false) with a WARN log when unset.
func GitBase(env ProvisionEnv, emit func(Message)) (string, bool) {
	if configured := strings.TrimSpace(env.GitBaseURL); configured != "" {
		return trimTrailingSlashes(configured), true
	}
	if emit != nil {
		emit(DaemonLog{
			Level: "WARN",
			Message: "No qits.projects-daemon.git-base injected — refusing to self-clone. The git host is" +
				" qits-githost and its address is not derivable from the control socket's" +
				" (qits-projects'); whoever creates this container has to state it.",
		})
	}
	return "", false
}

func trimTrailingSlashes(base string) string {
	out := base
	for len(out) > 1 && strings.HasSuffix(out, "/") {
		out = out[:len(out)-1]
	}
	return out
}

// RootURL returns <gitBase>/<projectId>/<repoName> (or flat <gitBase>/<repoName> when projectId is blank).
func RootURL(gitBase string, env ProvisionEnv) string {
	if !ProjectScoped(env) {
		return gitBase + "/" + env.RepoName
	}
	return gitBase + "/" + env.ProjectID + "/" + env.RepoName
}

// SiblingURL redirects an absolute submodule URL to the sibling repository of the same basename
// under this project's segment (or flat when projectId is blank).
func SiblingURL(gitBase string, env ProvisionEnv, submoduleURL string) string {
	sibling := Basename(submoduleURL)
	if ProjectScoped(env) {
		return gitBase + "/" + env.ProjectID + "/" + sibling
	}
	return gitBase + "/" + sibling
}

// ProjectScoped reports whether env carries a non-blank ProjectID.
func ProjectScoped(env ProvisionEnv) bool {
	return strings.TrimSpace(env.ProjectID) != ""
}

// NameAddressed reports whether env carries a non-blank RepoName.
func NameAddressed(env ProvisionEnv) bool {
	return strings.TrimSpace(env.RepoName) != ""
}

// MaterializeSubmodules discovers submodules from .gitmodules in a depth-capped walk (max 10),
// redirects absolute URLs to project siblings, pins updates to --checkout, skips unfetchable
// submodules with a WARN log, and recurses into successfully materialized submodules.
func MaterializeSubmodules(gitBase string, env ProvisionEnv, root, rel string, depth int, emit func(Message)) {
	if depth >= MaxSubmoduleDepth {
		return
	}
	if emit == nil {
		emit = func(Message) {}
	}
	gitmodules := ".gitmodules"
	if rel != "." {
		gitmodules = rel + "/.gitmodules"
	}
	listed := capture([]string{
		"git", "config", "--file", gitmodules, "--get-regexp", `^submodule\..*\.path$`,
	}, root)
	if listed.exitCode != 0 || strings.TrimSpace(listed.stdout) == "" {
		return
	}

	var present []Submodule
	for _, sub := range ParseSubmodules(listed.stdout) {
		if capture([]string{"git", "-C", rel, "ls-files", "--error-unmatch", "--", sub.Path}, root).exitCode != 0 {
			continue
		}
		committedURL := capture([]string{
			"git", "config", "--file", gitmodules, "--get", "submodule." + sub.Name + ".url",
		}, root)
		url := ""
		if committedURL.exitCode == 0 {
			url = strings.TrimSpace(committedURL.stdout)
		}
		relative := url == "" || strings.HasPrefix(url, "./") || strings.HasPrefix(url, "../")
		if !relative {
			runStreaming(
				[]string{"git", "-C", rel, "config", "submodule." + sub.Name + ".url", SiblingURL(gitBase, env, url)},
				nil,
				root,
				emit,
			)
		}
		update := runStreaming(
			[]string{"git", "-C", rel, "submodule", "update", "--init", "--checkout", "--", sub.Path},
			GitEnvironment(env),
			root,
			emit,
		)
		if update != 0 {
			emit(DaemonLog{
				Level: "WARN",
				Message: "skipping submodule '" + sub.Name + "' at " + childRel(rel, sub.Path) +
					" (update exited " + itoa(update) + ")",
			})
			continue
		}
		present = append(present, sub)
	}

	for _, sub := range present {
		MaterializeSubmodules(gitBase, env, root, childRel(rel, sub.Path), depth+1, emit)
	}
}

// ParseSubmodules parses `git config --get-regexp '^submodule\..*\.path$'` output.
func ParseSubmodules(getRegexpOutput string) []Submodule {
	var out []Submodule
	for _, raw := range strings.Split(getRegexpOutput, "\n") {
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

func childRel(rel, path string) string {
	if rel == "." {
		return path
	}
	return rel + "/" + path
}

// Basename extracts the addressable repository basename from a submodule URL.
func Basename(rawURL string) string {
	u := trimTrailingSlashes(strings.TrimSpace(rawURL))
	if slash := strings.LastIndexByte(u, '/'); slash >= 0 {
		u = u[slash+1:]
	}
	if colon := strings.LastIndexByte(u, ':'); colon >= 0 {
		u = u[colon+1:]
	}
	return strings.TrimSuffix(u, ".git")
}

// GitEnvironment passes GitAuthorization via GIT_CONFIG_* environment variables so it never
// touches argv, remote URLs, or checkout config.
func GitEnvironment(env ProvisionEnv) map[string]string {
	if strings.TrimSpace(env.GitAuthorization) == "" {
		return map[string]string{}
	}
	return map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "http.extraHeader",
		"GIT_CONFIG_VALUE_0": "Authorization: " + env.GitAuthorization,
	}
}

func headOf(workspaceDir string) string {
	rev := capture([]string{"git", "rev-parse", "HEAD"}, workspaceDir)
	if rev.exitCode != 0 {
		return ""
	}
	return strings.TrimSpace(rev.stdout)
}

func runStreaming(argv []string, envOverrides map[string]string, workingDir string, emit func(Message)) int {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = secrets.ChildEnv(scrubDaemonEnv(os.Environ()), envOverrides, false)
	if workingDir != "" {
		if info, err := os.Stat(workingDir); err == nil && info.IsDir() {
			cmd.Dir = workingDir
		}
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: ProvisionCorrelationID, Stream: StreamStderr, Text: err.Error()})
		return 127
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		emit(CommandChunk{CorrelationID: ProvisionCorrelationID, Stream: StreamStderr, Text: err.Error()})
		return 127
	}
	if err := cmd.Start(); err != nil {
		emit(CommandChunk{CorrelationID: ProvisionCorrelationID, Stream: StreamStderr, Text: err.Error()})
		return 127
	}

	var emitMu sync.Mutex
	safeEmit := func(msg Message) {
		emitMu.Lock()
		defer emitMu.Unlock()
		emit(msg)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pumpChunks(stdout, StreamStdout, safeEmit)
	}()
	go func() {
		defer wg.Done()
		pumpChunks(stderr, StreamStderr, safeEmit)
	}()
	wg.Wait()

	if err := cmd.Wait(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		return 127
	}
	return 0
}

func pumpChunks(r io.Reader, stream Stream, emit func(Message)) {
	buf := make([]byte, provisionBufferSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			emit(CommandChunk{
				CorrelationID: ProvisionCorrelationID,
				Stream:        stream,
				Text:          string(buf[:n]),
			})
		}
		if err != nil {
			return
		}
	}
}

type captureResult struct {
	exitCode int
	stdout   string
}

func capture(argv []string, workingDir string) captureResult {
	ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = scrubDaemonEnv(os.Environ())
	if workingDir != "" {
		if info, err := os.Stat(workingDir); err == nil && info.IsDir() {
			cmd.Dir = workingDir
		}
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return captureResult{exitCode: exitErr.ExitCode()}
		}
		return captureResult{exitCode: -1}
	}
	return captureResult{exitCode: 0, stdout: stdout.String()}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
