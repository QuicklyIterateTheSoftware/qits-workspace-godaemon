package codingagents

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

const kimiJSONStringFunction = `qits_mcp_json() { local s="$1" b='\' q='"'; s="${s//"$b"/"$b$b"}"; s="${s//"$q"/"$b$q"}"; s="${s//$'\n'/"${b}n"}"; s="${s//$'\r'/"${b}r"}"; s="${s//$'\t'/"${b}t"}"; printf '"%s"' "$s"; }`

var kimiActivityEvents = []string{"UserPromptSubmit", "Stop", "Notification", "SessionEnd"}

// KimiCodeAgent renders Kimi Code CLI launches (interactive/run symlink farm +
// ACP chat).
type KimiCodeAgent struct {
	baseCodingAgent
	mcpHeaderEnv map[string]string
}

var _ CodingAgent = (*KimiCodeAgent)(nil)

// NewKimiCodeAgent constructs an unconfigured KimiCodeAgent.
func NewKimiCodeAgent() *KimiCodeAgent {
	return &KimiCodeAgent{baseCodingAgent: newBaseCodingAgent()}
}

func (a *KimiCodeAgent) McpServer(key string, config McpConfig) CodingAgent {
	a.setMcpServer(key, config)
	return a
}
func (a *KimiCodeAgent) AllowedTools(tools []string) CodingAgent {
	a.addAllowedTools(tools)
	return a
}
func (a *KimiCodeAgent) InitialContext(context string) CodingAgent {
	a.initialContext = context
	return a
}
func (a *KimiCodeAgent) AppendSystemPrompt(text string) CodingAgent {
	if strings.TrimSpace(text) != "" {
		a.note("Kimi Code has no system-prompt appendix on either channel, so this surface's steering text was not rendered.")
	}
	return a
}
func (a *KimiCodeAgent) Model(model string) CodingAgent {
	a.model = model
	return a
}
func (a *KimiCodeAgent) Effort(effort string) CodingAgent {
	if strings.TrimSpace(effort) != "" {
		a.note("Kimi Code has no effort concept, so the configured effort level '" + effort + "' was not rendered.")
	}
	return a
}
func (a *KimiCodeAgent) Autocompact(size string) CodingAgent {
	a.autocompact = size
	return a
}
func (a *KimiCodeAgent) RemoteControl(name string) CodingAgent {
	if strings.TrimSpace(name) != "" {
		a.note("Kimi Code has no Remote Control mechanism, so remote control was not enabled.")
	}
	return a
}
func (a *KimiCodeAgent) RenderNotes() []string { return slices.Clone(a.renderNotes) }
func (a *KimiCodeAgent) Environment(key, value string) CodingAgent {
	a.environment[key] = value
	return a
}
func (a *KimiCodeAgent) SkipPermissions() CodingAgent {
	a.skipPermissions = true
	return a
}
func (a *KimiCodeAgent) FlatOutput() CodingAgent {
	a.flatOutput = true
	return a
}
func (a *KimiCodeAgent) PlainTextOutput() CodingAgent {
	a.plainTextOutput = true
	return a
}
func (a *KimiCodeAgent) SessionID(uuid string) CodingAgent {
	a.sessionID = uuid
	return a
}
func (a *KimiCodeAgent) Resume(sessionID string) CodingAgent {
	a.resumeSessionID = sessionID
	return a
}
func (a *KimiCodeAgent) Fork(newUUID string) CodingAgent {
	a.sessionID = newUUID
	a.forkRequested = true
	return a
}
func (a *KimiCodeAgent) SessionReporting(url string) CodingAgent {
	a.sessionReportingURL = url
	return a
}
func (a *KimiCodeAgent) ActivityTracking(on bool) CodingAgent {
	a.activityTracking = on
	return a
}

