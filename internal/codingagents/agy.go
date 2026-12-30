package codingagents

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/editcheck"
)

const agyJSONStringFunction = `qits_mcp_json() { local s="$1" b='\' q='"'; s="${s//"$b"/"$b$b"}"; s="${s//"$q"/"$b$q"}"; s="${s//$'\n'/"${b}n"}"; s="${s//$'\r'/"${b}r"}"; s="${s//$'\t'/"${b}t"}"; printf '"%s"' "$s"; }`

// RemoteControlCommand turns Remote Control on from an interactive Antigravity prompt,
// avoiding the startup race between --remote-control and -i on a fresh conversation (qits-5678).
const RemoteControlCommand = "/remote-control"

// AgyCodeAgent renders Google Antigravity CLI (`agy`) invocations
// (interactive TTY, one-off headless print, and bidirectional stream-json chat).
type AgyCodeAgent struct {
	baseCodingAgent
	agentID      string
	mcpHeaderEnv map[string]string
	denyPrompts  bool
}

// AgyAgentStateDir returns the isolated durable Antigravity state directory for agentID
// under claudeMount (<claudeMount>/.gemini/antigravity-cli/agents/<agentID>).
// Returns "" when claudeMount is blank or agentID is not a single safe path segment.
func AgyAgentStateDir(claudeMount, agentID string) string {
	id := strings.TrimSpace(agentID)
	if strings.TrimSpace(claudeMount) == "" || !agyCommandID.MatchString(id) {
		return ""
	}
	return filepath.Join(configDirFor(claudeMount, apigen.AgentTypeAgy), "agents", id)
}

// RemoveAgyAgentState removes the isolated per-agent Antigravity state directory for agentID.
func RemoveAgyAgentState(claudeMount, agentID string) error {
	dir := AgyAgentStateDir(claudeMount, agentID)
	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

var _ CodingAgent = (*AgyCodeAgent)(nil)

// NewAgyCodeAgent constructs an unconfigured AgyCodeAgent.
func NewAgyCodeAgent() *AgyCodeAgent {
	return &AgyCodeAgent{baseCodingAgent: newBaseCodingAgent()}
}

// Fluent setters.

func (a *AgyCodeAgent) McpServer(key string, config McpConfig) CodingAgent {
	a.setMcpServer(key, config)
	return a
}
func (a *AgyCodeAgent) AllowedTools(tools []string) CodingAgent {
	a.addAllowedTools(tools)
	return a
}
func (a *AgyCodeAgent) InitialContext(context string) CodingAgent {
	a.initialContext = context
	return a
}
func (a *AgyCodeAgent) AppendSystemPrompt(text string) CodingAgent {
	a.systemPromptAppendix = text
	return a
}
func (a *AgyCodeAgent) Model(model string) CodingAgent {
	a.model = model
	return a
}
func (a *AgyCodeAgent) Effort(effort string) CodingAgent {
	a.effort = effort
	return a
}
func (a *AgyCodeAgent) Autocompact(size string) CodingAgent {
	a.autocompact = size
	return a
}
func (a *AgyCodeAgent) RemoteControl(name string) CodingAgent {
	a.remoteControlName = strings.TrimSpace(name)
	return a
}
func (a *AgyCodeAgent) RenderNotes() []string { return slices.Clone(a.renderNotes) }
func (a *AgyCodeAgent) Environment(key, value string) CodingAgent {
	a.environment[key] = value
	return a
}
func (a *AgyCodeAgent) SkipPermissions() CodingAgent {
	a.skipPermissions = true
	return a
}

// DenyPrompts refuses the tools that ask a person something, as nobody answers there (qits-5626).
func (a *AgyCodeAgent) DenyPrompts() CodingAgent {
	a.denyPrompts = true
	return a
}
func (a *AgyCodeAgent) FlatOutput() CodingAgent {
	a.flatOutput = true
	return a
}
func (a *AgyCodeAgent) PlainTextOutput() CodingAgent {
	a.plainTextOutput = true
	return a
}
func (a *AgyCodeAgent) SessionID(uuid string) CodingAgent {
	a.sessionID = uuid
	return a
}
func (a *AgyCodeAgent) Resume(sessionID string) CodingAgent {
	a.resumeSessionID = sessionID
	return a
}
func (a *AgyCodeAgent) Fork(newUUID string) CodingAgent {
	a.sessionID = newUUID
	a.forkRequested = true
	return a
}
func (a *AgyCodeAgent) SessionReporting(url string) CodingAgent {
	a.sessionReportingURL = url
	return a
}
func (a *AgyCodeAgent) ActivityTracking(on bool) CodingAgent {
	a.activityTracking = on
	return a
}
func (a *AgyCodeAgent) WorkLinks(enabled bool, projectSlugs []string, domain string) CodingAgent {
	a.setWorkLinks(enabled, projectSlugs, domain)
	return a
}
func (a *AgyCodeAgent) DisabledPlugins(plugins []string) CodingAgent {
	a.setDisabledPlugins(plugins)
	return a
}

// AgentID scopes this launch's durable Antigravity state (conversations, brain,
// annotations, summaries DB, presence) under agents/<id> on the shared mount (qits-6028).
func (a *AgyCodeAgent) AgentID(id string) *AgyCodeAgent {
	a.agentID = strings.TrimSpace(id)
	return a
}

func (a *AgyCodeAgent) validateAgySession() error {
	if a.forkRequested {
		return errors.New("Antigravity does not support fork")
	}
	if a.agentID != "" && !agyCommandID.MatchString(a.agentID) {
		return fmt.Errorf("invalid agent id: %s", a.agentID)
	}
	return a.validateSessionConfig(isValidUUID)
}

// Start renders the interactive Antigravity TTY launch.
func (a *AgyCodeAgent) Start() (LaunchSpec, error) {
	if err := a.validateAgySession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	if err := a.appendPerLaunchHome(&script, true); err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	cmd.WriteString("agy --no-server")
	a.appendRemoteControl(&cmd, a.resumeSessionID == "" && strings.TrimSpace(a.initialContext) != "")
	a.appendCommonFlags(&cmd)
	a.appendSettings(&cmd, true)
	if strings.TrimSpace(a.initialContext) != "" {
		cmd.WriteString(" -i ")
		cmd.WriteString(shellQuote(a.initialContext))
	}
	script.WriteByte('\n')
	script.WriteString(agyDirScript)
	script.WriteByte('\n')
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: true, Environment: a.withEgressProxy()}, nil
}

