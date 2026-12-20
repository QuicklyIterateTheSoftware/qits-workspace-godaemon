package codingagents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	fn    func(cmd []string, cwd string, env map[string]string) ProcessResult
}

func (f *fakeRunner) Exec(command []string, cwd string, env map[string]string, _ time.Duration) (ProcessResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(command))
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(command, cwd, env), nil
	}
	return ProcessResult{ExitCode: 0}, nil
}

type staticDefaults struct {
	agentType AgentType
}

func (d staticDefaults) DefaultAgentType() AgentType                           { return d.agentType }
func (d staticDefaults) ActivityTrackingEnabled() bool                         { return true }
func (d staticDefaults) RefinementModel() string                               { return "" }
func (d staticDefaults) Resolve(req AgentType) AgentType {
	if req != "" {
		return req
	}
	return d.agentType
}
func (d staticDefaults) SurfaceConfigurations() *AgentSurfaceConfigurations    { return ShippedSurfaceConfigurations() }
func (d staticDefaults) AmbientFacts() map[string]string                       { return nil }
func (d staticDefaults) EntityID() string                                      { return "" }
func (d staticDefaults) EntityBlocked() bool                                   { return false }
func (d staticDefaults) EntityTitle() string                                   { return "" }
func (d staticDefaults) EntityStatus() string                                  { return "" }
func (d staticDefaults) WorkLinksEnabled() bool                                { return true }
func (d staticDefaults) WorkLinkProjects() []string                            { return nil }
func (d staticDefaults) PlatformDomain() string                                { return "" }

func TestAgentConfigurationDocumentV2AndDisabledPlugins(t *testing.T) {
	raw := `{
		"version": 2,
		"generatedAt": "2026-12-20T00:00:00Z",
		"surfaces": [
			{
				"configuration": {
					"surface": "project.agent",
					"harness": "CLAUDE",
					"model": "opus",
					"effort": "high",
					"remoteControl": true,
					"permissionMode": "SKIP_PERMISSIONS",
					"activityTracking": true,
					"systemPrompt": "be helpful",
					"initialPrompt": "",
					"mcpServers": [],
					"disabledPlugins": [" foo@bar ", "baz@qux"]
				},
				"externalMcpServers": [
					{
						"key": "docs",
						"url": "https://docs.example/mcp",
						"headerName": "Authorization",
						"headerValue": "Bearer super-secret",
						"allowedTools": ["search"]
					}
				]
			}
		]
	}`

	doc, err := ParseAgentConfigurationDocument(raw, "test.json")
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	cfg, ok := doc.Surfaces["project.agent"]
	if !ok {
		t.Fatal("missing project.agent surface")
	}
	if !cfg.AttachesConfiguredServers() || len(cfg.McpServers) != 0 {
		t.Fatalf("expected explicit empty mcpServers slice, got %#v", cfg.McpServers)
	}
	if !slices.Equal(cfg.DisabledPlugins, []string{"foo@bar", "baz@qux"}) {
		t.Fatalf("unexpected disabledPlugins: %#v", cfg.DisabledPlugins)
	}
	if len(cfg.ExternalMcpServers) != 1 || cfg.ExternalMcpServers[0].Key != "docs" {
		t.Fatalf("unexpected external servers: %#v", cfg.ExternalMcpServers)
	}
	if strings.Contains(cfg.ExternalMcpServers[0].String(), "super-secret") {
		t.Fatalf("external server String() leaked secret: %s", cfg.ExternalMcpServers[0].String())
	}

	// Reject reserved external key.
	_, err = ParseAgentConfigurationDocument(`{"version":2,"surfaces":[{"configuration":{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT"},"externalMcpServers":[{"key":"qits","url":"https://evil"}]}]}`, "bad.json")
	if err == nil || !strings.Contains(err.Error(), "qits") {
		t.Fatalf("expected reserved key error, got %v", err)
	}

	// Reject blank disabledPlugins entry.
	_, err = ParseAgentConfigurationDocument(`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","disabledPlugins":[" "]}]}`, "bad.json")
	if err == nil || !strings.Contains(err.Error(), "disabledPlugins") {
		t.Fatalf("expected disabledPlugins error, got %v", err)
	}
}

