package codingagents

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// --- Core enums ---

// AllAgentTypes returns the supported harnesses in declaration order.
func AllAgentTypes() []apigen.AgentType {
	return []apigen.AgentType{apigen.AgentTypeClaude, apigen.AgentTypeAgy}
}

// ParseAgentType parses a harness name case-insensitively and trimmed.
func ParseAgentType(raw string) (apigen.AgentType, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case apigen.AgentTypeClaude.String():
		return apigen.AgentTypeClaude, true
	case apigen.AgentTypeAgy.String():
		return apigen.AgentTypeAgy, true
	default:
		return apigen.AgentType{}, false
	}
}

// IsRetiredHarness reports whether raw names Kimi, which this daemon ran until qits-5828. A surface, an
// agent.json and a command from before can still name it, and must not stop anything.
func IsRetiredHarness(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), "KIMI")
}

// UsesHomeMount reports whether the harness reads its credentials and config
// from $HOME set to the shared credential volume (claudeMount).
func UsesHomeMount(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude || t == apigen.AgentTypeAgy
}

// SupportsEffort reports whether the harness accepts a reasoning effort level.
func SupportsEffort(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude || t == apigen.AgentTypeAgy
}

// SupportsFork reports whether the harness supports branching an existing session.
func SupportsFork(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude
}

// PinsSessionID reports whether a fresh session can be given a pre-generated
// session id on the command line before launch.
func PinsSessionID(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude
}

// SupportsPlugins reports whether the harness has plugins, which a surface may switch off.
func SupportsPlugins(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude || t == apigen.AgentTypeAgy
}

// SupportsLocalMcp reports whether the harness can attach in-container stdio MCP servers.
func SupportsLocalMcp(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude || t == apigen.AgentTypeAgy
}

// SupportsRemoteControl reports whether the harness supports Remote Control.
func SupportsRemoteControl(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude || t == apigen.AgentTypeAgy
}

// SupportsRemoteControlNaming reports whether the harness accepts a session name
// for its Remote Control bridge.
func SupportsRemoteControlNaming(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude
}

// SupportsRenameSlash reports whether an interactive terminal understands /rename.
func SupportsRenameSlash(t apigen.AgentType) bool {
	return t == apigen.AgentTypeClaude || t == apigen.AgentTypeAgy
}

// NamedOnlyByRename reports whether a launch cannot carry the session's name, so that it has to be
// typed as a /rename once the harness is at its prompt.
func NamedOnlyByRename(t apigen.AgentType) bool {
	return SupportsRenameSlash(t) && !SupportsRemoteControlNaming(t)
}

// KnownAgentSurfaces lists all known surfaces in editor order.
var KnownAgentSurfaces = []apigen.AgentSurface{
	apigen.AgentSurfaceProjectWork,
	apigen.AgentSurfaceEpicChat,
	apigen.AgentSurfaceEpicAgent,
	apigen.AgentSurfaceWorkspaceChat,
	apigen.AgentSurfaceWorkspaceAgent,
	apigen.AgentSurfaceEpicAutonomous,
	apigen.AgentSurfaceTicketDispatch,
	apigen.AgentSurfaceProjectDelivery,
	apigen.AgentSurfaceProjectRefiner,
	apigen.AgentSurfaceProjectUiBuilder,
	apigen.AgentSurfaceProjectAgent,
}

// ParseAgentSurface parses a surface key case-insensitively against KnownAgentSurfaces.
func ParseAgentSurface(raw string) (apigen.AgentSurface, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return apigen.AgentSurface{}, false
	}
	for _, known := range KnownAgentSurfaces {
		if known.String() == trimmed {
			return known, true
		}
	}
	return apigen.AgentSurface{}, false
}

// AgentSurfaceOf parses raw or returns ErrInvalidCommandRequest.
func AgentSurfaceOf(raw string) (apigen.AgentSurface, error) {
	s, ok := ParseAgentSurface(raw)
	if !ok {
		return apigen.AgentSurface{}, commands.NewInvalidCommandRequestError("Unknown agent surface: " + raw)
	}
	return s, nil
}

// ParseAgentPermissionMode parses a permission mode case-insensitively.
func ParseAgentPermissionMode(raw string) (apigen.AgentLaunchRecordPermissionMode, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case apigen.AgentLaunchRecordPermissionModeSkipPermissions.String():
		return apigen.AgentLaunchRecordPermissionModeSkipPermissions, true
	case apigen.AgentLaunchRecordPermissionModePrompt.String():
		return apigen.AgentLaunchRecordPermissionModePrompt, true
	default:
		return apigen.AgentLaunchRecordPermissionMode{}, false
	}
}

// AgentMcpScope is the legacy MCP scope wire enum (retained for API compatibility).
type AgentMcpScope string

const (
	AgentMcpScopeActions    AgentMcpScope = "ACTIONS"
	AgentMcpScopeRepository AgentMcpScope = "REPOSITORY"
	AgentMcpScopeProject    AgentMcpScope = "PROJECT"
)

func (s AgentMcpScope) String() string { return string(s) }

// --- MCP types ---

// AgentMcpAttachment describes one platform MCP server attached by a surface config.
type AgentMcpAttachment struct {
	Server           string   `json:"server"`
	NarrowProject    bool     `json:"narrowProject"`
	NarrowRepository bool     `json:"narrowRepository"`
	NarrowWorkspace  bool     `json:"narrowWorkspace"`
	ReadOnly         bool     `json:"readOnly"`
	AllowedTools     []string `json:"allowedTools,omitempty"`
}

// AgentExternalMcpServer is one fully-rendered external catalog MCP server.
type AgentExternalMcpServer struct {
	Key          string   `json:"key"`
	URL          string   `json:"url"`
	HeaderName   string   `json:"headerName,omitempty"`
	HeaderValue  string   `json:"headerValue,omitempty"`
	AllowedTools []string `json:"allowedTools,omitempty"`
}

