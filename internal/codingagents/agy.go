package codingagents

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

const agyJSONStringFunction = `qits_mcp_json() { local s="$1" b='\' q='"'; s="${s//"$b"/"$b$b"}"; s="${s//"$q"/"$b$q"}"; s="${s//$'\n'/"${b}n"}"; s="${s//$'\r'/"${b}r"}"; s="${s//$'\t'/"${b}t"}"; printf '"%s"' "$s"; }`

// AgyCodeAgent renders Google Antigravity CLI (`agy`) invocations
// (interactive TTY, one-off headless print, and bidirectional stream-json chat).
type AgyCodeAgent struct {
	baseCodingAgent
	mcpHeaderEnv map[string]string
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
	if strings.TrimSpace(text) != "" {
		a.note("Antigravity CLI has no --append-system-prompt flag, so this surface's steering text was not rendered.")
	}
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
func (a *AgyCodeAgent) AgentConfig(dir string, enabledPlugins map[string]bool) CodingAgent {
	a.setAgentConfig(dir, enabledPlugins)
	return a
}
func (a *AgyCodeAgent) DisabledPlugins(plugins []string) CodingAgent {
	a.setDisabledPlugins(plugins)
	return a
}

func (a *AgyCodeAgent) validateAgySession() error {
	if a.forkRequested {
		return errors.New("Antigravity does not support fork")
	}
	return a.validateSessionConfig(isValidUUID)
}

func (a *AgyCodeAgent) needsPerLaunchHome() bool {
	return len(a.mcpServers) > 0 || a.sessionReportingURL != ""
}

// Start renders the interactive Antigravity TTY launch.
func (a *AgyCodeAgent) Start() (LaunchSpec, error) {
	if err := a.validateAgySession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	staged, err := a.appendPerLaunchHome(&script)
	if err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	if staged {
		cmd.WriteString("agy --no-server")
	} else {
		cmd.WriteString("exec agy")
	}
	if a.remoteControlName != "" {
		cmd.WriteString(" --remote-control")
	}
	a.appendCommonFlags(&cmd)
	a.appendSettings(&cmd)
	if strings.TrimSpace(a.initialContext) != "" {
		cmd.WriteString(" -i ")
		cmd.WriteString(shellQuote(a.initialContext))
	}
	if staged {
		script.WriteByte('\n')
	}
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: true, Environment: a.withEgressProxy()}, nil
}

// Run renders a one-off headless `agy -p=<prompt>` launch.
func (a *AgyCodeAgent) Run(prompt string) (LaunchSpec, error) {
	if err := a.validateAgySession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	staged, err := a.appendPerLaunchHome(&script)
	if err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	cmd.WriteString("agy")
	if staged {
		cmd.WriteString(" --no-server")
	}
	if a.plainTextOutput {
		cmd.WriteString(" --output-format text")
	} else {
		cmd.WriteString(" --output-format stream-json")
	}
	a.appendCommonFlags(&cmd)
	a.appendSettings(&cmd)
	cmd.WriteString(" -p=")
	cmd.WriteString(shellQuote(prompt))
	if staged {
		script.WriteByte('\n')
	}
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: false, Environment: a.withEgressProxy()}, nil
}

// Chat renders the bidirectional stream-json chat launch.
func (a *AgyCodeAgent) Chat() (LaunchSpec, error) {
	if err := a.validateAgySession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	staged, err := a.appendPerLaunchHome(&script)
	if err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	if staged {
		cmd.WriteString("agy --no-server")
	} else {
		cmd.WriteString("exec agy")
	}
	if a.remoteControlName != "" {
		cmd.WriteString(" --remote-control")
	}
	cmd.WriteString(" --input-format stream-json --output-format stream-json")
	a.appendCommonFlags(&cmd)
	a.appendSettings(&cmd)
	cmd.WriteString(" -p=''")
	if staged {
		script.WriteByte('\n')
	}
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: false, Environment: a.withEgressProxy()}, nil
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

// appendSettings renders this launch's settings.json keys into one --settings object, which agy
// (1.6.4) never saves. Only keys of its schema may stand in it: agy refuses to start on another.
func (a *AgyCodeAgent) appendSettings(cmd *strings.Builder) {
	settings := newOrderedObject()
	// The list replaces the saved allow rules for the session; saved deny and ask rules still hold.
	if allow := a.permissionRules(); len(allow) > 0 {
		settings.set("permissions", newOrderedObject().set("allow", allow))
	}
	if settings.len() > 0 {
		cmd.WriteString(" --settings ")
		cmd.WriteString(shellQuote(settings.encode()))
	}
}