// Run renders a one-off headless `agy -p=<prompt>` launch.
func (a *AgyCodeAgent) Run(prompt string) (LaunchSpec, error) {
	if err := a.validateAgySession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	if err := a.appendPerLaunchHome(&script, false); err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	cmd.WriteString("agy --no-server")
	if a.plainTextOutput {
		cmd.WriteString(" --output-format text")
	} else {
		cmd.WriteString(" --output-format stream-json")
	}
	a.appendCommonFlags(&cmd)
	a.appendSettings(&cmd, false)
	cmd.WriteString(" -p=")
	cmd.WriteString(shellQuote(prompt))
	script.WriteByte('\n')
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: false, Environment: a.withEgressProxy()}, nil
}

// Chat renders the bidirectional stream-json chat launch.
func (a *AgyCodeAgent) Chat() (LaunchSpec, error) {
	if err := a.validateAgySession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	if err := a.appendPerLaunchHome(&script, false); err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	cmd.WriteString("agy --no-server")
	a.appendRemoteControl(&cmd, false)
	cmd.WriteString(" --input-format stream-json --output-format stream-json")
	a.appendCommonFlags(&cmd)
	a.appendSettings(&cmd, false)
	cmd.WriteString(" -p=''")
	script.WriteByte('\n')
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: false, Environment: a.withEgressProxy()}, nil
}

