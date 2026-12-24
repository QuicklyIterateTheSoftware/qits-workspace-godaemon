package workspacemode

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

// CommitGuardMarker identifies a pre-commit hook installed by this daemon.
const CommitGuardMarker = "# qits-workspace-daemon commit guard (qits-1152)"

// InstallCommitGuard writes the pre-commit hook into repository's common git dir.
// Failures are logged and swallowed so a missing guard never fails provisioning.
func InstallCommitGuard(repository, defaultBranch, agentsRoot, wrapperName string) {
	common := Git(repository, "rev-parse", "--git-common-dir")
	if !common.OK() || common.Line() == "" {
		slog.Warn("no commit guard installed", "directory", repository, "reason", gitReason(common), "err", common.Message())
		return
	}
	commonDir := common.Line()
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repository, commonDir)
	}
	hooksDir := filepath.Join(filepath.Clean(commonDir), "hooks")
	hookPath := filepath.Join(hooksDir, "pre-commit")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		slog.Warn("no commit guard installed", "directory", repository, "reason", daemonlog.IOFailed, "err", err)
		return
	}
	content := CommitGuardScript(defaultBranch, agentsRoot, wrapperName)
	if err := os.WriteFile(hookPath, []byte(content), 0o755); err != nil {
		slog.Warn("no commit guard installed", "directory", repository, "reason", daemonlog.IOFailed, "err", err)
		return
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		slog.Warn("could not chmod commit guard", "directory", repository, "reason", daemonlog.IOFailed, "err", err)
	}
}

// CommitGuardScript renders the POSIX sh pre-commit hook text refusing commits on
// defaultBranch or detached HEAD, with branch-creation hints for wrapper and submodules.
func CommitGuardScript(defaultBranch, agentsRoot, wrapperName string) string {
	return "#!/bin/sh\n" +
		CommitGuardMarker + "\n" +
		"# Refuses commits on the default branch or on a detached HEAD. --no-verify gets past it;\n" +
		"# the cleanup check still finds commits that were never pushed.\n" +
		"default=" + posixQuote(defaultBranch) + "\n" +
		"agents=" + posixQuote(agentsRoot) + "\n" +
		"wrapper=" + posixQuote(wrapperName) + "\n" +
		"branch=$(git symbolic-ref --quiet --short HEAD 2>/dev/null)\n" +
		"if [ -n \"$branch\" ] && [ \"$branch\" != \"$default\" ]; then\n" +
		"  exit 0\n" +
		"fi\n" +
		"top=$(git rev-parse --show-toplevel 2>/dev/null)\n" +
		"hint=''\n" +
		"own=''\n" +
		"case \"$top\" in\n" +
		"  \"$agents\"/*)\n" +
		"    rest=${top#\"$agents\"/}\n" +
		"    own=\"$agents/${rest%%/*}/$wrapper\"\n" +
		"    hint=$(env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE -u GIT_COMMON_DIR git -C \"$own\" symbolic-ref --quiet --short HEAD 2>/dev/null)\n" +
		"    ;;\n" +
		"esac\n" +
		"[ -n \"$hint\" ] || hint='<prefix>/<workId>'\n" +
		"if [ -n \"$branch\" ]; then where=\"on $default\"; else where='on a detached HEAD'; fi\n" +
		"if [ \"$top\" = \"$own\" ]; then\n" +
		"  echo \"qits: commits $where are refused here. Switch to your branch: git switch $hint\" >&2\n" +
		"else\n" +
		"  echo \"qits: commits $where are refused here. Create a branch: git switch -c $hint-<name>\" >&2\n" +
		"fi\n" +
		"exit 1\n"
}

func posixQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