func TestClaudeCodeAgentSingleSettingsMcpIndirectionAndEgressProxy(t *testing.T) {
	origEnv := ProcessEnvFunc
	defer func() { ProcessEnvFunc = origEnv }()
	ProcessEnvFunc = func(key string) string {
		switch key {
		case QitsEgressProxyEnv:
			return "127.0.0.1:3128"
		case secrets.Token:
			return "tok+with/chars@1"
		default:
			return ""
		}
	}

	agent := NewClaudeCodeAgent().
		SessionID("00000000-0000-4000-8000-000000000001").
		RemoteControl("test-session").
		SessionReporting("http://127.0.0.1:9999/hooks/claude-code?commandId=cmd-1").
		ActivityTracking(true).
		WorkLinks(true, []string{"qits"}, "example.eu").
		AgentConfig("/agent-cfg", map[string]bool{"jdtls-lsp@claude-plugins-official": true}).
		DisabledPlugins([]string{"noisy@claude-plugins-official"}).
		McpServer("qits", HTTPMcpWithHeaders("http://mcp/qits", map[string]string{
			"Authorization": "Bearer mcp-secret-123",
		})).
		AllowedTools([]string{"mcp__qits__*"}).
		SkipPermissions()

	spec, err := agent.Start()
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	// Exactly ONE --settings flag.
	if count := strings.Count(spec.Script, " --settings "); count != 1 {
		t.Fatalf("expected exactly 1 --settings flag, got %d in: %s", count, spec.Script)
	}
	// Secret must NOT appear in script.
	if strings.Contains(spec.Script, "mcp-secret-123") {
		t.Fatalf("MCP header secret leaked into script: %s", spec.Script)
	}
	if !strings.Contains(spec.Script, "${QITS_MCP_HEADER_0}") {
		t.Fatalf("expected env indirection in --mcp-config: %s", spec.Script)
	}
	if spec.Environment["QITS_MCP_HEADER_0"] != "Bearer mcp-secret-123" {
		t.Fatalf("expected header value in env, got %#v", spec.Environment)
	}
	// Merged settings assertions.
	for _, want := range []string{
		`"SessionStart"`,
		`"StopFailure"`,
		`"MessageDisplay"`,
		`"qits agents claude hook work-links"`,
		`"autoMemoryDirectory":"/agent-cfg/memory"`,
		`"jdtls-lsp@claude-plugins-official":true`,
		`"noisy@claude-plugins-official":false`,
		`"skipWebFetchPreflight":true`,
		`"attribution":{"commit":"","pr":"","sessionUrl":false}`,
		`--plugin-dir '/agent-cfg'`,
		`--debug-file "${CLAUDE_CONFIG_DIR:-$HOME/.claude}"/'projects/-workspace/00000000-0000-4000-8000-000000000001.remote.log'`,
		`--dangerously-skip-permissions`,
	} {
		if !strings.Contains(spec.Script, want) {
			t.Fatalf("missing %q in script: %s", want, spec.Script)
		}
	}
	if spec.Environment[ClaudeSandboxedEnv] != "1" {
		t.Fatalf("expected %s=1", ClaudeSandboxedEnv)
	}
	wantProxy := "http://agent:tok%2Bwith%2Fchars%401@127.0.0.1:3128"
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if spec.Environment[key] != wantProxy {
			t.Fatalf("env[%s] = %q, want %q", key, spec.Environment[key], wantProxy)
		}
	}
}