// appendRemoteControl turns Remote Control on, and names agy's log after the command, so that
// AgentKillWatch finds what became of the remote session (qits-5311). Without a command to name it
// after, agy names its log itself. When deferRemoteControl is set, --remote-control is omitted on
// the command line and typed via /remote-control once idle to avoid the fresh -i race (qits-5678),
// while --log-file is still passed so AgentKillWatch tracks the remote session.
func (a *AgyCodeAgent) appendRemoteControl(cmd *strings.Builder, deferRemoteControl bool) {
	if a.remoteControlName == "" {
		return
	}
	if !deferRemoteControl {
		cmd.WriteString(" --remote-control")
	}
	report, err := url.Parse(a.sessionReportingURL)
	if err != nil {
		return
	}
	if name, ok := agyRemoteLogName(report.Query().Get("commandId")); ok {
		cmd.WriteString(` --log-file "$HOME/.gemini/antigravity-cli/log/`)
		cmd.WriteString(name)
		cmd.WriteByte('"')
	}
}

func (a *AgyCodeAgent) appendCommonFlags(cmd *strings.Builder) {
	if a.skipPermissions {
		cmd.WriteString(" --dangerously-skip-permissions")
	}
	if a.resumeSessionID != "" {
		cmd.WriteString(" --conversation ")
		cmd.WriteString(a.resumeSessionID)
	}
	if strings.TrimSpace(a.model) != "" {
		cmd.WriteString(" --model ")
		cmd.WriteString(shellQuote(a.model))
	}
	if strings.TrimSpace(a.effort) != "" {
		cmd.WriteString(" --effort ")
		cmd.WriteString(shellQuote(a.effort))
	}
}