// HasCredential reports whether both HeaderName and HeaderValue are non-blank.
func (s AgentExternalMcpServer) HasCredential() bool {
	return strings.TrimSpace(s.HeaderName) != "" && strings.TrimSpace(s.HeaderValue) != ""
}

// String redacts HeaderValue so credentials never leak into logs or error strings.
func (s AgentExternalMcpServer) String() string {
	val := ""
	if s.HeaderValue != "" {
		val = "<redacted>"
	}
	return fmt.Sprintf("AgentExternalMcpServer[key=%s, url=%s, headerName=%s, headerValue=%s, allowedTools=%v]",
		s.Key, s.URL, s.HeaderName, val, s.AllowedTools)
}

var (
	localMcpKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	localMcpCmdPattern = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)
)

// LocalMcp is an in-container stdio MCP server (plain program name, no args).
type LocalMcp struct {
	Key          string
	Command      string
	AllowedTools []string
}

// NewLocalMcp validates and constructs a LocalMcp.
func NewLocalMcp(key, command string, allowedTools []string) (LocalMcp, error) {
	if !localMcpKeyPattern.MatchString(key) {
		return LocalMcp{}, fmt.Errorf("key must match [a-z][a-z0-9-]*: %s", key)
	}
	if !localMcpCmdPattern.MatchString(command) {
		return LocalMcp{}, fmt.Errorf("command must be a plain program name or path: %s", command)
	}
	return LocalMcp{
		Key:          key,
		Command:      command,
		AllowedTools: slices.Clone(allowedTools),
	}, nil
}

// ScopedMcp is one platform MCP server offered by the host daemon.
type ScopedMcp struct {
	Key          string
	URL          string
	AllowedTools []string
	Headers      map[string]string
}

// AgentMcpServers provides the MCP servers a host daemon offers its agents.
type AgentMcpServers interface {
	ServersFor(scope AgentMcpScope) []ScopedMcp
	ServerFor(key string, scope AgentMcpScope) (ScopedMcp, bool)
	LocalServers() []LocalMcp
	PlatformHeaders() map[string]string
}

// McpConfig represents a harness-agnostic MCP server config object with
// deterministic key order matching Java's McpServers JSON builders.
type McpConfig struct {
	Type    string
	URL     string
	Headers map[string]string // sorted when rendered
	Command string
}

// HTTPMcp builds an HTTP MCP config without headers.
func HTTPMcp(url string) McpConfig {
	return McpConfig{Type: "http", URL: url}
}

// HTTPMcpWithHeaders builds an HTTP MCP config with request headers (keys sorted on render).
func HTTPMcpWithHeaders(url string, headers map[string]string) McpConfig {
	var hdrs map[string]string
	if len(headers) > 0 {
		hdrs = maps.Clone(headers)
	}
	return McpConfig{Type: "http", URL: url, Headers: hdrs}
}

// StdioMcp builds a stdio MCP config for an in-container command.
func StdioMcp(command string) McpConfig {
	return McpConfig{Type: "stdio", Command: command}
}

func (c McpConfig) toOrderedObject() *orderedObject {
	obj := newOrderedObject().set("type", c.Type)
	if c.Type == "stdio" {
		obj.set("command", c.Command)
		return obj
	}
	obj.set("url", c.URL)
	if len(c.Headers) > 0 {
		obj.set("headers", sortedStringMapObject(c.Headers))
	}
	return obj
}

// --- Surface & configuration document ---

// AgentConfigCurrentVersion is the newest configuration document shape supported.
const AgentConfigCurrentVersion = 2

// ReservedServerKeys cannot be taken by an external catalog MCP server.
var ReservedServerKeys = []string{"repository", "actions", "observability", "qits"}

// RetiredServerKeys are per-service platform servers retired by qits-1174.
var RetiredServerKeys = []string{"repository", "actions", "observability"}

// AgentSurfaceConfiguration is what one session surface runs as.
// Note: McpServers == nil means "attach whatever the host provides" (distinguished
// from an explicit empty slice []AgentMcpAttachment{}, which attaches nothing).
type AgentSurfaceConfiguration struct {
	Surface            string
	Harness            apigen.AgentType
	Model              string
	Effort             string
	RemoteControl      bool
	PermissionMode     apigen.AgentLaunchRecordPermissionMode
	ActivityTracking   bool
	SystemPrompt       string
	InitialPrompt      string
	McpServers         []AgentMcpAttachment
	ExternalMcpServers []AgentExternalMcpServer
	Shipped            bool
	DisabledPlugins    []string
}

// ExternalMcpServerKeys returns only the keys of attached external catalog servers.
func (c AgentSurfaceConfiguration) ExternalMcpServerKeys() []string {
	keys := make([]string, len(c.ExternalMcpServers))
	for i, s := range c.ExternalMcpServers {
		keys[i] = s.Key
	}
	return keys
}

// SystemPromptAppendix returns SystemPrompt, or "" when empty.
func (c AgentSurfaceConfiguration) SystemPromptAppendix() string {
	return c.SystemPrompt
}

// AttachesConfiguredServers reports whether McpServers was explicitly specified
// (non-nil, including an explicit empty slice).
func (c AgentSurfaceConfiguration) AttachesConfiguredServers() bool {
	return c.McpServers != nil
}

// AgentConfigurationDocument is the resolved configuration snapshot mounted into a container.
type AgentConfigurationDocument struct {
	Version     int
	GeneratedAt string
	Surfaces    map[string]AgentSurfaceConfiguration
	// RetiredHarness are the surfaces that name a harness of IsRetiredHarness, in the document's order. They
	// run as CLAUDE, without the model and the effort that were meant for the other one.
	RetiredHarness []string
}