// DialogHooks does nothing: Kimi Code's Stop does not list background work, so none is typed beside.
func (a *KimiCodeAgent) DialogHooks(bool) CodingAgent { return a }
func (a *KimiCodeAgent) WorkLinks(enabled bool, projectSlugs []string, domain string) CodingAgent {
	a.setWorkLinks(enabled, projectSlugs, domain)
	return a
}
func (a *KimiCodeAgent) AgentConfig(dir string, enabledPlugins map[string]bool) CodingAgent {
	a.setAgentConfig(dir, enabledPlugins)
	return a
}
func (a *KimiCodeAgent) DisabledPlugins(plugins []string) CodingAgent {
	a.setDisabledPlugins(plugins)
	return a
}

func (a *KimiCodeAgent) validateKimiSession() error {
	if a.forkRequested {
		return errors.New("Kimi Code does not support fork")
	}
	return a.validateSessionConfig(isValidKimiSessionID)
}

// Start renders the interactive Kimi launch wrapped in a throwaway KIMI_CODE_HOME symlink farm.
// Deliberately does NOT exec kimi so the EXIT trap removes the temp dir.
func (a *KimiCodeAgent) Start() (LaunchSpec, error) {
	if err := a.validateKimiSession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	a.appendKimiHomePrelude(&script)
	if err := a.appendMcpConfig(&script); err != nil {
		return LaunchSpec{}, err
	}
	if err := a.appendSessionReportHook(&script); err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	cmd.WriteString("kimi")
	if a.skipPermissions {
		cmd.WriteString(" --yolo")
	}
	if a.resumeSessionID != "" {
		cmd.WriteString(" -S ")
		cmd.WriteString(a.resumeSessionID)
	}
	if strings.TrimSpace(a.model) != "" {
		cmd.WriteString(" -m ")
		cmd.WriteString(shellQuote(a.model))
	}
	if strings.TrimSpace(a.initialContext) != "" {
		cmd.WriteByte(' ')
		cmd.WriteString(shellQuote(a.initialContext))
	}
	script.WriteByte('\n')
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: true, Environment: a.withMcpHeaderEnv()}, nil
}

// Run renders a one-off `kimi -p <prompt>` launch wrapped in the symlink farm.
func (a *KimiCodeAgent) Run(prompt string) (LaunchSpec, error) {
	if err := a.validateKimiSession(); err != nil {
		return LaunchSpec{}, err
	}
	var script strings.Builder
	a.appendKimiHomePrelude(&script)
	if err := a.appendMcpConfig(&script); err != nil {
		return LaunchSpec{}, err
	}
	if err := a.appendSessionReportHook(&script); err != nil {
		return LaunchSpec{}, err
	}
	var cmd strings.Builder
	cmd.WriteString("kimi -p ")
	cmd.WriteString(shellQuote(prompt))
	if !a.plainTextOutput {
		cmd.WriteString(" --output-format stream-json")
	}
	if strings.TrimSpace(a.model) != "" {
		cmd.WriteString(" -m ")
		cmd.WriteString(shellQuote(a.model))
	}
	script.WriteByte('\n')
	script.WriteString(cmd.String())
	return LaunchSpec{Script: script.String(), Interactive: false, Environment: a.withMcpHeaderEnv()}, nil
}

// Chat renders `exec kimi acp` directly (MCP servers ride ACP session/new).
func (a *KimiCodeAgent) Chat() (LaunchSpec, error) {
	if err := a.validateKimiSession(); err != nil {
		return LaunchSpec{}, err
	}
	return LaunchSpec{Script: "exec kimi acp", Interactive: false, Environment: maps.Clone(a.environment)}, nil
}