// appendPerLaunchHome creates a throwaway per-launch $HOME for the hooks and MCP
// servers of this launch, isolating each agent's durable Antigravity state
// (conversations, brain, annotations, summaries DB, presence) under
// $QITS_AGY_HOME/.gemini/antigravity-cli/agents/<agentID> (or a throwaway dir
// when agentID is empty) while symlinking only shared node-level assets (OAuth
// tokens, bin/builtin/settings/media_cas, log, and shared cache entries) (qits-6028).
func (a *AgyCodeAgent) appendPerLaunchHome(script *strings.Builder, interactive bool) error {
	script.WriteString("QITS_AGY_HOME=\"$HOME\"\n")
	script.WriteString("QITS_AGY_SHARED=\"$QITS_AGY_HOME/.gemini/antigravity-cli\"\n")
	script.WriteString("export HOME=\"$(mktemp -d /tmp/qits-agy-XXXXXX)\"\n")
	script.WriteString("trap 'rm -rf \"$HOME\"' EXIT\n")
	script.WriteString("mkdir -p \"$QITS_AGY_SHARED/log\" \"$HOME/.gemini/config\"\n")
	if a.agentID != "" {
		script.WriteString("QITS_AGY_STATE=\"$QITS_AGY_SHARED/agents/" + a.agentID + "\"\n")
		script.WriteString("( umask 077; mkdir -p \"$QITS_AGY_STATE/cache\" )\n")
		script.WriteString("ln -s \"$QITS_AGY_STATE\" \"$HOME/.gemini/antigravity-cli\"\n")
	} else {
		script.WriteString("QITS_AGY_STATE=\"$HOME/.gemini/antigravity-cli\"\n")
		script.WriteString("( umask 077; mkdir -p \"$QITS_AGY_STATE/cache\" )\n")
	}
	script.WriteString("ln -sfn \"$QITS_AGY_SHARED/log\" \"$QITS_AGY_STATE/log\"\n")
	script.WriteString("for f in antigravity-oauth-token antigravity-oauth-token-unified antigravity-oauth-token-unified-session; do\n")
	script.WriteString("  rm -f \"$QITS_AGY_STATE/$f\"\n")
	script.WriteString("  if [ -e \"$QITS_AGY_SHARED/$f\" ]; then\n")
	script.WriteString("    ln -s \"$QITS_AGY_SHARED/$f\" \"$QITS_AGY_STATE/$f\"\n")
	script.WriteString("  fi\n")
	script.WriteString("done\n")
	script.WriteString("for f in bin builtin settings.json telemetry_force_disabled media_cas; do\n")
	script.WriteString("  [ -L \"$QITS_AGY_STATE/$f\" ] && rm -f \"$QITS_AGY_STATE/$f\"\n")
	script.WriteString("  if [ -e \"$QITS_AGY_SHARED/$f\" ]; then\n")
	script.WriteString("    ln -s \"$QITS_AGY_SHARED/$f\" \"$QITS_AGY_STATE/$f\"\n")
	script.WriteString("  fi\n")
	script.WriteString("done\n")
	script.WriteString("for f in onboarding.json marketplaces default_project_id.txt; do\n")
	script.WriteString("  [ -L \"$QITS_AGY_STATE/cache/$f\" ] && rm -f \"$QITS_AGY_STATE/cache/$f\"\n")
	script.WriteString("  if [ -e \"$QITS_AGY_SHARED/cache/$f\" ]; then\n")
	script.WriteString("    ln -s \"$QITS_AGY_SHARED/cache/$f\" \"$QITS_AGY_STATE/cache/$f\"\n")
	script.WriteString("  fi\n")
	script.WriteString("done\n")
	if a.agentID != "" && a.resumeSessionID != "" {
		sid := a.resumeSessionID
		script.WriteString("if [ ! -e \"$QITS_AGY_STATE/conversations/" + sid + ".pb\" ] && [ -f \"$QITS_AGY_SHARED/conversations/" + sid + ".pb\" ]; then\n")
		script.WriteString("  ( umask 077\n")
		script.WriteString("    mkdir -p \"$QITS_AGY_STATE/conversations\"\n")
		script.WriteString("    cp -p \"$QITS_AGY_SHARED/conversations/" + sid + ".pb\" \"$QITS_AGY_STATE/conversations/" + sid + ".pb\"\n")
		script.WriteString("    if [ -d \"$QITS_AGY_SHARED/brain/" + sid + "\" ] && [ ! -e \"$QITS_AGY_STATE/brain/" + sid + "\" ]; then\n")
		script.WriteString("      mkdir -p \"$QITS_AGY_STATE/brain\"\n")
		script.WriteString("      cp -a \"$QITS_AGY_SHARED/brain/" + sid + "\" \"$QITS_AGY_STATE/brain/" + sid + "\"\n")
		script.WriteString("    fi\n")
		script.WriteString("    if [ -f \"$QITS_AGY_SHARED/annotations/" + sid + ".pbtxt\" ] && [ ! -e \"$QITS_AGY_STATE/annotations/" + sid + ".pbtxt\" ]; then\n")
		script.WriteString("      mkdir -p \"$QITS_AGY_STATE/annotations\"\n")
		script.WriteString("      cp -p \"$QITS_AGY_SHARED/annotations/" + sid + ".pbtxt\" \"$QITS_AGY_STATE/annotations/" + sid + ".pbtxt\"\n")
		script.WriteString("    fi\n")
		script.WriteString("  )\n")
		script.WriteString("fi\n")
	}
	script.WriteString("if [ -d \"$QITS_AGY_HOME/.gemini/config\" ]; then\n")
	script.WriteString("  for e in \"$QITS_AGY_HOME/.gemini/config\"/*; do\n")
	script.WriteString("    [ -e \"$e\" ] || continue\n")
	script.WriteString("    b=\"$(basename \"$e\")\"\n")
	script.WriteString("    [ \"$b\" = 'mcp_config.json' ] || [ \"$b\" = 'hooks.json' ] && continue\n")
	script.WriteString("    ln -s \"$e\" \"$HOME/.gemini/config/$b\"\n")
	script.WriteString("  done\n")
	script.WriteString("fi")

	if err := a.appendAgyMcpConfig(script); err != nil {
		return err
	}
	a.appendDisabledPlugins(script)
	if err := a.appendAgyHooksConfig(script, interactive); err != nil {
		return err
	}
	// Catch SIGTERM in the wrapper shell so it waits for the foreground agy process
	// to finish its graceful shutdown (including deleting its Remote Control instance)
	// before the EXIT trap removes the per-launch $HOME. Caught traps reset to SIG_DFL
	// across execve, so agy still receives SIGTERM normally (qits-6020).
	script.WriteString("\ntrap ':' TERM")
	return nil
}

