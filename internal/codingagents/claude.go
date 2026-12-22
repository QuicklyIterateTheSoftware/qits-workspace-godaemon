package codingagents

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

const (
	// ClaudeSandboxedEnv tells interactive Claude Code to trust new worktrees without prompting.
	ClaudeSandboxedEnv = "CLAUDE_CODE_SANDBOXED"

	// NoAttributionSettings turns off Claude's commit/PR/sessionUrl attribution trailers.
	NoAttributionSettings = `{"attribution":{"commit":"","pr":"","sessionUrl":false}}`

	// QitsEgressProxyEnv names this container's qits-egress forward proxy (host:port).
	QitsEgressProxyEnv = "QITS_EGRESS_PROXY"

	// MCPHeaderEnvPrefix prefixes launch env vars carrying MCP server header values.
	MCPHeaderEnvPrefix = secrets.MCPHeaderEnvPrefix

	// WorkLinksHookCommand is the MessageDisplay hook command linking work keys.
	WorkLinksHookCommand = "qits agents claude hook work-links"

	// WorkItemsStatusLineCommand is the statusLine command listing session work items.
	WorkItemsStatusLineCommand = "qits agents claude statusline work-items"

	// EnvironmentGuardRefusal is what EnvironmentGuardHookCommand tells the agent
	// when it refuses a command (qits-4720).
	EnvironmentGuardRefusal = `qits-4720: listing the environment prints this agent's credentials ` +
		`into its stored transcript; test one variable instead, e.g. [ -n "$QITS_TOKEN" ] && echo set`
)

// EnvironmentGuardHookCommand is the PreToolUse hook (matcher Bash) refusing
// commands that list the whole environment (qits-4720): env/printenv with no
// operands or only flags, bare set, export [-p], declare/typeset with only
// flags, and reads of /proc/<x>/environ, at the start of the command or after
// ; & | ( backtick < > or a newline. It is a self-contained POSIX sh script: it
// pulls tool_input.command out of the hook JSON on stdin with sed (no jq,
// undoing the JSON escapes that matter here, \u0026 \u003c \u003e included),
// exits 2 with EnvironmentGuardRefusal on stderr, and 0 silently otherwise.
var EnvironmentGuardHookCommand = `c=$(tr '\n' ' ' | sed -n -E 's/.*"command"[[:space:]]*:[[:space:]]*"(([^"\\]|\\.)*)".*/\1/p'` +
	` | sed -e 's/\\\\/_/g' -e 's/\\[nr]/;/g' -e 's/\\t/ /g' -e 's/\\"/"/g'` +
	` -e 's/\\u0026/\&/g' -e 's/\\u003[cC]/</g' -e 's/\\u003[eE]/>/g'); ` +
	`if printf '%s\n' "$c" | grep -Eq '/proc/[^[:space:]]*environ' || ` +
	`printf '%s\n' "$c" | tr ';&|()` + "`" + `<>' '\n\n\n\n\n\n\n\n' | grep -Eq ` +
	`'^[[:space:]]*((sudo|exec|command|builtin|nohup|time)[[:space:]]+)*` +
	`(([^[:space:]]*/)?(env|printenv)([[:space:]]+-[^[:space:]]*)*|set|export([[:space:]]+-p)?|(declare|typeset)([[:space:]]+-[[:alpha:]]+)*)` +
	`[[:space:]]*$'; then printf '%s\n' ` + shellQuote(EnvironmentGuardRefusal) + ` >&2; exit 2; fi; exit 0`

// ProcessEnvFunc resolves fallback environment variables when absent/blank in
// the launch overlay. Defaults to os.Getenv; replaceable in unit tests.
var ProcessEnvFunc = os.Getenv

// NoAttributionFlag returns the --settings flag disabling attribution alone.
func NoAttributionFlag() string {
	return " --settings " + shellQuote(NoAttributionSettings)
}

// ClaudeCodeAgent renders Claude Code CLI invocations (interactive, one-off, chat).
type ClaudeCodeAgent struct {
	baseCodingAgent
	mcpHeaderEnv map[string]string
}