// ReadAgentConfigurationDocument reads and parses the document at path.
// Returns (nil, nil) when path is blank or the file does not exist.
// Returns *InvalidAgentConfigurationError when the file exists and cannot be trusted.
func ReadAgentConfigurationDocument(path string) (*AgentConfigurationDocument, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, nil
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, NewInvalidAgentConfigurationError(
			fmt.Sprintf("Agent configuration at %s could not be read", trimmed), err)
	}
	if info.IsDir() {
		return nil, NewInvalidAgentConfigurationError(
			fmt.Sprintf("Agent configuration at %s is a directory, not a document", trimmed), nil)
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		return nil, NewInvalidAgentConfigurationError(
			fmt.Sprintf("Agent configuration at %s could not be read", trimmed), err)
	}
	return ParseAgentConfigurationDocument(string(raw), trimmed)
}

// ParseAgentConfigurationDocument parses and validates a version 1 or 2 document.
func ParseAgentConfigurationDocument(raw, origin string) (*AgentConfigurationDocument, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &root); err != nil || root == nil {
		return nil, invalidConfig(origin, "", "is not a JSON object")
	}
	verRaw, hasVer := root["version"]
	if !hasVer {
		return nil, invalidConfig(origin, "version", "must be a number")
	}
	var version int
	if err := json.Unmarshal(verRaw, &version); err != nil || version < 0 {
		return nil, invalidConfig(origin, "version", "must be a number")
	}
	if version > AgentConfigCurrentVersion {
		return nil, invalidConfig(origin, "version", fmt.Sprintf(
			"is %d, newer than this library understands (%d). Release the daemon that carries a newer qits-coding-agents",
			version, AgentConfigCurrentVersion))
	}
	surfRaw, hasSurf := root["surfaces"]
	if !hasSurf {
		return nil, invalidConfig(origin, "surfaces", "must be an array")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(surfRaw, &entries); err != nil || entries == nil {
		return nil, invalidConfig(origin, "surfaces", "must be an array")
	}

	surfaces := make(map[string]AgentSurfaceConfiguration, len(entries))
	var retired []string
	for i, entryRaw := range entries {
		at := fmt.Sprintf("surfaces[%d]", i)
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(entryRaw, &entry); err != nil || entry == nil {
			return nil, invalidConfig(origin, at, "must be an object")
		}
		configObj := entry
		if nestedRaw, ok := entry["configuration"]; ok {
			var nested map[string]json.RawMessage
			if err := json.Unmarshal(nestedRaw, &nested); err == nil && nested != nil {
				configObj = nested
			}
		}
		external, err := parseExternalServers(entry, origin, at)
		if err != nil {
			return nil, err
		}
		surface, err := parseSurface(configObj, external, origin, at)
		if err != nil {
			return nil, err
		}
		if _, dup := surfaces[surface.Surface]; dup {
			return nil, invalidConfig(origin, at+".surface", "is configured twice: "+surface.Surface)
		}
		if IsRetiredHarness(jsonString(configObj, "harness")) {
			surface.Harness, surface.Model, surface.Effort = apigen.AgentTypeClaude, "", ""
			retired = append(retired, surface.Surface)
		}
		surfaces[surface.Surface] = surface
	}

	var generatedAt string
	if genRaw, ok := root["generatedAt"]; ok {
		_ = json.Unmarshal(genRaw, &generatedAt)
	}
	return &AgentConfigurationDocument{
		Version:        version,
		GeneratedAt:    generatedAt,
		Surfaces:       surfaces,
		RetiredHarness: retired,
	}, nil
}

func parseSurface(
	entry map[string]json.RawMessage,
	external []AgentExternalMcpServer,
	origin, at string,
) (AgentSurfaceConfiguration, error) {
	key := strings.TrimSpace(jsonString(entry, "surface"))
	if key == "" {
		return AgentSurfaceConfiguration{}, invalidConfig(origin, at+".surface", "must name a surface")
	}
	harnessRaw := jsonString(entry, "harness")
	harness, ok := ParseAgentType(harnessRaw)
	if !ok && !IsRetiredHarness(harnessRaw) {
		return AgentSurfaceConfiguration{}, invalidConfig(origin, at+".harness", "is not a known harness: "+harnessRaw)
	}
	permRaw := jsonString(entry, "permissionMode")
	perm, ok := ParseAgentPermissionMode(permRaw)
	if !ok {
		return AgentSurfaceConfiguration{}, invalidConfig(origin, at+".permissionMode", "is not a known permission mode: "+permRaw)
	}
	attachments, err := parseAttachments(entry, origin, at)
	if err != nil {
		return AgentSurfaceConfiguration{}, err
	}
	disabled, err := parseDisabledPlugins(entry, origin, at)
	if err != nil {
		return AgentSurfaceConfiguration{}, err
	}
	activityTracking := true
	if raw, has := entry["activityTracking"]; has && !isJSONNull(raw) {
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			activityTracking = b
		}
	}
	return AgentSurfaceConfiguration{
		Surface:            key,
		Harness:            harness,
		Model:              jsonString(entry, "model"),
		Effort:             jsonString(entry, "effort"),
		RemoteControl:      jsonBool(entry, "remoteControl", false),
		PermissionMode:     perm,
		ActivityTracking:   activityTracking,
		SystemPrompt:       jsonString(entry, "systemPrompt"),
		InitialPrompt:      jsonString(entry, "initialPrompt"),
		McpServers:         attachments,
		ExternalMcpServers: external,
		Shipped:            false,
		DisabledPlugins:    disabled,
	}, nil
}