func (a *AgyCodeAgent) appendAgyMcpConfig(script *strings.Builder) error {
	if len(a.mcpServers) == 0 {
		a.mcpHeaderEnv = nil
		return nil
	}
	headerEnv := make(map[string]string)
	var headerOrder []string
	servers := newOrderedObject()
	for _, entry := range a.mcpServers {
		servers.set(entry.key, agyMcpObject(entry.config, headerEnv, &headerOrder))
	}
	a.mcpHeaderEnv = headerEnv
	jsonStr := newOrderedObject().set("mcpServers", servers).encode()

	script.WriteByte('\n')
	if len(headerEnv) > 0 {
		script.WriteString(agyJSONStringFunction)
		script.WriteByte('\n')
	}
	script.WriteString("( umask 077; {\n")
	from := 0
	for _, variable := range headerOrder {
		marker := `"\u0001` + variable + `\u0001"`
		at := strings.Index(jsonStr[from:], marker)
		if at < 0 {
			return errors.New("MCP header marker vanished from the rendered config")
		}
		at += from
		script.WriteString("printf '%s' ")
		script.WriteString(shellQuote(jsonStr[from:at]))
		script.WriteByte('\n')
		script.WriteString(`qits_mcp_json "$` + variable + "\"\n")
		from = at + len(marker)
	}
	script.WriteString("printf '%s\\n' ")
	script.WriteString(shellQuote(jsonStr[from:]))
	script.WriteString("\n} > \"$HOME/.gemini/config/mcp_config.json\" )")
	if len(headerOrder) > 0 {
		script.WriteString("\nunset -f qits_mcp_json\nunset")
		for _, variable := range headerOrder {
			script.WriteByte(' ')
			script.WriteString(variable)
		}
	}
	return nil
}

func agyMcpObject(config McpConfig, headerEnv map[string]string, order *[]string) *orderedObject {
	obj := newOrderedObject()
	if config.Type == "stdio" {
		obj.set("command", config.Command)
		obj.set("disabled", false)
		return obj
	}
	obj.set("serverUrl", config.URL)
	if len(config.Headers) > 0 {
		marked := newOrderedObject()
		for _, name := range slices.Sorted(maps.Keys(config.Headers)) {
			variable := fmt.Sprintf("%s%d", MCPHeaderEnvPrefix, len(headerEnv))
			headerEnv[variable] = config.Headers[name]
			*order = append(*order, variable)
			marked.set(name, "\x01"+variable+"\x01")
		}
		obj.set("headers", marked)
	}
	obj.set("disabled", false)
	return obj
}

// AgyEnvironmentGuardHookCommand is EnvironmentGuardHookCommand for Antigravity's PreToolUse
// (qits-5302): the command is toolCall.args.CommandLine, and only a "deny" on stdout refuses, as a
// failing hook lets the call through. Any other call gets {}, which leaves the permission checks as
// they are.
var AgyEnvironmentGuardHookCommand = environmentGuard("CommandLine",
	`printf '%s\n' `+shellQuote(newOrderedObject().
		set("decision", "deny").
		set("reason", EnvironmentGuardRefusal).encode())+`; exit 0`) + `; printf '{}'`

// agyAskTools ask the person a question, or for a permission that the model wants.
const agyAskTools = "ask_question|ask_permission"

// agyDialogTools matches the tools that ask the person something also when permissions are skipped:
// agyAskTools, and an MCP server's elicitation.
const agyDialogTools = agyAskTools + "|" + agyMcpTools

const agyMcpTools = ".*mcp.*"

// AgyAskRefusal is what an agent without a person reads in place of an answer.
const AgyAskRefusal = "Nobody reads this. Decide yourself, or ask @desk on your work item; only a person can decide: file an issue."

var agyDenyAskCommand = `printf '%s\n' ` + shellQuote(newOrderedObject().set("decision", "deny").set("reason", AgyAskRefusal).encode())

// agySessionStart is the staged answer of the SessionStart hook that brings the system prompt text.
const agySessionStart = `"$HOME/.gemini/config/qits-session-start.json"`