var _ CodingAgent = (*ClaudeCodeAgent)(nil)

// NewClaudeCodeAgent constructs an unconfigured ClaudeCodeAgent.
func NewClaudeCodeAgent() *ClaudeCodeAgent {
	return &ClaudeCodeAgent{baseCodingAgent: newBaseCodingAgent()}
}

// Fluent setters.

func (a *ClaudeCodeAgent) McpServer(key string, config McpConfig) CodingAgent {
	a.setMcpServer(key, config)
	return a
}
func (a *ClaudeCodeAgent) AllowedTools(tools []string) CodingAgent {
	a.addAllowedTools(tools)
	return a
}
func (a *ClaudeCodeAgent) InitialContext(context string) CodingAgent {
	a.initialContext = context
	return a
}
func (a *ClaudeCodeAgent) AppendSystemPrompt(text string) CodingAgent {
	a.systemPromptAppendix = text
	return a
}
func (a *ClaudeCodeAgent) Model(model string) CodingAgent {
	a.model = model
	return a
}
func (a *ClaudeCodeAgent) Effort(effort string) CodingAgent {
	a.effort = effort
	return a
}
func (a *ClaudeCodeAgent) Autocompact(size string) CodingAgent {
	a.autocompact = size
	return a
}
func (a *ClaudeCodeAgent) RemoteControl(name string) CodingAgent {
	trimmed := strings.TrimSpace(name)
	a.remoteControlName = trimmed
	return a
}
func (a *ClaudeCodeAgent) RenderNotes() []string { return slices.Clone(a.renderNotes) }
func (a *ClaudeCodeAgent) Environment(key, value string) CodingAgent {
	a.environment[key] = value
	return a
}
func (a *ClaudeCodeAgent) SkipPermissions() CodingAgent {
	a.skipPermissions = true
	return a
}
func (a *ClaudeCodeAgent) FlatOutput() CodingAgent {
	a.flatOutput = true
	return a
}
func (a *ClaudeCodeAgent) PlainTextOutput() CodingAgent {
	a.plainTextOutput = true
	return a
}
func (a *ClaudeCodeAgent) SessionID(uuid string) CodingAgent {
	a.sessionID = uuid
	return a
}
func (a *ClaudeCodeAgent) Resume(sessionID string) CodingAgent {
	a.resumeSessionID = sessionID
	return a
}
func (a *ClaudeCodeAgent) Fork(newUUID string) CodingAgent {
	a.sessionID = newUUID
	a.forkRequested = true
	return a
}
func (a *ClaudeCodeAgent) SessionReporting(url string) CodingAgent {
	a.sessionReportingURL = url
	return a
}
func (a *ClaudeCodeAgent) ActivityTracking(on bool) CodingAgent {
	a.activityTracking = on
	return a
}
func (a *ClaudeCodeAgent) WorkLinks(enabled bool, projectSlugs []string, domain string) CodingAgent {
	a.setWorkLinks(enabled, projectSlugs, domain)
	return a
}
func (a *ClaudeCodeAgent) AgentConfig(dir string, enabledPlugins map[string]bool) CodingAgent {
	a.setAgentConfig(dir, enabledPlugins)
	return a
}
func (a *ClaudeCodeAgent) DisabledPlugins(plugins []string) CodingAgent {
	a.setDisabledPlugins(plugins)
	return a
}