func (a *KimiCodeAgent) appendKimiHomePrelude(script *strings.Builder) {
	farmEntries := "config.toml tui.toml credentials oauth device_id"
	if a.sessionReportingURL != "" {
		farmEntries = "tui.toml credentials oauth device_id"
	}
	script.WriteString("QITS_KIMI_HOME=\"$KIMI_CODE_HOME\"\n")
	script.WriteString("export KIMI_CODE_HOME=\"$(mktemp -d /tmp/qits-kimi-XXXXXX)\"\n")
	script.WriteString("trap 'rm -rf \"$KIMI_CODE_HOME\"' EXIT\n")
	script.WriteString("for e in " + farmEntries + "; do\n")
	script.WriteString("  [ -e \"$QITS_KIMI_HOME/$e\" ] && ln -s \"$QITS_KIMI_HOME/$e\" \"$KIMI_CODE_HOME/$e\"\n")
	script.WriteString("done\n")
	script.WriteString("mkdir -p \"$QITS_KIMI_HOME/sessions\"\n")
	script.WriteString("ln -s \"$QITS_KIMI_HOME/sessions\" \"$KIMI_CODE_HOME/sessions\"\n")
	script.WriteString("[ -e \"$QITS_KIMI_HOME/session_index.jsonl\" ] || : > \"$QITS_KIMI_HOME/session_index.jsonl\"\n")
	script.WriteString("ln -s \"$QITS_KIMI_HOME/session_index.jsonl\" \"$KIMI_CODE_HOME/session_index.jsonl\"\n")
}