// permissionRules are the allowed tools as agy's permission rules: Claude's mcp__<server>__<tool>
// is mcp(<server>/<tool>), where the tool is a full name or *. What has no such rule is noted, not
// widened: agy asks for it.
func (a *AgyCodeAgent) permissionRules() []string {
	var rules, unmatched []string
	for _, tool := range a.allowedTools {
		rule, ok := a.permissionRule(strings.TrimSpace(tool))
		switch {
		case !ok:
			unmatched = append(unmatched, tool)
		case !slices.Contains(rules, rule):
			rules = append(rules, rule)
		}
	}
	if len(unmatched) > 0 {
		a.note("Antigravity CLI has no permission rule for these allowed tools, so it asks for them: " + strings.Join(unmatched, ", "))
	}
	return rules
}

func (a *AgyCodeAgent) permissionRule(tool string) (string, bool) {
	// The attached servers name the split, the longest key first: a key may hold "__" itself.
	server, name := "", ""
	for _, entry := range a.mcpServers {
		if len(entry.key) <= len(server) {
			continue
		}
		if tool == "mcp__"+entry.key {
			server, name = entry.key, "*"
		} else if rest, ok := strings.CutPrefix(tool, "mcp__"+entry.key+"__"); ok {
			server, name = entry.key, rest
		}
	}
	if server == "" || name != "*" && !agyToolName.MatchString(name) {
		return "", false
	}
	return "mcp(" + server + "/" + name + ")", true
}

var agyToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// appendPerLaunchHome creates a throwaway per-launch $HOME when MCP servers or
// session-reporting hooks need staging, symlinking $HOME/.gemini/antigravity-cli
// back to the shared credential volume so OAuth tokens, brain transcripts, and
// conversations remain shared while secrets and hooks stay scoped to this launch.
func (a *AgyCodeAgent) appendPerLaunchHome(script *strings.Builder) (bool, error) {
	if !a.needsPerLaunchHome() {
		a.mcpHeaderEnv = nil
		return false, nil
	}
	script.WriteString("QITS_AGY_HOME=\"$HOME\"\n")
	script.WriteString("export HOME=\"$(mktemp -d /tmp/qits-agy-XXXXXX)\"\n")
	script.WriteString("trap 'rm -rf \"$HOME\"' EXIT\n")
	script.WriteString("mkdir -p \"$QITS_AGY_HOME/.gemini/antigravity-cli\" \"$HOME/.gemini/config\"\n")
	script.WriteString("ln -s \"$QITS_AGY_HOME/.gemini/antigravity-cli\" \"$HOME/.gemini/antigravity-cli\"\n")
	script.WriteString("if [ -d \"$QITS_AGY_HOME/.gemini/config\" ]; then\n")
	script.WriteString("  for e in \"$QITS_AGY_HOME/.gemini/config\"/*; do\n")
	script.WriteString("    [ -e \"$e\" ] || continue\n")
	script.WriteString("    b=\"$(basename \"$e\")\"\n")
	script.WriteString("    [ \"$b\" = 'mcp_config.json' ] || [ \"$b\" = 'hooks.json' ] && continue\n")
	script.WriteString("    ln -s \"$e\" \"$HOME/.gemini/config/$b\"\n")
	script.WriteString("  done\n")
	script.WriteString("fi")

	if err := a.appendAgyMcpConfig(script); err != nil {
		return false, err
	}
	if err := a.appendAgyHooksConfig(script); err != nil {
		return false, err
	}
	return true, nil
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

func (a *AgyCodeAgent) appendAgyHooksConfig(script *strings.Builder) error {
	if a.sessionReportingURL == "" {
		return nil
	}
	if strings.Contains(a.sessionReportingURL, "'") {
		return fmt.Errorf("session-reporting URL must not contain quotes: %s", a.sessionReportingURL)
	}
	post := `curl -fsS -m 5 -X POST -H "Content-Type: application/json" --data-binary @- ` +
		a.sessionReportingURL + ` >/dev/null 2>&1 || true; printf '{}'`
	handler := []*orderedObject{
		newOrderedObject().
			set("type", "command").
			set("command", post).
			set("timeout", 10),
	}
	entry := newOrderedObject().set("SessionStart", handler)
	if a.activityTracking {
		entry.set("PreInvocation", handler)
		entry.set("Stop", handler)
	}
	hooksJSON := newOrderedObject().set("qits-session-reporting", entry).encode()
	script.WriteString("\n( umask 077; printf '%s\\n' ")
	script.WriteString(shellQuote(hooksJSON))
	script.WriteString(" > \"$HOME/.gemini/config/hooks.json\" )")
	return nil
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

// SubagentsDir returns brain/<sessionId>/subagents relative to the agy config dir.
func (a *AgyCodeAgent) SubagentsDir(_ string, sessionID string) string {
	return filepath.Join("brain", sessionID, "subagents")
}