// appendAgyHooksConfig stages hooks.json: the environment guard for every launch, the session
// reporting when it is on, and the system prompt text. Antigravity has no flag for that text, so its
// SessionStart hook injects it as a system message (qits-5304). It runs once per conversation and
// the message stays in it: a resumed conversation has the text it began with.
func (a *AgyCodeAgent) appendAgyHooksConfig(script *strings.Builder, interactive bool) error {
	config := newOrderedObject().set("qits-environment-guard", newOrderedObject().
		set("PreToolUse", []*orderedObject{agyToolHook("run_command", agyHook(AgyEnvironmentGuardHookCommand, 5))}))
	if a.denyPrompts {
		config.set("qits-no-questions", newOrderedObject().
			set("PreToolUse", []*orderedObject{agyToolHook(agyAskTools, agyHook(agyDenyAskCommand, 5))}))
	}
	answer := `printf '{}'`
	if text := a.systemPromptText(); text != "" {
		answer = "cat " + agySessionStart
		inject := newOrderedObject().set("injectSteps", []*orderedObject{
			newOrderedObject().set("systemMessage", newOrderedObject().set("systemMessage", text))})
		script.WriteString("\n( umask 077; printf '%s\\n' ")
		script.WriteString(shellQuote(inject.encode()))
		script.WriteString(" > " + agySessionStart + " )")
	}
	if a.sessionReportingURL != "" {
		if strings.Contains(a.sessionReportingURL, "'") {
			return fmt.Errorf("session-reporting URL must not contain quotes: %s", a.sessionReportingURL)
		}
		report := `curl -fsS -m 5 -X POST -H "Content-Type: application/json" --data-binary @- ` +
			a.sessionReportingURL + ` >/dev/null 2>&1 || true; `
		post := []*orderedObject{agyHook(report+`printf '{}'`, 10)}
		entry := newOrderedObject().set("SessionStart", []*orderedObject{agyHook(report+answer, 10)})
		if a.activityTracking {
			entry.set("PreInvocation", post)
			entry.set("Stop", post)
			if interactive {
				// Calls that may open a dialog, and their end (workspacemode, observeAgy). No hook
				// tells of a permission dialog, so without a skip every call may open one.
				matcher := ".*"
				switch {
				case a.skipPermissions && a.denyPrompts: // a refused call opens nothing
					matcher = agyMcpTools
				case a.skipPermissions:
					matcher = agyDialogTools
				}
				calls := []*orderedObject{agyToolHook(matcher, post...)}
				entry.set("PreToolUse", calls)
				entry.set("PostToolUse", calls)
			}
		}
		config.set("qits-session-reporting", entry)
	} else if a.systemPromptText() != "" {
		config.set("qits-system-prompt", newOrderedObject().set("SessionStart", []*orderedObject{agyHook(answer, 10)}))
	}
	if check := a.agyEditCheck(); check != nil {
		config.set("qits-edit-check", check)
	}
	script.WriteString("\n( umask 077; printf '%s\\n' ")
	script.WriteString(shellQuote(config.encode()))
	script.WriteString(" > \"$HOME/.gemini/config/hooks.json\" )")
	return nil
}

// agyEditCheck tells the agent the errors in the Go and TypeScript files it edited, right after the
// edit (qits-5372). A surface turns a language off as it does for Claude Code, by disabling its
// language server's plugin. nil when both are off.
func (a *AgyCodeAgent) agyEditCheck() *orderedObject {
	report := editcheck.Name + " " + editcheck.Report
	on := false
	for _, l := range []struct{ plugin, language string }{{"gopls-lsp", editcheck.Go}, {"typescript-lsp", editcheck.TypeScript}} {
		if !slices.ContainsFunc(a.disabledPlugins, func(id string) bool { return agyPluginName(id) == l.plugin }) {
			report += " " + l.language
			on = true
		}
	}
	if !on {
		return nil
	}
	return newOrderedObject().
		set("PostToolUse", []*orderedObject{agyToolHook("write_file|edit_file", agyHook(editcheck.Name+" "+editcheck.Note, 5))}).
		set("PostInvocation", []*orderedObject{agyHook(report, 30)})
}

// agyHook is one handler of hooks.json; timeout is in seconds.
func agyHook(command string, timeout int) *orderedObject {
	return newOrderedObject().set("type", "command").set("command", command).set("timeout", timeout)
}