func parseExternalServers(entry map[string]json.RawMessage, origin, at string) ([]AgentExternalMcpServer, error) {
	raw, has := entry["externalMcpServers"]
	if !has || isJSONNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, invalidConfig(origin, at+".externalMcpServers", "must be an array")
	}
	out := make([]AgentExternalMcpServer, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, itemRaw := range items {
		where := fmt.Sprintf("%s.externalMcpServers[%d]", at, i)
		var server map[string]json.RawMessage
		if err := json.Unmarshal(itemRaw, &server); err != nil || server == nil {
			return nil, invalidConfig(origin, where, "must be an object")
		}
		key := strings.TrimSpace(jsonString(server, "key"))
		if key == "" {
			return nil, invalidConfig(origin, where+".key", "must name a server")
		}
		if slices.Contains(ReservedServerKeys, strings.ToLower(key)) {
			return nil, invalidConfig(origin, where+".key",
				"is '"+key+"', which is one of this platform's own servers ("+
					strings.Join(ReservedServerKeys, ", ")+"). An external entry under that name would displace it silently")
		}
		if _, dup := seen[key]; dup {
			return nil, invalidConfig(origin, where+".key", "attaches '"+key+"' a second time")
		}
		seen[key] = struct{}{}
		url := strings.TrimSpace(jsonString(server, "url"))
		if url == "" {
			return nil, invalidConfig(origin, where+".url", "must be an http(s) url")
		}
		headerName := strings.TrimSpace(jsonString(server, "headerName"))
		headerValue := jsonString(server, "headerValue")
		if (headerName == "") != (headerValue == "") {
			return nil, invalidConfig(origin, where,
				"sets a header name without a value or a value without a name; a server presents both or neither")
		}
		tools, err := parseAllowedTools(server, origin, where)
		if err != nil {
			return nil, err
		}
		out = append(out, AgentExternalMcpServer{
			Key:          key,
			URL:          url,
			HeaderName:   headerName,
			HeaderValue:  headerValue,
			AllowedTools: tools,
		})
	}
	return out, nil
}

func parseAttachments(entry map[string]json.RawMessage, origin, at string) ([]AgentMcpAttachment, error) {
	raw, has := entry["mcpServers"]
	if !has || isJSONNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, invalidConfig(origin, at+".mcpServers", "must be an array")
	}
	out := make([]AgentMcpAttachment, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for i, itemRaw := range items {
		where := fmt.Sprintf("%s.mcpServers[%d]", at, i)
		var server map[string]json.RawMessage
		if err := json.Unmarshal(itemRaw, &server); err != nil || server == nil {
			return nil, invalidConfig(origin, where, "must be an object")
		}
		key := strings.TrimSpace(jsonString(server, "server"))
		if key == "" {
			return nil, invalidConfig(origin, where+".server", "must name a server")
		}
		if _, dup := seen[key]; dup {
			return nil, invalidConfig(origin, where+".server", "attaches '"+key+"' a second time")
		}
		seen[key] = struct{}{}
		tools, err := parseAllowedTools(server, origin, where)
		if err != nil {
			return nil, err
		}
		out = append(out, AgentMcpAttachment{
			Server:           key,
			NarrowProject:    jsonBool(server, "narrowProject", false),
			NarrowRepository: jsonBool(server, "narrowRepository", false),
			NarrowWorkspace:  jsonBool(server, "narrowWorkspace", false),
			ReadOnly:         jsonBool(server, "readOnly", false),
			AllowedTools:     tools,
		})
	}
	return out, nil
}

func parseAllowedTools(server map[string]json.RawMessage, origin, where string) ([]string, error) {
	raw, has := server["allowedTools"]
	if !has || isJSONNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, invalidConfig(origin, where+".allowedTools", "must be an array")
	}
	out := make([]string, 0, len(items))
	for _, itemRaw := range items {
		var s string
		if err := json.Unmarshal(itemRaw, &s); err != nil || strings.TrimSpace(s) == "" {
			return nil, invalidConfig(origin, where+".allowedTools", "must hold tool ids")
		}
		out = append(out, s)
	}
	return out, nil
}