// Start renders the interactive Claude Code REPL launch.
func (a *ClaudeCodeAgent) Start() (LaunchSpec, error) {
	var cmd strings.Builder
	cmd.WriteString("exec claude")
	if a.flatOutput {
		cmd.WriteString(" --ax-screen-reader")
	}
	if strings.TrimSpace(a.initialContext) != "" {
		cmd.WriteByte(' ')
		cmd.WriteString(shellQuote(a.initialContext))
	}
	if a.remoteControlName != "" {
		cmd.WriteString(" --remote-control ")
		cmd.WriteString(shellQuote(a.remoteControlName))
	}
	if err := a.appendFlags(&cmd, true); err != nil {
		return LaunchSpec{}, err
	}
	if remoteSession := a.remoteControlLogSessionID(); a.remoteControlName != "" && remoteSession != "" {
		cmd.WriteString(` --debug-file "${CLAUDE_CONFIG_DIR:-$HOME/.claude}"/`)
		cmd.WriteString(shellQuote(RemoteControlLogPath(ContainerCwd, remoteSession)))
	}
	env := maps.Clone(a.withEgressProxy())
	if env == nil {
		env = make(map[string]string)
	}
	env[ClaudeSandboxedEnv] = "1"
	return LaunchSpec{Script: cmd.String(), Interactive: true, Environment: env}, nil
}

// Run renders a one-off headless `claude -p <prompt>` launch.
func (a *ClaudeCodeAgent) Run(prompt string) (LaunchSpec, error) {
	var cmd strings.Builder
	cmd.WriteString("claude -p ")
	cmd.WriteString(shellQuote(prompt))
	if err := a.appendFlags(&cmd, false); err != nil {
		return LaunchSpec{}, err
	}
	return LaunchSpec{Script: cmd.String(), Interactive: false, Environment: a.withEgressProxy()}, nil
}

// Chat renders the bidirectional stream-json chat launch.
func (a *ClaudeCodeAgent) Chat() (LaunchSpec, error) {
	var cmd strings.Builder
	cmd.WriteString("exec claude --print --input-format stream-json --output-format stream-json --include-hook-events --verbose")
	if err := a.appendFlags(&cmd, false); err != nil {
		return LaunchSpec{}, err
	}
	return LaunchSpec{Script: cmd.String(), Interactive: false, Environment: a.withEgressProxy()}, nil
}