// agyToolHook groups hooks under the tool names a tool event matches.
func agyToolHook(matcher string, hooks ...*orderedObject) *orderedObject {
	return newOrderedObject().set("matcher", matcher).set("hooks", hooks)
}

func (a *AgyCodeAgent) withEgressProxy() map[string]string {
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

// Capabilities probes `agy --version`, `agy --help`, and `agy models`.
func (a *AgyCodeAgent) Capabilities(processes ProcessRunner, cwd string, env map[string]string) HarnessCapabilities {
	ver, err := processes.Exec([]string{"agy", "--version"}, cwd, env, ProbeTimeout)
	if err != nil {
		return ShippedHarnessCapabilities(apigen.AgentTypeAgy, "agy --version failed: "+err.Error())
	}
	if ver.TimedOut || ver.ExitCode != 0 {
		why := fmt.Sprintf("agy --version exited %d", ver.ExitCode)
		if ver.TimedOut {
			why = fmt.Sprintf("agy --version did not answer within %ds", int(ProbeTimeout.Seconds()))
		}
		return ShippedHarnessCapabilities(apigen.AgentTypeAgy, why)
	}
	version := ParseClaudeVersion(ver)

	levels := slices.Clone(AgyEffortLevels)
	if help, helpErr := processes.Exec([]string{"agy", "--help"}, cwd, env, ProbeTimeout); helpErr == nil && !help.TimedOut && help.ExitCode == 0 {
		if parsed := ParseAgyEffortLevels(help.Output()); len(parsed) > 0 {
			levels = parsed
		}
	}

	models := slices.Clone(AgyModels)
	modelsEnumerated := false
	if modRes, modErr := processes.Exec([]string{"agy", "models"}, cwd, env, ProbeTimeout); modErr == nil && !modRes.TimedOut && modRes.ExitCode == 0 {
		if parsed := ParseAgyModels(modRes.Stdout); len(parsed) > 0 {
			models = parsed
			modelsEnumerated = true
		}
	}

	return HarnessCapabilities{
		Harness:          apigen.AgentTypeAgy,
		HarnessVersion:   version,
		Models:           models,
		ModelsEnumerated: modelsEnumerated,
		EffortSupported:  true,
		EffortLevels:     levels,
		Authenticated:    false,
		AuthDetail:       "",
		ProbeFailed:      false,
		ProbeDetail:      "",
	}
}

var agyModelIDRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*-[a-z0-9._-]+$`)

// ParseAgyEffortLevels extracts --effort levels from `agy --help` output
// (which formats choices as `(none|low|medium|high|xhigh|max)`).
func ParseAgyEffortLevels(help string) []string {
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
	sep := "|"
	if !strings.Contains(m[1], "|") {
		sep = ","
	}
	var levels []string
	for _, candidate := range strings.Split(m[1], sep) {
		level := strings.TrimSpace(candidate)
		if effortWordRegex.MatchString(level) {
			levels = append(levels, level)
		}
	}
	return levels
}

// ParseAgyModels extracts ordered model ids from `agy models` stdout,
// stripping carriage-return spinner frames.
func ParseAgyModels(output string) []string {
	var models []string
	seen := make(map[string]struct{})
	for _, rawLine := range strings.Split(output, "\n") {
		if cr := strings.LastIndexByte(rawLine, '\r'); cr >= 0 {
			rawLine = rawLine[cr+1:]
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		if !agyModelIDRegex.MatchString(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		models = append(models, id)
	}
	return models
}

// TranscriptPath returns brain/<sessionId>/.system_generated/logs/transcript.jsonl
// relative to <claudeMount>/.gemini/antigravity-cli.
func (a *AgyCodeAgent) TranscriptPath(_ string, sessionID string) string {
	return filepath.Join("brain", sessionID, ".system_generated", "logs", "transcript.jsonl")
}

// SubagentsDir returns the directory where agy lists the subagents a session spawned, relative to
// the agy config dir. Their transcripts are elsewhere: see AgySubagentsOf.
func (a *AgyCodeAgent) SubagentsDir(_ string, sessionID string) string {
	return filepath.Join("brain", sessionID, ".system_generated", "subagents")
}