func (a *KimiCodeAgent) appendMcpConfig(script *strings.Builder) error {
	if len(a.mcpServers) == 0 {
		a.mcpHeaderEnv = nil
		return nil
	}
	headerEnv := make(map[string]string)
	var headerOrder []string
	kimiServers := newOrderedObject()
	for _, entry := range a.mcpServers {
		kimiConfig := headersByMarker(entry.config, headerEnv, &headerOrder)
		enabled := StripServerPrefix(entry.key, a.allowedTools, false)
		if len(enabled) > 0 {
			kimiConfig.set("enabledTools", enabled)
		}
		kimiServers.set(entry.key, kimiConfig)
	}
	a.mcpHeaderEnv = headerEnv
	jsonStr := newOrderedObject().set("mcpServers", kimiServers).encode()

	script.WriteByte('\n')
	if len(headerEnv) > 0 {
		script.WriteString(kimiJSONStringFunction)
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
	script.WriteString("\n} > \"$KIMI_CODE_HOME/mcp.json\" )")
	if len(headerOrder) > 0 {
		script.WriteString("\nunset -f qits_mcp_json\nunset")
		for _, variable := range headerOrder {
			script.WriteByte(' ')
			script.WriteString(variable)
		}
	}
	return nil
}

func headersByMarker(config McpConfig, headerEnv map[string]string, order *[]string) *orderedObject {
	obj := config.toOrderedObject()
	if len(config.Headers) == 0 {
		return obj
	}
	marked := newOrderedObject()
	for _, name := range slices.Sorted(maps.Keys(config.Headers)) {
		variable := fmt.Sprintf("%s%d", MCPHeaderEnvPrefix, len(headerEnv))
		headerEnv[variable] = config.Headers[name]
		*order = append(*order, variable)
		marked.set(name, "\x01"+variable+"\x01")
	}
	return obj.set("headers", marked)
}

func (a *KimiCodeAgent) withMcpHeaderEnv() map[string]string {
	if len(a.mcpHeaderEnv) == 0 {
		return maps.Clone(a.environment)
	}
	merged := make(map[string]string, len(a.environment)+len(a.mcpHeaderEnv))
	maps.Copy(merged, a.environment)
	maps.Copy(merged, a.mcpHeaderEnv)
	return merged
}

func (a *KimiCodeAgent) appendSessionReportHook(script *strings.Builder) error {
	if a.sessionReportingURL == "" {
		return nil
	}
	if strings.Contains(a.sessionReportingURL, "'") {
		return fmt.Errorf("session-reporting URL must not contain quotes: %s", a.sessionReportingURL)
	}
	post := `curl -fsS -m 5 -X POST -H "Content-Type: application/json" --data-binary @- ` + a.sessionReportingURL
	script.WriteString("\n{ [ ! -e \"$QITS_KIMI_HOME/config.toml\" ] || cat \"$QITS_KIMI_HOME/config.toml\"; } > \"$KIMI_CODE_HOME/config.toml\"\n")
	script.WriteString("cat >> \"$KIMI_CODE_HOME/config.toml\" <<'EOF'\n")
	appendKimiHookBlock(script, "SessionStart", post)
	if a.activityTracking {
		for _, event := range kimiActivityEvents {
			appendKimiHookBlock(script, event, post)
		}
	}
	script.WriteString("EOF")
	return nil
}

func appendKimiHookBlock(script *strings.Builder, event, command string) {
	script.WriteString("\n[[hooks]]\n")
	script.WriteString(`event = "` + event + "\"\n")
	script.WriteString("command = '" + command + "'\n")
}

// StripServerPrefix strips mcp__<server>__ from tools matching serverKey.
// When keepUnprefixed is true, entries without the prefix are preserved as-is.
func StripServerPrefix(serverKey string, tools []string, keepUnprefixed bool) []string {
	prefix := "mcp__" + serverKey + "__"
	var out []string
	for _, tool := range tools {
		if strings.HasPrefix(tool, prefix) {
			out = append(out, tool[len(prefix):])
		} else if keepUnprefixed {
			out = append(out, tool)
		}
	}
	return out
}

// Capabilities probes `kimi provider list --json` and `kimi --version`.
func (a *KimiCodeAgent) Capabilities(processes ProcessRunner, cwd string, env map[string]string) HarnessCapabilities {
	providers, err := processes.Exec([]string{"kimi", "provider", "list", "--json"}, cwd, env, ProbeTimeout)
	if err != nil {
		return ShippedHarnessCapabilities(apigen.AgentTypeKimi, "kimi provider list --json failed: "+err.Error())
	}
	if providers.TimedOut || providers.ExitCode != 0 {
		why := fmt.Sprintf("kimi provider list --json exited %d", providers.ExitCode)
		if providers.TimedOut {
			why = fmt.Sprintf("kimi provider list --json did not answer within %ds", int(ProbeTimeout.Seconds()))
		}
		return ShippedHarnessCapabilities(apigen.AgentTypeKimi, why)
	}
	models, ok := ParseKimiModelAliases(providers.Stdout)
	ver, verErr := processes.Exec([]string{"kimi", "--version"}, cwd, env, ProbeTimeout)
	version := ""
	if verErr == nil {
		version = ParseClaudeVersion(ver)
	}
	probeDetail := ""
	if !ok {
		probeDetail = "kimi provider list --json did not answer the providers/models shape"
	}
	if models == nil {
		models = []string{}
	}
	return HarnessCapabilities{
		Harness:          apigen.AgentTypeKimi,
		HarnessVersion:   version,
		Models:           models,
		ModelsEnumerated: ok,
		EffortSupported:  false,
		EffortLevels:     []string{},
		Authenticated:    false,
		AuthDetail:       "",
		ProbeFailed:      !ok,
		ProbeDetail:      probeDetail,
	}
}

// ParseKimiModelAliases extracts the ordered keys of `models` from `kimi provider list --json`.
// Returns (nil, false) if the JSON does not have the expected object shape.
func ParseKimiModelAliases(raw string) ([]string, bool) {
	root, err := decodeJSONObjectOrdered(raw)
	if err != nil {
		return nil, false
	}
	modelsVal, has := root.get("models")
	if !has {
		return nil, false
	}
	modelsObj, ok := modelsVal.(*orderedObject)
	if !ok {
		return nil, false
	}
	return modelsObj.keys(), true
}

// TranscriptPath returns sessions/<workDirKey>/<sessionId>/agents/main/wire.jsonl.
func (a *KimiCodeAgent) TranscriptPath(cwd, sessionID string) string {
	return filepath.Join("sessions", kimiWorkDirKey(cwd), sessionID, "agents", "main", "wire.jsonl")
}

// SubagentsDir returns sessions/<workDirKey>/<sessionId>/agents.
func (a *KimiCodeAgent) SubagentsDir(cwd, sessionID string) string {
	return filepath.Join("sessions", kimiWorkDirKey(cwd), sessionID, "agents")
}

func kimiWorkDirKey(cwd string) string {
	base := filepath.Base(cwd)
	if base == "." || base == string(filepath.Separator) {
		base = ""
	}
	sum := sha256.Sum256([]byte(cwd))
	return "wd_" + base + "_" + hex.EncodeToString(sum[:])[:12]
}

var _ = json.Marshal