func parseDisabledPlugins(entry map[string]json.RawMessage, origin, at string) ([]string, error) {
	raw, has := entry["disabledPlugins"]
	if !has || isJSONNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, invalidConfig(origin, at+".disabledPlugins", "must be an array")
	}
	out := make([]string, 0, len(items))
	for _, itemRaw := range items {
		var s string
		if err := json.Unmarshal(itemRaw, &s); err != nil || strings.TrimSpace(s) == "" {
			return nil, invalidConfig(origin, at+".disabledPlugins", "must hold non-blank plugin ids")
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func jsonString(obj map[string]json.RawMessage, key string) string {
	raw, ok := obj[key]
	if !ok || isJSONNull(raw) {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return ""
}

func jsonBool(obj map[string]json.RawMessage, key string, def bool) bool {
	raw, ok := obj[key]
	if !ok || isJSONNull(raw) {
		return def
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b
	}
	return def
}

// AgentSurfaceConfigurations resolves what a surface runs as from the mounted
// document, falling back to shipped constants.
type AgentSurfaceConfigurations struct {
	document *AgentConfigurationDocument
}

var shippedSurfaceConfigs = &AgentSurfaceConfigurations{}

// ShippedSurfaceConfigurations returns the fallback configurations when no document is mounted.
func ShippedSurfaceConfigurations() *AgentSurfaceConfigurations {
	return shippedSurfaceConfigs
}

// NewAgentSurfaceConfigurations wraps an already-parsed document (nil means shipped).
func NewAgentSurfaceConfigurations(doc *AgentConfigurationDocument) *AgentSurfaceConfigurations {
	if doc == nil {
		return shippedSurfaceConfigs
	}
	return &AgentSurfaceConfigurations{document: doc}
}

// ReadAgentSurfaceConfigurations reads the mounted document at path at boot.
func ReadAgentSurfaceConfigurations(path string) (*AgentSurfaceConfigurations, error) {
	doc, err := ReadAgentConfigurationDocument(path)
	if err != nil {
		return nil, err
	}
	return NewAgentSurfaceConfigurations(doc), nil
}

// Document returns the mounted document, or nil when absent.
func (c *AgentSurfaceConfigurations) Document() *AgentConfigurationDocument {
	if c == nil {
		return nil
	}
	return c.document
}

// DocumentPresent reports whether a document was mounted.
func (c *AgentSurfaceConfigurations) DocumentPresent() bool {
	return c != nil && c.document != nil
}

// Resolve returns surface's configuration, falling back to shipped defaults.
func (c *AgentSurfaceConfigurations) Resolve(
	surface apigen.AgentSurface,
	defaultHarness apigen.AgentType,
	activityTracking bool,
) AgentSurfaceConfiguration {
	if c != nil && c.document != nil {
		if cfg, ok := c.document.Surfaces[surface.String()]; ok {
			return cfg
		}
		if alias, ok := surfaceAlias(surface); ok {
			if cfg, ok := c.document.Surfaces[alias.String()]; ok {
				return cfg
			}
		}
	}
	return ShippedForSurface(surface, defaultHarness, activityTracking)
}

// surfaceAlias cross-falls back between project.refiner and legacy project.ui-builder
// when only one key is present in the mounted configuration document (qits-6153).
func surfaceAlias(surface apigen.AgentSurface) (apigen.AgentSurface, bool) {
	switch surface {
	case apigen.AgentSurfaceProjectRefiner:
		return apigen.AgentSurfaceProjectUiBuilder, true
	case apigen.AgentSurfaceProjectUiBuilder:
		return apigen.AgentSurfaceProjectRefiner, true
	default:
		return apigen.AgentSurface{}, false
	}
}

// ShippedSystemPrompt returns the shipped system prompt appendix for surface.
func ShippedSystemPrompt(surface apigen.AgentSurface) string {
	if surface == apigen.AgentSurfaceEpicAutonomous || surface == apigen.AgentSurfaceTicketDispatch {
		return ComposedRunPrompt
	}
	return ""
}

func shippedRemoteControl(surface apigen.AgentSurface) bool {
	return surface != apigen.AgentSurfaceEpicAgent && surface != apigen.AgentSurfaceWorkspaceAgent
}

// ShippedForSurface returns the shipped fallback configuration for surface.
func ShippedForSurface(surface apigen.AgentSurface, defaultHarness apigen.AgentType, activityTracking bool) AgentSurfaceConfiguration {
	if defaultHarness.IsZero() {
		defaultHarness = apigen.AgentTypeClaude
	}
	return AgentSurfaceConfiguration{
		Surface:          surface.String(),
		Harness:          defaultHarness,
		RemoteControl:    shippedRemoteControl(surface),
		PermissionMode:   apigen.AgentLaunchRecordPermissionModeSkipPermissions,
		ActivityTracking: activityTracking,
		SystemPrompt:     ShippedSystemPrompt(surface),
		Shipped:          true,
	}
}

// --- Launch request, spec, record ---

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// LaunchSpec is a rendered agent launch command, interactivity flag, and env overlay.
type LaunchSpec struct {
	Script      string
	Interactive bool
	Environment map[string]string
}

// NewLaunchSpec creates a LaunchSpec with a defensive copy of env.
func NewLaunchSpec(script string, interactive bool, env map[string]string) LaunchSpec {
	var cp map[string]string
	if len(env) > 0 {
		cp = maps.Clone(env)
	}
	return LaunchSpec{
		Script:      script,
		Interactive: interactive,
		Environment: cp,
	}
}

// AttachedServer records one platform or local server in an AgentLaunchRecord.
type AttachedServer struct {
	Server   string `json:"server"`
	ReadOnly bool   `json:"readOnly"`
}

// AgentLaunchRecord records what a session was actually launched with (never credentials).
type AgentLaunchRecord struct {
	Surface            string                                 `json:"surface"`
	Harness            apigen.AgentType                       `json:"harness"`
	Model              string                                 `json:"model"`
	Effort             string                                 `json:"effort"`
	PermissionMode     apigen.AgentLaunchRecordPermissionMode `json:"permissionMode"`
	RemoteControl      bool                                   `json:"remoteControl"`
	RemoteControlName  string                                 `json:"remoteControlName"`
	ActivityTracking   bool                                   `json:"activityTracking"`
	McpServers         []AttachedServer                       `json:"mcpServers"`
	ExternalMcpServers []string                               `json:"externalMcpServers"`
	Configured         bool                                   `json:"configured"`
	Notes              []string                               `json:"notes"`
}

// ToJSON encodes the record with the exact field order matching Java's AgentLaunchRecord.toJson().
func (r AgentLaunchRecord) ToJSON() string {
	servers := make([]*orderedObject, 0, len(r.McpServers))
	for _, s := range r.McpServers {
		servers = append(servers, newOrderedObject().
			set("server", s.Server).
			set("readOnly", s.ReadOnly))
	}
	ext := r.ExternalMcpServers
	if ext == nil {
		ext = []string{}
	}
	notes := r.Notes
	if notes == nil {
		notes = []string{}
	}
	var harness any
	if !r.Harness.IsZero() {
		harness = r.Harness.String()
	}
	var perm any
	if !r.PermissionMode.IsZero() {
		perm = r.PermissionMode.String()
	}
	return newOrderedObject().
		set("surface", r.Surface).
		set("harness", harness).
		set("model", r.Model).
		set("effort", r.Effort).
		set("permissionMode", perm).
		set("remoteControl", r.RemoteControl).
		set("remoteControlName", r.RemoteControlName).
		set("activityTracking", r.ActivityTracking).
		set("mcpServers", servers).
		set("externalMcpServers", ext).
		set("configured", r.Configured).
		set("notes", notes).
		encode()
}

// AgentLaunchRequest holds one agent launch request.
type AgentLaunchRequest struct {
	AgentID           string
	Scope             AgentMcpScope
	Surface           apigen.AgentSurface
	Mode              apigen.AgentLaunchMode
	InitialContext    string
	ResumeSessionID   string
	Fork              bool
	DeliverTaskPrompt bool
	AgentType         apigen.AgentType
	// Model overrides the surface or harness default model when non-empty.
	Model string
	// Effort overrides the surface or harness default reasoning effort when non-empty.
	Effort      string
	Environment map[string]string
	SessionKey  string
	EntityID    string
	EntityFacts *EntityFacts
	// SkipInitialPrompt leaves out the surface's configured first turn; InitialContext still counts.
	SkipInitialPrompt bool
	// TrackActivity installs the activity hooks even if the surface has them off.
	TrackActivity bool
	// PersonLed is a session whose terminal a person works in (qits-4756).
	PersonLed bool
	// DenyPrompts makes Antigravity refuse the tools that ask a person, where nobody answers (qits-5626).
	// Claude Code always denies what it would ask about (qits-5596, qits-5903).
	DenyPrompts bool
	// AgyTermsAccepted: the owner has accepted Antigravity's terms, so it does not ask at its first start (qits-5626).
	AgyTermsAccepted bool
	// PersonName is what that person calls the session, "" for the name every session gets.
	PersonName string
}

// Validate checks environment variable names are valid POSIX identifiers.
func (r AgentLaunchRequest) Validate() error {
	for name := range r.Environment {
		if !envVarNamePattern.MatchString(name) {
			return commands.NewInvalidCommandRequestError("Invalid environment variable name: " + name)
		}
	}
	return nil
}

// ModeOrDefault returns Mode, defaulting to AgentLaunchModeChat when unset.
func (r AgentLaunchRequest) ModeOrDefault() apigen.AgentLaunchMode {
	if r.Mode.IsZero() {
		return apigen.AgentLaunchModeChat
	}
	return r.Mode
}

// RequiredSurface returns Surface, or an invalid-request error if unset.
func (r AgentLaunchRequest) RequiredSurface() (apigen.AgentSurface, error) {
	if r.Surface.IsZero() {
		return apigen.AgentSurface{}, commands.NewInvalidCommandRequestError("A launch must name its agent surface")
	}
	return r.Surface, nil
}

// --- Entity facts, status squares, remote control, prompt template ---

// AgentWaitingBlockSource is the blockSource marking an entity blocked solely
// because its agent session is idle waiting on a person.
const AgentWaitingBlockSource = "AGENT_WAITING"

// EntityFacts holds the three entity facts rendered into a session name.
type EntityFacts struct {
	Title       string
	Status      string
	Blocked     bool
	BlockSource string
}

// EntityFactsNone represents unknown entity facts.
var EntityFactsNone = EntityFacts{}

// WaitingOnAPerson reports whether the block is derived solely from an agent waiting on a person.
func (f EntityFacts) WaitingOnAPerson() bool {
	return f.Blocked && f.BlockSource == AgentWaitingBlockSource
}

// WithBlocked returns a copy with Blocked updated and BlockSource cleared.
func (f EntityFacts) WithBlocked(blocked bool) EntityFacts {
	f.Blocked = blocked
	f.BlockSource = ""
	return f
}

// WithBlockedSource returns a copy with Blocked and BlockSource updated.
func (f EntityFacts) WithBlockedSource(blocked bool, blockSource string) EntityFacts {
	f.Blocked = blocked
	f.BlockSource = blockSource
	return f
}

// EntityFactsOf reads initial EntityFacts from defaults.
func EntityFactsOf(defaults AgentDefaults) EntityFacts {
	if defaults == nil {
		return EntityFactsNone
	}
	return EntityFacts{
		Title:   defaults.EntityTitle(),
		Status:  defaults.EntityStatus(),
		Blocked: defaults.EntityBlocked(),
	}
}

// EntityStatusSquare maps entity status words to their session-name emoji square.
var entityStatusSquares = map[string]string{
	"REPORTED":      "⬜",
	"REFINED":       "🟪",
	"READY_FOR_DEV": "🟪",
	"IMPLEMENTING":  "🟦",
	"IMPLEMENTED":   "🟦",
	"VERIFYING":     "🟦",
	"VERIFIED":      "✅",
	"DONE":          "🟩",
	"DROPPED":       "⬜",
}

// EntityStatusSquareOf returns the emoji square (or check mark for VERIFIED) for status.
func EntityStatusSquareOf(status string) (string, bool) {
	sq, ok := entityStatusSquares[strings.ToUpper(strings.TrimSpace(status))]
	return sq, ok
}

// Remote control constants matching Java's AgentRemoteControl.
const (
	BlockedGlyph       = "\u2757"
	BlockedMarker      = BlockedGlyph + " "
	AgentWaitingGlyph  = "\u2049\uFE0F"
	AgentWaitingMarker = AgentWaitingGlyph + " "
	FrontDeskName      = "\U0001F41E qits front desk"
	DeliveryDeskName   = "\U0001F69A qits delivery desk"
	RefinerName        = "\U0001F3A8 qits refiner"
	RemoteTitleLimit   = 120
	sessionNameLimit   = RemoteTitleLimit + 80 // a title and its item's id
)

// RemoteControlDisablingVariables lists env vars that disable Remote Control feature-flag evaluation.
var RemoteControlDisablingVariables = []string{
	"DISABLE_TELEMETRY",
	"DO_NOT_TRACK",
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
	"DISABLE_GROWTHBOOK",
}

// RemoteControlDisabledBy reports which disabling variables are non-blank in the
// launch overlay or (falling back) the current process environment.
func RemoteControlDisabledBy(launchEnvironment map[string]string) []string {
	var found []string
	for _, key := range RemoteControlDisablingVariables {
		var val string
		if launchEnvironment != nil {
			if v, ok := launchEnvironment[key]; ok {
				val = v
			} else {
				val = os.Getenv(key)
			}
		} else {
			val = os.Getenv(key)
		}
		if strings.TrimSpace(val) != "" {
			found = append(found, key)
		}
	}
	return found
}

// FormatSessionName renders the Remote Control / claude.ai session name.
func FormatSessionName(entityID string, facts EntityFacts, surfaceKey, branch string) string {
	var glyph string
	if facts.Blocked {
		if facts.WaitingOnAPerson() {
			glyph = AgentWaitingGlyph
		} else {
			glyph = BlockedGlyph
		}
	}
	id := strings.TrimSpace(entityID)
	var name string
	if id != "" {
		sq, hasSq := EntityStatusSquareOf(facts.Status)
		lead := ""
		if hasSq {
			lead = glyph + sq + " "
		} else if glyph != "" {
			lead = glyph + " "
		}
		title := SanitisedTitle(facts.Title)
		if title == "" {
			name = lead + id
		} else {
			name = lead + id + " " + title
		}
	} else {
		unmarked := entityLessName(surfaceKey, branch)
		if glyph == "" {
			name = unmarked
		} else {
			name = glyph + " " + unmarked
		}
	}
	return withoutControls(name)
}

func entityLessName(surfaceKey, branch string) string {
	switch surfaceKey {
	case apigen.AgentSurfaceProjectWork.String():
		return FrontDeskName
	case apigen.AgentSurfaceProjectDelivery.String():
		return DeliveryDeskName
	case apigen.AgentSurfaceProjectRefiner.String(), apigen.AgentSurfaceProjectUiBuilder.String():
		return RefinerName
	}
	key := surfaceKey
	if strings.TrimSpace(key) == "" {
		key = "session"
	}
	if strings.TrimSpace(branch) == "" {
		return "qits " + key
	}
	return "qits " + key + " " + branch
}

// SanitisedTitle collapses whitespace/controls and truncates to RemoteTitleLimit runes.
func SanitisedTitle(title string) string {
	return cutTo(oneLine(title), RemoteTitleLimit)
}

// oneLine collapses whitespace and controls to single spaces.
func oneLine(text string) string {
	var sb strings.Builder
	pendingSpace := false
	for _, r := range text {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			pendingSpace = true
			continue
		}
		if pendingSpace && sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		pendingSpace = false
		sb.WriteRune(r)
	}
	return sb.String()
}

func cutTo(clean string, limit int) string {
	if utf8.RuneCountInString(clean) <= limit {
		return clean
	}
	runes := []rune(clean)
	return strings.TrimRightFunc(string(runes[:limit-1]), unicode.IsSpace) + "\u2026"
}

// SessionName is what a host's name for a session is typed and launched as, "" when nothing is left of
// it. It may hold a person's title: it stays one line of at most sessionNameLimit runes, does not begin
// as an option, and does not end in a backslash, after which Enter does not submit the line.
func SessionName(name string) string {
	name = cutTo(oneLine(name), sessionNameLimit)
	name = strings.TrimLeftFunc(name, func(r rune) bool { return r == '-' || unicode.IsSpace(r) })
	return strings.TrimRightFunc(name, func(r rune) bool { return r == '\\' || unicode.IsSpace(r) })
}

func withoutControls(name string) string {
	var sb strings.Builder
	sb.Grow(len(name))
	for _, r := range name {
		if unicode.IsControl(r) {
			sb.WriteByte(' ')
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// PromptTemplateNames lists the placeholder names supported by RenderPromptTemplate.
var PromptTemplateNames = []string{"project", "epic", "repository", "branch", "workspace", "ticket", "commit"}

var promptPlaceholderPattern = regexp.MustCompile(`\{\{\s*([A-Za-z][A-Za-z0-9_]*)\s*\}\}`)

// RenderPromptTemplate substitutes {{name}} placeholders from facts, leaving
// absent or blank facts literal.
func RenderPromptTemplate(tmpl string, facts map[string]string) string {
	if strings.TrimSpace(tmpl) == "" || !strings.Contains(tmpl, "{{") {
		return tmpl
	}
	return promptPlaceholderPattern.ReplaceAllStringFunc(tmpl, func(match string) string {
		sub := promptPlaceholderPattern.FindStringSubmatch(match)
		if len(sub) < 2 || facts == nil {
			return match
		}
		val := facts[sub[1]]
		if strings.TrimSpace(val) == "" {
			return match
		}
		return val
	})
}

// --- AgentDefaults ---

// AgentDefaults supplies instance-level preferences and per-surface config.
type AgentDefaults interface {
	DefaultAgentType() apigen.AgentType
	ActivityTrackingEnabled() bool
	RefinementModel() string
	Resolve(requested apigen.AgentType) apigen.AgentType
	SurfaceConfigurations() *AgentSurfaceConfigurations
	AmbientFacts() map[string]string
	EntityID() string
	EntityBlocked() bool
	EntityTitle() string
	EntityStatus() string
	WorkLinksEnabled() bool
	WorkLinkProjects() []string
	PlatformDomain() string
}

var defaultEntityIDPattern = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)-\d+$`)

// DefaultWorkLinkProjects derives the project slug from entityID matching Java's default method.
func DefaultWorkLinkProjects(entityID string) []string {
	m := defaultEntityIDPattern.FindStringSubmatch(strings.TrimSpace(entityID))
	if len(m) < 2 {
		return nil
	}
	return []string{m[1]}
}

// --- Wire DTOs matching golden masters ---

// The shapes of the API, as docs/openapi.yml has them.
type (
	InstalledPluginDTO        = apigen.InstalledPlugin
	ListPluginsResponse       = apigen.PluginList
	AgentSubagentDTO          = apigen.AgentSubagent
	AgentSessionNodeDTO       = apigen.AgentSessionNode
	ListAgentSessionsResponse = apigen.AgentSessionTree
	RefinePromptResponse      = apigen.Refinement
)

// HarnessCapabilities matches availableAgents.json capabilities[] entries.
type HarnessCapabilities struct {
	Harness          apigen.AgentType `json:"harness"`
	HarnessVersion   string           `json:"harnessVersion"`
	Models           []string         `json:"models"`
	ModelsEnumerated bool             `json:"modelsEnumerated"`
	EffortSupported  bool             `json:"effortSupported"`
	EffortLevels     []string         `json:"effortLevels"`
	Authenticated    bool             `json:"authenticated"`
	AuthDetail       string           `json:"authDetail"`
	ProbeFailed      bool             `json:"probeFailed"`
	ProbeDetail      string           `json:"probeDetail"`
}

var (
	// ClaudeModels is the shipped alias set (Claude has no listing command).
	ClaudeModels = []string{"opus", "sonnet", "haiku", "fable"}
	// ClaudeEffortLevels is the shipped fallback for --effort levels.
	ClaudeEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}
	// AgyModels is the shipped fallback model set for Antigravity CLI.
	AgyModels = []string{
		"gemini-4-neon",
		"gemini-4-carbon",
		"gemini-helium",
		"gemini-4-hydrogen",
		"gemini-pro-orchestrator",
		"claude-opus-5-5",
		"claude-sonnet-5-5",
	}
	// AgyEffortLevels is the shipped fallback for Antigravity CLI --effort levels.
	AgyEffortLevels = []string{"none", "low", "medium", "high", "xhigh", "max"}
)

// Available is the answer about the harnesses a container has.
func Available(byDefault apigen.AgentType, imageVersion, reportedBy string, reports []HarnessCapabilities) apigen.AvailableAgents {
	out := apigen.AvailableAgents{Agents: []apigen.AgentType{}, DefaultAgent: byDefault,
		ImageVersion: imageVersion, ReportedBy: reportedBy, Capabilities: make([]apigen.HarnessCapabilities, len(reports))}
	for _, t := range AllAgentTypes() {
		out.Agents = append(out.Agents, t)
	}
	for i, c := range reports {
		out.Capabilities[i] = apigen.HarnessCapabilities{Harness: c.Harness, HarnessVersion: c.HarnessVersion,
			Models: c.Models, ModelsEnumerated: c.ModelsEnumerated, EffortSupported: c.EffortSupported, EffortLevels: c.EffortLevels,
			Authenticated: c.Authenticated, AuthDetail: c.AuthDetail, ProbeFailed: c.ProbeFailed, ProbeDetail: c.ProbeDetail}
	}
	return out
}

// ShippedHarnessCapabilities returns the usable fallback report for a failed probe.
func ShippedHarnessCapabilities(harness apigen.AgentType, why string) HarnessCapabilities {
	models := []string{}
	levels := []string{}
	switch harness {
	case apigen.AgentTypeClaude:
		models = slices.Clone(ClaudeModels)
		levels = slices.Clone(ClaudeEffortLevels)
	case apigen.AgentTypeAgy:
		models = slices.Clone(AgyModels)
		levels = slices.Clone(AgyEffortLevels)
	}
	return HarnessCapabilities{
		Harness:          harness,
		HarnessVersion:   "",
		Models:           models,
		ModelsEnumerated: false,
		EffortSupported:  SupportsEffort(harness),
		EffortLevels:     levels,
		Authenticated:    false,
		AuthDetail:       "Nobody has checked whether this harness is signed in.",
		ProbeFailed:      true,
		ProbeDetail:      why,
	}
}

// WithAuth returns a copy with Authenticated and AuthDetail updated.
func (c HarnessCapabilities) WithAuth(signedIn bool, detail string) HarnessCapabilities {
	c.Authenticated = signedIn
	c.AuthDetail = detail
	return c
}

// ToJSON serializes HarnessCapabilities in exact wire key order.
func (c HarnessCapabilities) ToJSON() string {
	models := c.Models
	if models == nil {
		models = []string{}
	}
	levels := c.EffortLevels
	if levels == nil {
		levels = []string{}
	}
	var harness any
	if !c.Harness.IsZero() {
		harness = c.Harness.String()
	}
	return newOrderedObject().
		set("harness", harness).
		set("harnessVersion", c.HarnessVersion).
		set("models", models).
		set("modelsEnumerated", c.ModelsEnumerated).
		set("effortSupported", c.EffortSupported).
		set("effortLevels", levels).
		set("authenticated", c.Authenticated).
		set("authDetail", c.AuthDetail).
		set("probeFailed", c.ProbeFailed).
		set("probeDetail", c.ProbeDetail).
		encode()
}

// escapeCwd replaces every non-alphanumeric character with '-' (Claude convention).
func escapeCwd(cwd string) string {
	var sb strings.Builder
	sb.Grow(len(cwd))
	for i := 0; i < len(cwd); i++ {
		ch := cwd[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			sb.WriteByte(ch)
		} else {
			sb.WriteByte('-')
		}
	}
	return sb.String()
}

// configDirFor returns the harness's config directory under claudeMount:
// .claude (CLAUDE) or .gemini/antigravity-cli (AGY).
func configDirFor(claudeMount string, agentType apigen.AgentType) string {
	if agentType == apigen.AgentTypeAgy {
		return filepath.Clean(filepath.Join(claudeMount, ".gemini", "antigravity-cli"))
	}
	return filepath.Clean(filepath.Join(claudeMount, ".claude"))
}