func resolveClaudeEnv(environment map[string]string, key string) string {
	if environment != nil {
		if v, ok := environment[key]; ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	if ProcessEnvFunc != nil {
		return ProcessEnvFunc(key)
	}
	return ""
}

// EgressProxyEnv computes HTTP(S)_PROXY env vars when both QITS_EGRESS_PROXY and
// QITS_TOKEN are present (overlay-first, falling back to ProcessEnvFunc).
func EgressProxyEnv(environment map[string]string) map[string]string {
	proxy := strings.TrimSpace(resolveClaudeEnv(environment, QitsEgressProxyEnv))
	token := strings.TrimSpace(resolveClaudeEnv(environment, secrets.Token))
	if proxy == "" || token == "" {
		return nil
	}
	url := "http://agent:" + urlEncodeRFC3986(token) + "@" + proxy
	return map[string]string{
		"HTTPS_PROXY": url,
		"https_proxy": url,
		"HTTP_PROXY":  url,
		"http_proxy":  url,
	}
}

func (a *ClaudeCodeAgent) withEgressProxy() map[string]string {
	proxy := EgressProxyEnv(a.environment)
	if len(proxy) == 0 && len(a.mcpHeaderEnv) == 0 {
		return maps.Clone(a.environment)
	}
	merged := make(map[string]string, len(a.environment)+len(proxy)+len(a.mcpHeaderEnv))
	maps.Copy(merged, a.environment)
	maps.Copy(merged, proxy)
	maps.Copy(merged, a.mcpHeaderEnv)
	return merged
}

func (a *ClaudeCodeAgent) appendFlags(cmd *strings.Builder, interactive bool) error {
	if err := a.validateSessionConfig(isValidUUID); err != nil {
		return err
	}
	if a.resumeSessionID != "" {
		cmd.WriteString(" --resume ")
		cmd.WriteString(a.resumeSessionID)
		if a.forkRequested {
			cmd.WriteString(" --fork-session --session-id ")
			cmd.WriteString(a.sessionID)
		}
	} else if a.sessionID != "" {
		cmd.WriteString(" --session-id ")
		cmd.WriteString(a.sessionID)
	}
	if strings.TrimSpace(a.model) != "" {
		cmd.WriteString(" --model ")
		cmd.WriteString(shellQuote(a.model))
	}
	if strings.TrimSpace(a.effort) != "" {
		cmd.WriteString(" --effort ")
		cmd.WriteString(shellQuote(a.effort))
	}
	if strings.TrimSpace(a.autocompact) != "" {
		cmd.WriteString(" --autocompact ")
		cmd.WriteString(shellQuote(a.autocompact))
	}
	appendix := a.systemPromptAppendix
	if a.agentConfigDir != "" {
		if strings.TrimSpace(appendix) != "" {
			appendix += "\n\n"
		}
		appendix += SkillsSentence(a.agentConfigDir)
	}
	if strings.TrimSpace(appendix) != "" {
		cmd.WriteString(" --append-system-prompt ")
		cmd.WriteString(shellQuote(appendix))
	}
	if len(a.mcpServers) > 0 {
		headerEnv := make(map[string]string)
		servers := newOrderedObject()
		for _, entry := range a.mcpServers {
			servers.set(entry.key, headersByReference(entry.config, headerEnv))
		}
		a.mcpHeaderEnv = headerEnv
		jsonStr := newOrderedObject().set("mcpServers", servers).encode()
		cmd.WriteString(" --strict-mcp-config --mcp-config ")
		cmd.WriteString(shellQuote(jsonStr))
	} else {
		a.mcpHeaderEnv = nil
	}
	if len(a.allowedTools) > 0 {
		cmd.WriteString(" --allowedTools ")
		cmd.WriteString(shellQuote(strings.Join(a.allowedTools, ",")))
	}

	// Merge ALL settings into ONE --settings JSON blob (CLI keeps only the last flag).
	var settings *orderedObject
	if a.sessionReportingURL != "" {
		var err error
		settings, err = a.activityHookSettings()
		if err != nil {
			return err
		}
	}
	if interactive && a.workLinks {
		if settings == nil {
			settings = newOrderedObject()
		}
		a.withWorkLinks(settings)
	}
	if a.agentConfigDir != "" {
		if settings == nil {
			settings = newOrderedObject()
		}
		settings.set("autoMemoryDirectory", filepath.Join(a.agentConfigDir, "memory"))
	}
	if a.agentConfigDir != "" || len(a.disabledPlugins) > 0 {
		if settings == nil {
			settings = newOrderedObject()
		}
		plugins := newOrderedObject()
		// Preserve agent's enabledPlugins, sorted for deterministic rendering.
		for _, id := range slices.Sorted(maps.Keys(a.agentEnabledPlugins)) {
			plugins.set(id, a.agentEnabledPlugins[id])
		}
		// Force every disabledPlugin to false, overriding the agent/shared layers.
		for _, id := range slices.Sorted(slices.Values(a.disabledPlugins)) {
			plugins.set(id, false)
		}
		settings.set("enabledPlugins", plugins)
	}
	if settings == nil {
		settings = newOrderedObject()
	}
	withEnvironmentGuard(settings)
	if strings.TrimSpace(resolveClaudeEnv(a.environment, QitsEgressProxyEnv)) != "" {
		settings.set("skipWebFetchPreflight", true)
	}
	// Always last into the single --settings blob.
	settings.set("attribution", newOrderedObject().
		set("commit", "").
		set("pr", "").
		set("sessionUrl", false))

	cmd.WriteString(" --settings ")
	cmd.WriteString(shellQuote(settings.encode()))
	if a.agentConfigDir != "" {
		cmd.WriteString(" --plugin-dir ")
		cmd.WriteString(shellQuote(a.agentConfigDir))
	}
	if a.skipPermissions {
		cmd.WriteString(" --dangerously-skip-permissions")
	}
	return nil
}

// headersByReference replaces each MCP header value with ${QITS_MCP_HEADER_<n>}
// and records the real value in headerEnv so secrets never appear on argv/ps.
func headersByReference(config McpConfig, headerEnv map[string]string) *orderedObject {
	obj := config.toOrderedObject()
	if len(config.Headers) == 0 {
		return obj
	}
	referenced := newOrderedObject()
	for _, name := range slices.Sorted(maps.Keys(config.Headers)) {
		variable := fmt.Sprintf("%s%d", MCPHeaderEnvPrefix, len(headerEnv))
		headerEnv[variable] = config.Headers[name]
		referenced.set(name, "${"+variable+"}")
	}
	return obj.set("headers", referenced)
}

// SkillsSentence returns the system-prompt sentence pointing an agent at its skills directory.
func SkillsSentence(agentConfigDir string) string {
	return "Skills you write for every later agent go in " +
		filepath.Join(agentConfigDir, "skills") +
		"/<name>/SKILL.md; they are reviewed before they are shared."
}

func (a *ClaudeCodeAgent) activityHookSettings() (*orderedObject, error) {
	if strings.Contains(a.sessionReportingURL, "'") {
		return nil, fmt.Errorf("session-reporting URL must not contain quotes: %s", a.sessionReportingURL)
	}
	post := `curl -fsS -m 5 -X POST -H "Content-Type: application/json" --data-binary @- ` + a.sessionReportingURL
	group := []*orderedObject{
		newOrderedObject().set("hooks", []*orderedObject{
			newOrderedObject().set("type", "command").set("command", post),
		}),
	}
	hooks := newOrderedObject()
	hooks.set("SessionStart", group)
	if a.activityTracking {
		hooks.set("UserPromptSubmit", group)
		hooks.set("Stop", group)
		hooks.set("StopFailure", group)
		hooks.set("Notification", group)
		hooks.set("SessionEnd", group)
	}
	return newOrderedObject().set("hooks", hooks), nil
}

// settingsHooks returns settings' "hooks" object, creating it when absent.
func settingsHooks(settings *orderedObject) *orderedObject {
	if existing, ok := settings.get("hooks"); ok {
		if h, ok := existing.(*orderedObject); ok {
			return h
		}
	}
	hooks := newOrderedObject()
	settings.set("hooks", hooks)
	return hooks
}

// withEnvironmentGuard installs EnvironmentGuardHookCommand as a PreToolUse
// hook on Bash, for every Claude session whatever else it tracks (qits-4720).
func withEnvironmentGuard(settings *orderedObject) {
	settingsHooks(settings).set("PreToolUse", []*orderedObject{
		newOrderedObject().
			set("matcher", "Bash").
			set("hooks", []*orderedObject{
				newOrderedObject().
					set("type", "command").
					set("command", EnvironmentGuardHookCommand).
					set("timeout", 5),
			}),
	})
}

func (a *ClaudeCodeAgent) withWorkLinks(settings *orderedObject) {
	hooks := settingsHooks(settings)
	hooks.set("MessageDisplay", []*orderedObject{
		newOrderedObject().set("hooks", []*orderedObject{
			newOrderedObject().
				set("type", "command").
				set("command", WorkLinksHookCommand).
				set("timeout", 5),
		}),
	})
	settings.set("statusLine", newOrderedObject().
		set("type", "command").
		set("command", WorkItemsStatusLineCommand).
		set("refreshInterval", 30))

	if a.platformDomain != "" && len(a.workLinkProjects) > 0 {
		footer := make([]*orderedObject, 0, len(a.workLinkProjects))
		for _, slug := range a.workLinkProjects {
			footer = append(footer, newOrderedObject().
				set("type", "regex").
				set("pattern", `(?<![\w/.-])(?<key>`+EscapeJSRegex(slug)+`-\d+)(?![\w-])`).
				set("url", "https://qits."+a.platformDomain+"/projects/"+slug+"/work/detail/{key}").
				set("label", "{key}"))
		}
		settings.set("footerLinksRegexes", footer)
	}
}

var jsRegexSpecial = regexp.MustCompile(`[\\^$.*+?()\[\]{}|/]`)

// EscapeJSRegex escapes JavaScript regex syntax characters (leaving '-' unescaped).
func EscapeJSRegex(literal string) string {
	return jsRegexSpecial.ReplaceAllStringFunc(literal, func(s string) string {
		return `\` + s
	})
}

// Capabilities probes `claude --help` and `claude --version`.
func (a *ClaudeCodeAgent) Capabilities(processes ProcessRunner, cwd string, env map[string]string) HarnessCapabilities {
	help, err := processes.Exec([]string{"claude", "--help"}, cwd, env, ProbeTimeout)
	if err != nil {
		return ShippedHarnessCapabilities(AgentTypeClaude, "claude --help failed: "+err.Error())
	}
	if help.TimedOut || help.ExitCode != 0 {
		why := fmt.Sprintf("claude --help exited %d", help.ExitCode)
		if help.TimedOut {
			why = fmt.Sprintf("claude --help did not answer within %ds", int(ProbeTimeout.Seconds()))
		}
		return ShippedHarnessCapabilities(AgentTypeClaude, why)
	}
	levels := ParseEffortLevels(help.Output())
	ver, verErr := processes.Exec([]string{"claude", "--version"}, cwd, env, ProbeTimeout)
	version := ""
	if verErr == nil {
		version = ParseClaudeVersion(ver)
	}
	probeFailed := len(levels) == 0
	probeDetail := ""
	if probeFailed {
		levels = slices.Clone(ClaudeEffortLevels)
		probeDetail = "claude --help no longer enumerates --effort levels"
	}
	return HarnessCapabilities{
		Harness:          AgentTypeClaude,
		HarnessVersion:   version,
		Models:           slices.Clone(ClaudeModels),
		ModelsEnumerated: false,
		EffortSupported:  true,
		EffortLevels:     levels,
		Authenticated:    false,
		AuthDetail:       "",
		ProbeFailed:      probeFailed,
		ProbeDetail:      probeDetail,
	}
}

var (
	effortParensRegex = regexp.MustCompile(`\(([^)]*)\)`)
	effortWordRegex   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	whitespaceRegex   = regexp.MustCompile(`\s+`)
)

// ParseEffortLevels extracts --effort levels from `claude --help` output.
func ParseEffortLevels(help string) []string {
	idx := strings.Index(help, "--effort")
	if idx < 0 {
		return nil
	}
	end := idx + 400
	if end > len(help) {
		end = len(help)
	}
	window := whitespaceRegex.ReplaceAllString(help[idx:end], " ")
	m := effortParensRegex.FindStringSubmatch(window)
	if len(m) < 2 {
		return nil
	}
	var levels []string
	for _, candidate := range strings.Split(m[1], ",") {
		level := strings.TrimSpace(candidate)
		if effortWordRegex.MatchString(level) {
			levels = append(levels, level)
		}
	}
	return levels
}

// ParseClaudeVersion returns the first token of `<harness> --version` output.
func ParseClaudeVersion(result ProcessResult) string {
	if result.TimedOut || result.ExitCode != 0 {
		return ""
	}
	out := strings.TrimSpace(result.Output())
	if i := strings.IndexByte(out, ' '); i >= 0 {
		return out[:i]
	}
	return out
}

// TranscriptPath returns projects/<escaped-cwd>/<sessionId>.jsonl relative to CLAUDE_CONFIG_DIR.
func (a *ClaudeCodeAgent) TranscriptPath(cwd, sessionID string) string {
	return filepath.Join("projects", escapeCwd(cwd), sessionID+".jsonl")
}

// SubagentsDir returns projects/<escaped-cwd>/<sessionId>/subagents relative to CLAUDE_CONFIG_DIR.
func (a *ClaudeCodeAgent) SubagentsDir(cwd, sessionID string) string {
	return filepath.Join("projects", escapeCwd(cwd), sessionID, "subagents")
}

// RemoteControlLogPath returns projects/<escaped-cwd>/<sessionId>.remote.log relative to CLAUDE_CONFIG_DIR.
func RemoteControlLogPath(cwd, sessionID string) string {
	return filepath.Join("projects", escapeCwd(cwd), sessionID+".remote.log")
}

func (a *ClaudeCodeAgent) remoteControlLogSessionID() string {
	if a.resumeSessionID != "" && !a.forkRequested {
		return a.resumeSessionID
	}
	return a.sessionID
}