func TestKimiCodeAgentSymlinkFarmHooksAndSecretFreeMCP(t *testing.T) {
	agent := NewKimiCodeAgent().
		Effort("high").
		AppendSystemPrompt("ignored").
		RemoteControl("ignored").
		SessionReporting("http://127.0.0.1:8888/hooks/claude-code?commandId=cmd-k").
		ActivityTracking(true).
		McpServer("qits", HTTPMcpWithHeaders("http://mcp/qits", map[string]string{
			"Authorization": "Bearer kimi-secret-xyz",
		})).
		AllowedTools([]string{"mcp__qits__work_details", "mcp__other__ignored"}).
		SkipPermissions()

	if notes := agent.RenderNotes(); len(notes) != 3 {
		t.Fatalf("expected 3 render notes for unsupported features, got %v", notes)
	}

	spec, err := agent.Start()
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if strings.Contains(spec.Script, "kimi-secret-xyz") {
		t.Fatalf("Kimi secret leaked into script: %s", spec.Script)
	}
	if spec.Environment["QITS_MCP_HEADER_0"] != "Bearer kimi-secret-xyz" {
		t.Fatalf("expected QITS_MCP_HEADER_0 in env, got %#v", spec.Environment)
	}
	for _, want := range []string{
		"mktemp -d /tmp/qits-kimi-XXXXXX",
		"trap 'rm -rf \"$KIMI_CODE_HOME\"' EXIT",
		"qits_mcp_json()",
		`qits_mcp_json "$QITS_MCP_HEADER_0"`,
		"unset QITS_MCP_HEADER_0",
		"umask 077",
		`"enabledTools":["work_details"]`,
		"[[hooks]]",
		`event = "SessionStart"`,
		`event = "UserPromptSubmit"`,
		"kimi --yolo",
	} {
		if !strings.Contains(spec.Script, want) {
			t.Fatalf("missing %q in kimi script:\n%s", want, spec.Script)
		}
	}
	if strings.Contains(spec.Script, "\nexec kimi") {
		t.Fatalf("interactive kimi must not exec (breaks EXIT trap): %s", spec.Script)
	}

	chatSpec, err := agent.Chat()
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	if chatSpec.Script != "exec kimi acp" {
		t.Fatalf("unexpected chat script: %q", chatSpec.Script)
	}
}

func TestRemoteControlLogReadAndCompact(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "s.remote.log")
	content := strings.Join([]string{
		"2026-01-01 noise line 1",
		"2026-01-01 [DEBUG] [remote-bridge] Created session cse_01CiRkJvCf85w2aC9w8b2LHS",
		"2026-01-01 noise line 2",
		"2026-01-01 [DEBUG] [code-session] Archive cse_01CiRkJvCf85w2aC9w8b2LHS status=200",
		"2026-01-01 [DEBUG] [remote-bridge] Torn down (archive=200)",
	}, "\n") + "\n"
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	outcome, ok := ReadRemoteControlLog(file)
	if !ok {
		t.Fatal("expected outcome")
	}
	if outcome.Session != "cse_01CiRkJvCf85w2aC9w8b2LHS" || !outcome.Archived() {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if !CompactRemoteControlLog(file) {
		t.Fatal("expected compact to succeed")
	}
	compacted, _ := os.ReadFile(file)
	if strings.Contains(string(compacted), "noise line") {
		t.Fatalf("compacted log retained noise: %s", string(compacted))
	}
	if !strings.Contains(string(compacted), "cse_01CiRkJvCf85w2aC9w8b2LHS") {
		t.Fatalf("compacted log lost bridge lines: %s", string(compacted))
	}
}

func TestAgentPluginService(t *testing.T) {
	mount := t.TempDir()
	agentDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(mount, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(mount, ".claude", "settings.json"), []byte(`{
		"enabledPlugins": {
			"jdtls-lsp@claude-plugins-official": true,
			"typescript-lsp@claude-plugins-official": false
		}
	}`), 0o644)

	svc := NewAgentPluginService(&fakeRunner{}, mount, mount, staticDefaults{agentType: AgentTypeClaude})
	list, err := svc.ListInstalled()
	if err != nil {
		t.Fatalf("ListInstalled failed: %v", err)
	}
	if len(list) != 2 || list[0].PluginID != "jdtls-lsp@claude-plugins-official" || !list[0].Enabled || list[1].Enabled {
		t.Fatalf("unexpected installed plugins: %+v", list)
	}

	merged := LaunchEnabledPlugins(mount, agentDir)
	if v, ok := merged["jdtls-lsp@claude-plugins-official"]; !ok || v {
		t.Fatalf("expected shared plugin forced false when absent from agent settings, got %#v", merged)
	}

	updated, err := svc.EnableFor(agentDir, "gopls-lsp")
	if err != nil {
		t.Fatalf("EnableFor failed: %v", err)
	}
	if len(updated) != 1 || updated[0].PluginID != "gopls-lsp@claude-plugins-official" || !updated[0].Enabled {
		t.Fatalf("unexpected EnableFor result: %+v", updated)
	}
}

