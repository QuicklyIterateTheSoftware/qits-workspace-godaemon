package codingagents

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

const (
	// ProbeTimeout bounds capability probes run at container boot.
	ProbeTimeout = 20 * time.Second

	// ContainerCwd is the checkout directory every agent runs in.
	ContainerCwd = "/workspace"

	// uuidPatternStr matches canonical UUID strings only.
	uuidPatternStr = `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`

	// kimiSessionPatternStr matches Kimi session_<slug> ids.
	kimiSessionPatternStr = `^session_[A-Za-z0-9_-]{1,128}$`
)

var (
	uuidRegex        = regexp.MustCompile(uuidPatternStr)
	kimiSessionRegex = regexp.MustCompile(kimiSessionPatternStr)
)

// CodingAgent is a pluggable coding-agent harness configured fluently and
// rendered into a LaunchSpec without spawning a process.
type CodingAgent interface {
	McpServer(key string, config McpConfig) CodingAgent
	AllowedTools(tools []string) CodingAgent
	InitialContext(context string) CodingAgent
	AppendSystemPrompt(text string) CodingAgent
	Model(model string) CodingAgent
	Effort(effort string) CodingAgent
	Autocompact(size string) CodingAgent
	RemoteControl(name string) CodingAgent
	RenderNotes() []string
	Environment(key, value string) CodingAgent
	SkipPermissions() CodingAgent
	FlatOutput() CodingAgent
	PlainTextOutput() CodingAgent
	SessionID(uuid string) CodingAgent
	Resume(sessionID string) CodingAgent
	Fork(newUUID string) CodingAgent
	SessionReporting(url string) CodingAgent
	ActivityTracking(on bool) CodingAgent
	// DialogHooks reports each dialog that a tool call may open, before it opens.
	DialogHooks(on bool) CodingAgent
	WorkLinks(enabled bool, projectSlugs []string, domain string) CodingAgent
	AgentConfig(dir string, enabledPlugins map[string]bool) CodingAgent
	DisabledPlugins(plugins []string) CodingAgent

	TranscriptPath(cwd, sessionID string) string
	SubagentsDir(cwd, sessionID string) string
	Capabilities(processes ProcessRunner, cwd string, env map[string]string) HarnessCapabilities

	Start() (LaunchSpec, error)
	Run(prompt string) (LaunchSpec, error)
	Chat() (LaunchSpec, error)
}

// CodingAgentFactory selects a fresh unconfigured CodingAgent for an AgentType.
func NewCodingAgent(agentType apigen.AgentType) (CodingAgent, error) {
	switch agentType {
	case apigen.AgentTypeClaude:
		return NewClaudeCodeAgent(), nil
	case apigen.AgentTypeKimi:
		return NewKimiCodeAgent(), nil
	case apigen.AgentTypeAgy:
		return NewAgyCodeAgent(), nil
	default:
		return nil, fmt.Errorf("unknown agent type: %s", agentType)
	}
}

// mcpServerEntry preserves insertion order for attached MCP servers.
type mcpServerEntry struct {
	key    string
	config McpConfig
}

// baseCodingAgent holds the harness-agnostic configuration shared by
// ClaudeCodeAgent and KimiCodeAgent.
type baseCodingAgent struct {
	mcpServers           []mcpServerEntry
	allowedTools         []string
	environment          map[string]string
	initialContext       string
	systemPromptAppendix string
	model                string
	effort               string
	autocompact          string
	remoteControlName    string
	skipPermissions      bool
	renderNotes          []string
	flatOutput           bool
	plainTextOutput      bool
	sessionID            string
	resumeSessionID      string
	forkRequested        bool
	sessionReportingURL  string
	activityTracking     bool
	dialogHooks          bool
	workLinks            bool
	workLinkProjects     []string
	platformDomain       string
	agentConfigDir       string
	agentEnabledPlugins  map[string]bool
	disabledPlugins      []string
}

func newBaseCodingAgent() baseCodingAgent {
	return baseCodingAgent{
		environment:         make(map[string]string),
		agentEnabledPlugins: make(map[string]bool),
	}
}

func (b *baseCodingAgent) setMcpServer(key string, config McpConfig) {
	for i := range b.mcpServers {
		if b.mcpServers[i].key == key {
			b.mcpServers[i].config = config
			return
		}
	}
	b.mcpServers = append(b.mcpServers, mcpServerEntry{key: key, config: config})
}

func (b *baseCodingAgent) addAllowedTools(tools []string) {
	b.allowedTools = append(b.allowedTools, tools...)
}

func (b *baseCodingAgent) setWorkLinks(enabled bool, projectSlugs []string, domain string) {
	b.workLinks = enabled
	seen := make(map[string]struct{}, len(projectSlugs))
	var slugs []string
	for _, slug := range projectSlugs {
		trimmed := strings.TrimSpace(slug)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		slugs = append(slugs, trimmed)
	}
	b.workLinkProjects = slugs
	b.platformDomain = strings.TrimSpace(domain)
}

func (b *baseCodingAgent) setAgentConfig(dir string, enabledPlugins map[string]bool) {
	b.agentConfigDir = dir
	if enabledPlugins == nil {
		b.agentEnabledPlugins = make(map[string]bool)
	} else {
		b.agentEnabledPlugins = maps.Clone(enabledPlugins)
	}
}

func (b *baseCodingAgent) setDisabledPlugins(plugins []string) {
	if len(plugins) == 0 {
		b.disabledPlugins = nil
		return
	}
	b.disabledPlugins = slices.Clone(plugins)
}

func (b *baseCodingAgent) note(text string) {
	b.renderNotes = append(b.renderNotes, text)
}

func (b *baseCodingAgent) validateSessionConfig(validID func(string) bool) error {
	if b.sessionID != "" && !validID(b.sessionID) {
		return fmt.Errorf("invalid session id: %s", b.sessionID)
	}
	if b.resumeSessionID != "" && !validID(b.resumeSessionID) {
		return fmt.Errorf("invalid resume session id: %s", b.resumeSessionID)
	}
	if b.forkRequested && b.resumeSessionID == "" {
		return errors.New("fork requires resume: no session to branch from")
	}
	if b.sessionID != "" && b.resumeSessionID != "" && !b.forkRequested {
		return errors.New("sessionId and resume are mutually exclusive unless forking: a pinned id is create-only")
	}
	return nil
}

func isValidUUID(value string) bool {
	return uuidRegex.MatchString(value)
}

func isValidKimiSessionID(value string) bool {
	return kimiSessionRegex.MatchString(value)
}