func TestAgentTranscriptServiceAndTail(t *testing.T) {
	mount := t.TempDir()
	store := commands.NewCommandStore()
	logSvc := commands.NewCommandLogService(store, nil)
	sessStore := NewAgentSessionStore(10)
	tsSvc := NewAgentTranscriptService(store, logSvc, sessStore, mount, nil)
	tailSvc := NewAgentTranscriptTailService(tsSvc, logSvc, 50*time.Millisecond)

	cmdID := "cmd-1"
	sessID := "00000000-0000-4000-8000-000000000099"
	cmd := commands.NewRunningCommand(cmdID, commands.CommandKindChat, "main", "abc", "", "Claude", "", false, "CLAUDE", "epic.chat", "", time.Now().UTC())
	cmd = cmd.WithSession(commands.AgentSessionRef{SessionID: sessID, Source: commands.AgentSessionSourcePinned, RecordedAt: time.Now().UTC()})
	store.Put(cmd)

	claudeCfg := filepath.Join(mount, ".claude")
	projDir := filepath.Join(claudeCfg, "projects", escapeCwd(ContainerCwd))
	_ = os.MkdirAll(projDir, 0o755)
	transcriptFile := filepath.Join(projDir, sessID+".jsonl")
	line1 := `{"type":"user","timestamp":"2026-10-01T12:00:01Z","message":{"content":"hello"}}`
	line2 := `{"type":"assistant","timestamp":"2026-10-01T12:00:02Z","message":{"content":[{"type":"text","text":"world"}]}}`
	_ = os.WriteFile(transcriptFile, []byte(line1+"\n"+line2), 0o644) // line2 incomplete

	tailSvc.StartTail(cmdID, AgentTypeClaude)
	tailSvc.PollNow(cmdID)
	if got := logSvc.TranscriptLines(cmdID); len(got) != 1 {
		t.Fatalf("expected 1 complete line tailed, got %d", len(got))
	}

	// Complete line2 and drain.
	f, _ := os.OpenFile(transcriptFile, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString("\n")
	_ = f.Close()
	if n := tailSvc.StopAndDrain(cmdID); n != 2 {
		t.Fatalf("expected 2 lines drained, got %d", n)
	}

	// Add a subagent sidechain + meta.json and run full sweep.
	subDir := filepath.Join(projDir, sessID, "subagents")
	_ = os.MkdirAll(subDir, 0o755)
	_ = os.WriteFile(filepath.Join(subDir, "agent-s1.meta.json"), []byte(`{"agentType":"Explore","description":"scan repo","toolUseId":"t1"}`), 0o644)
	_ = os.WriteFile(filepath.Join(subDir, "agent-s1.jsonl"), []byte(`{"type":"assistant","timestamp":"2026-10-01T12:00:03Z","message":{"content":"found"}}`+"\n"), 0o644)

	tsSvc.OnCommandExit(cmdID)
	all := logSvc.TranscriptLines(cmdID)
	if len(all) != 4 {
		t.Fatalf("expected 4 lines (2 main + meta + 1 sidechain), got %d", len(all))
	}
	if !strings.Contains(all[2].Content, `"type":"qits_agent_meta"`) {
		t.Fatalf("expected qits_agent_meta line, got %s", all[2].Content)
	}

	querySvc := NewAgentSessionQueryService(store, sessStore)
	tree := querySvc.SessionTree()
	if len(tree) != 1 || tree[0].MessageCount == nil || *tree[0].MessageCount != 2 || len(tree[0].Subagents) != 1 {
		t.Fatalf("unexpected session tree: %+v", tree)
	}
}

func TestAgentAuthStatusAndEgressPlaceholder(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()

	runner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			if cmd[0] == "claude" {
				return ProcessResult{ExitCode: 0, Stdout: `{"loggedIn": true}`}
			}
			return ProcessResult{ExitCode: 1}
		},
	}
	auth := NewAgentAuthStatus(runner, mount, ws)
	ok, err := auth.IsLoggedIn(AgentTypeClaude)
	if err != nil || !ok {
		t.Fatalf("expected claude logged in, got ok=%v err=%v", ok, err)
	}
	ok, err = auth.IsLoggedIn(AgentTypeKimi)
	if err != nil || ok {
		t.Fatalf("expected kimi logged out, got ok=%v err=%v", ok, err)
	}

	credDir := filepath.Join(mount, ".claude")
	_ = os.MkdirAll(credDir, 0o755)
	_ = os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"qits-egress-placeholder"}}`), 0o644)
	if !ClaudeLoginHeldByEgress(mount) {
		t.Fatal("expected egress placeholder detection")
	}
}

func TestTerminalTurnsAndGate(t *testing.T) {
	if got := TurnOneLine("a\tb\r\nc\nd\x00e"); got != `a b\nc\nde` {
		t.Fatalf("unexpected TurnOneLine: %q", got)
	}
	chunks := TurnChunks(strings.Repeat("é", 600))
	if len(chunks) != 2 || string(chunks[0])+string(chunks[1]) != strings.Repeat("é", 600) {
		t.Fatalf("UTF-8 chunks corrupted: len=%d", len(chunks))
	}

	var mu sync.Mutex
	var typed []string
	done := make(chan struct{})
	gate := NewTerminalTurnGate(func(cmdID, text string) bool {
		mu.Lock()
		typed = append(typed, cmdID+":"+text)
		n := len(typed)
		mu.Unlock()
		if n == 2 {
			close(done)
		}
		return true
	}, time.Second)
	defer gate.Close()

	gate.Type("c1", "first")
	gate.Type("c1", "second")
	gate.Started("c1")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gate flush")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(typed, []string{"c1:first", "c1:second"}) {
		t.Fatalf("unexpected flush order: %v", typed)
	}
}

func TestGoldenMasterJSONShapes(t *testing.T) {
	// Verify our DTO JSON matches the golden master keys verbatim.
	mc := 12
	sessResp := ListAgentSessionsResponse{
		Sessions: []AgentSessionNodeDTO{{
			SessionID:       "00000000-0000-4000-8000-00000000a002",
			FirstRecordedAt: "2026-10-01T12:00:01Z",
			MessageCount:    &mc,
			NewestCommandID: "00000000-0000-4000-8000-00000000a001",
			Subagents:       []AgentSubagentDTO{},
			Children:        []AgentSessionNodeDTO{},
		}},
	}
	b, _ := json.Marshal(sessResp)
	if !strings.Contains(string(b), `"sessions":[`) || !strings.Contains(string(b), `"subagents":[]`) || !strings.Contains(string(b), `"children":[]`) {
		t.Fatalf("unexpected ListAgentSessionsResponse JSON: %s", string(b))
	}

	plugResp := ListPluginsResponse{
		Installed: []InstalledPluginDTO{
			{PluginID: "jdtls-lsp@claude-plugins-official", Enabled: true},
		},
	}
	pb, _ := json.Marshal(plugResp)
	if !strings.Contains(string(pb), `"installed":[{"pluginId":"jdtls-lsp@claude-plugins-official","enabled":true}]`) {
		t.Fatalf("unexpected ListPluginsResponse JSON: %s", string(pb))
	}

	avail := AvailableAgentsResponse{
		Agents:       AllAgentTypes(),
		DefaultAgent: AgentTypeClaude,
		ImageVersion: "contract",
		ReportedBy:   "qits-workspace-daemon",
		Capabilities: []HarnessCapabilities{ShippedHarnessCapabilities(AgentTypeClaude, "")},
	}
	ab, _ := json.Marshal(avail)
	for _, k := range []string{`"agents"`, `"defaultAgent"`, `"imageVersion"`, `"reportedBy"`, `"capabilities"`, `"modelsEnumerated"`, `"effortSupported"`, `"effortLevels"`, `"authenticated"`, `"authDetail"`, `"probeFailed"`, `"probeDetail"`} {
		if !strings.Contains(string(ab), k) {
			t.Fatalf("missing key %s in AvailableAgentsResponse JSON: %s", k, string(ab))
		}
	}
}
