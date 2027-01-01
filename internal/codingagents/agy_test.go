package codingagents

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

func TestAgyTypeFactoryAndCapabilitiesHelpers(t *testing.T) {
	if !slices.Equal(AllAgentTypes(), []apigen.AgentType{apigen.AgentTypeClaude, apigen.AgentTypeAgy}) {
		t.Fatalf("unexpected AllAgentTypes: %v", AllAgentTypes())
	}
	parsed, ok := ParseAgentType("  agy ")
	if !ok || parsed != apigen.AgentTypeAgy {
		t.Fatalf("expected AGY, got %q ok=%v", parsed, ok)
	}
	agent, err := NewCodingAgent(apigen.AgentTypeAgy)
	if err != nil {
		t.Fatalf("NewCodingAgent(AGY): %v", err)
	}
	if _, ok := agent.(*AgyCodeAgent); !ok {
		t.Fatalf("expected *AgyCodeAgent, got %T", agent)
	}
	if !UsesHomeMount(apigen.AgentTypeAgy) || !SupportsEffort(apigen.AgentTypeAgy) || !SupportsLocalMcp(apigen.AgentTypeAgy) || !SupportsRemoteControl(apigen.AgentTypeAgy) {
		t.Fatal("expected AGY to support HOME mount, effort, local MCP, and remote control")
	}
	if SupportsFork(apigen.AgentTypeAgy) || PinsSessionID(apigen.AgentTypeAgy) || SupportsRemoteControlNaming(apigen.AgentTypeAgy) {
		t.Fatal("expected AGY not to support fork, pre-pinned session IDs, or Remote Control naming")
	}
	if !NamedOnlyByRename(apigen.AgentTypeAgy) || NamedOnlyByRename(apigen.AgentTypeClaude) {
		t.Fatal("expected only AGY to be named by a typed /rename alone")
	}
	if got := agentLabel(apigen.AgentTypeAgy); got != "Antigravity" {
		t.Fatalf("agentLabel(AGY) = %q, want Antigravity", got)
	}
	if got := configDirFor("/claude-home", apigen.AgentTypeAgy); got != "/claude-home/.gemini/antigravity-cli" {
		t.Fatalf("configDirFor(AGY) = %q", got)
	}
	shipped := ShippedHarnessCapabilities(apigen.AgentTypeAgy, "not installed")
	if shipped.Harness != apigen.AgentTypeAgy || !shipped.EffortSupported || !shipped.ProbeFailed ||
		!slices.Equal(shipped.Models, AgyModels) || !slices.Equal(shipped.EffortLevels, AgyEffortLevels) {
		t.Fatalf("unexpected shipped AGY capabilities: %+v", shipped)
	}
}

// lastLine is the agy call itself, after the staging of its $HOME.
func lastLine(script string) string { return script[strings.LastIndexByte(script, '\n')+1:] }

func TestAgyCodeAgentStartRunChatAndValidation(t *testing.T) {
	const sid = "11111111-2222-3333-4444-555555555555"

	// Bare interactive Start.
	a := NewAgyCodeAgent().
		SkipPermissions().
		Resume(sid).
		Model("gemini-4-neon").
		Effort("high").
		InitialContext("hello world")
	spec, err := a.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !spec.Interactive {
		t.Fatal("expected interactive LaunchSpec")
	}
	wantStart := "agy --no-server --dangerously-skip-permissions --conversation " + sid +
		" --model 'gemini-4-neon' --effort 'high'" +
		` --settings '{"trustedWorkspaces":['"$QITS_AGY_DIR"']}' -i 'hello world'`
	if lastLine(spec.Script) != wantStart {
		t.Fatalf("Start script =\n%s\nwant:\n%s", spec.Script, wantStart)
	}

	// One-shot Run (default stream-json).
	runSpec, err := NewAgyCodeAgent().
		SkipPermissions().
		Model("gemini-4-carbon").
		Effort("medium").
		Run("fix tests")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if runSpec.Interactive {
		t.Fatal("expected non-interactive Run")
	}
	wantRun := "agy --no-server --output-format stream-json --dangerously-skip-permissions --model 'gemini-4-carbon' --effort 'medium' -p='fix tests'"
	if lastLine(runSpec.Script) != wantRun {
		t.Fatalf("Run script = %q, want %q", runSpec.Script, wantRun)
	}

	// PlainTextOutput Run (used by prompt refinement).
	plainSpec, err := NewAgyCodeAgent().PlainTextOutput().Model("gemini-helium").Run("clean prompt")
	if err != nil {
		t.Fatalf("PlainTextOutput Run: %v", err)
	}
	wantPlain := "agy --no-server --output-format text --model 'gemini-helium' -p='clean prompt'"
	if lastLine(plainSpec.Script) != wantPlain {
		t.Fatalf("Plain Run script = %q, want %q", plainSpec.Script, wantPlain)
	}

	// Headless stream-json Chat.
	chatSpec, err := NewAgyCodeAgent().
		SkipPermissions().
		Resume(sid).
		Model("gemini-4-neon").
		Effort("xhigh").
		Chat()
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if chatSpec.Interactive {
		t.Fatal("expected non-interactive Chat")
	}
	wantChat := "agy --no-server --input-format stream-json --output-format stream-json --dangerously-skip-permissions --conversation " + sid +
		" --model 'gemini-4-neon' --effort 'xhigh' -p=''"
	if lastLine(chatSpec.Script) != wantChat {
		t.Fatalf("Chat script = %q, want %q", chatSpec.Script, wantChat)
	}

	// Fresh interactive Start with Remote Control and an opening prompt omits --remote-control
	// (typed via /remote-control once idle to avoid the fresh -i race, qits-5678).
	rcStartWithPromptSpec, err := NewAgyCodeAgent().
		RemoteControl("session-name").
		SkipPermissions().
		InitialContext("hello world").
		Start()
	if err != nil {
		t.Fatalf("Start with RemoteControl + InitialContext: %v", err)
	}
	wantRCStartWithPrompt := "agy --no-server --dangerously-skip-permissions" +
		` --settings '{"trustedWorkspaces":['"$QITS_AGY_DIR"']}' -i 'hello world'`
	if lastLine(rcStartWithPromptSpec.Script) != wantRCStartWithPrompt {
		t.Fatalf("RC Start (+prompt) script =\n%s\nwant:\n%s", rcStartWithPromptSpec.Script, wantRCStartWithPrompt)
	}

	// Blank interactive Start with Remote Control enabled emits boolean --remote-control.
	rcBlankStartSpec, err := NewAgyCodeAgent().
		RemoteControl("session-name").
		SkipPermissions().
		Start()
	if err != nil {
		t.Fatalf("Blank Start with RemoteControl: %v", err)
	}
	wantRCBlankStart := "agy --no-server --remote-control --dangerously-skip-permissions" +
		` --settings '{"trustedWorkspaces":['"$QITS_AGY_DIR"']}'`
	if lastLine(rcBlankStartSpec.Script) != wantRCBlankStart {
		t.Fatalf("RC Blank Start script =\n%s\nwant:\n%s", rcBlankStartSpec.Script, wantRCBlankStart)
	}

	// Resumed interactive Start with Remote Control + opening prompt keeps boolean --remote-control.
	rcResumedStartSpec, err := NewAgyCodeAgent().
		RemoteControl("session-name").
		Resume(sid).
		SkipPermissions().
		InitialContext("hello world").
		Start()
	if err != nil {
		t.Fatalf("Resumed Start with RemoteControl + InitialContext: %v", err)
	}
	wantRCResumedStart := "agy --no-server --remote-control --dangerously-skip-permissions --conversation " + sid +
		` --settings '{"trustedWorkspaces":['"$QITS_AGY_DIR"']}' -i 'hello world'`
	if lastLine(rcResumedStartSpec.Script) != wantRCResumedStart {
		t.Fatalf("RC Resumed Start script =\n%s\nwant:\n%s", rcResumedStartSpec.Script, wantRCResumedStart)
	}

	// Headless stream-json Chat with Remote Control enabled emits boolean --remote-control.
	rcChatSpec, err := NewAgyCodeAgent().
		RemoteControl("session-name").
		SkipPermissions().
		Chat()
	if err != nil {
		t.Fatalf("Chat with RemoteControl: %v", err)
	}
	wantRCChat := "agy --no-server --remote-control --input-format stream-json --output-format stream-json --dangerously-skip-permissions -p=''"
	if lastLine(rcChatSpec.Script) != wantRCChat {
		t.Fatalf("RC Chat script = %q, want %q", rcChatSpec.Script, wantRCChat)
	}

	// One-shot Run omits --remote-control even if RemoteControl was configured.
	rcRunSpec, err := NewAgyCodeAgent().
		RemoteControl("session-name").
		SkipPermissions().
		Run("fix tests")
	if err != nil {
		t.Fatalf("Run with RemoteControl: %v", err)
	}
	if strings.Contains(rcRunSpec.Script, "--remote-control") {
		t.Fatalf("one-shot Run must not pass --remote-control: %q", rcRunSpec.Script)
	}

	// Render notes: both are rendered.
	noted := NewAgyCodeAgent()
	noted.AppendSystemPrompt("steer me")
	noted.RemoteControl("session-name")
	if len(noted.RenderNotes()) != 0 {
		t.Fatalf("expected no render note, got %v", noted.RenderNotes())
	}

	// Fork & invalid UUID validation.
	if _, err := NewAgyCodeAgent().Resume(sid).Fork("22222222-3333-4444-5555-666666666666").Start(); err == nil {
		t.Fatal("expected fork error")
	}
	if _, err := NewAgyCodeAgent().Resume("not-a-uuid").Chat(); err == nil {
		t.Fatal("expected invalid UUID error")
	}
	if _, err := NewAgyCodeAgent().SessionReporting("http://127.0.0.1:9999/hooks?a='bad'").Start(); err == nil {
		t.Fatal("expected quote rejection in sessionReportingURL")
	}
}

func TestAgyCodeAgentStagesPerLaunchHomeMcpAndHooksWithoutLeakingSecrets(t *testing.T) {
	sharedHome := t.TempDir()
	// Seed shared credential and existing config entry.
	agyShared := filepath.Join(sharedHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyShared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyShared, "antigravity-oauth-token"), []byte("oauth-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgShared := filepath.Join(sharedHome, ".gemini", "config")
	if err := os.MkdirAll(cfgShared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgShared, "config.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	secretVal := "Bearer super-secret-\"quote\"-token"
	a := NewAgyCodeAgent().
		Environment("HOME", sharedHome).
		Environment(QitsEgressProxyEnv, "egress.local:3128").
		Environment(secrets.Token, "tok-123").
		McpServer("qits", HTTPMcpWithHeaders("https://mcp.example/mcp", map[string]string{
			"Authorization": secretVal,
		})).
		McpServer("browser", StdioMcp("qits-browser-mcp")).
		SessionReporting("http://127.0.0.1:13337/hooks/claude-code?commandId=cmd-1").
		ActivityTracking(true).
		SkipPermissions()

	spec, err := a.Chat()
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	// Secret must never appear in the launch script!
	if strings.Contains(spec.Script, "super-secret") {
		t.Fatalf("launch script leaked MCP header secret:\n%s", spec.Script)
	}
	if !strings.Contains(spec.Script, "agy --no-server --input-format stream-json") {
		t.Fatalf("expected --no-server in staged launch:\n%s", spec.Script)
	}
	if spec.Environment[MCPHeaderEnvPrefix+"0"] != secretVal {
		t.Fatalf("expected MCP header in env, got %v", spec.Environment)
	}
	if !strings.Contains(spec.Environment["HTTPS_PROXY"], "egress.local:3128") {
		t.Fatalf("expected egress proxy env, got %v", spec.Environment)
	}

	// Actually execute the prelude by replacing the final `agy ...` invocation with an inspection command!
	lines := strings.Split(spec.Script, "\n")
	lines[len(lines)-1] = `cat "$HOME/.gemini/config/mcp_config.json"; echo "===HOOKS==="; cat "$HOME/.gemini/config/hooks.json"; echo "===TOKEN==="; cat "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"; echo ""; echo "===ENV==="; printenv QITS_MCP_HEADER_0 || true`
	testScript := strings.Join(lines, "\n")

	cmd := exec.Command("bash", "-c", testScript)
	cmd.Env = append(os.Environ(), "HOME="+sharedHome, MCPHeaderEnvPrefix+"0="+secretVal)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("prelude execution failed: %v\n%s", err, out)
	}
	parts := strings.Split(string(out), "\n===HOOKS===\n")
	if len(parts) != 2 {
		t.Fatalf("unexpected output: %s", out)
	}
	var mcpDoc struct {
		McpServers map[string]struct {
			ServerURL string            `json:"serverUrl"`
			Headers   map[string]string `json:"headers"`
			Command   string            `json:"command"`
			Disabled  bool              `json:"disabled"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(parts[0]), &mcpDoc); err != nil {
		t.Fatalf("invalid staged mcp_config.json (%v):\n%s", err, parts[0])
	}
	if mcpDoc.McpServers["qits"].ServerURL != "https://mcp.example/mcp" ||
		mcpDoc.McpServers["qits"].Headers["Authorization"] != secretVal ||
		mcpDoc.McpServers["qits"].Disabled {
		t.Fatalf("unexpected qits MCP config: %+v", mcpDoc.McpServers["qits"])
	}
	if mcpDoc.McpServers["browser"].Command != "qits-browser-mcp" || mcpDoc.McpServers["browser"].Disabled {
		t.Fatalf("unexpected browser MCP config: %+v", mcpDoc.McpServers["browser"])
	}

	rest := strings.Split(parts[1], "\n===TOKEN===\n")
	var hooksDoc map[string]map[string][]map[string]any
	if err := json.Unmarshal([]byte(rest[0]), &hooksDoc); err != nil {
		t.Fatalf("invalid staged hooks.json (%v):\n%s", err, rest[0])
	}
	entry := hooksDoc["qits-session-reporting"]
	if len(entry["SessionStart"]) != 1 || len(entry["PreInvocation"]) != 1 || len(entry["Stop"]) != 1 {
		t.Fatalf("unexpected hooks.json: %+v", hooksDoc)
	}
	tokenAndEnv := strings.Split(rest[1], "\n===ENV===\n")
	if strings.TrimSpace(tokenAndEnv[0]) != "oauth-tok" {
		t.Fatalf("expected symlinked oauth token, got %q", tokenAndEnv[0])
	}
	if strings.TrimSpace(tokenAndEnv[1]) != "" {
		t.Fatalf("expected QITS_MCP_HEADER_0 unset before agy starts, got %q", tokenAndEnv[1])
	}
}

func TestAgyAuthStatusAndCapabilities(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()

	// Capabilities with version + help + models (including spinner CR frames).
	capRunner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			switch {
			case cmd[0] == "agy" && cmd[1] == "--version":
				return ProcessResult{ExitCode: 0, Stdout: "1.6.4\n"}
			case cmd[0] == "agy" && cmd[1] == "--help":
				return ProcessResult{ExitCode: 0, Stdout: "  --effort  Reasoning effort (none|low|medium|high|xhigh|max)\n"}
			case cmd[0] == "agy" && cmd[1] == "models":
				return ProcessResult{
					ExitCode: 0,
					Stdout:   "\r⠋ Fetching...\rgemini-4-neon-high   Gemini Neon (High)\ngemini-4-carbon-low  Gemini Carbon (Low)\n",
				}
			default:
				return ProcessResult{ExitCode: 1}
			}
		},
	}
	caps := NewAgyCodeAgent().Capabilities(capRunner, ws, map[string]string{"HOME": mount})
	if caps.ProbeFailed || caps.HarnessVersion != "1.6.4" || !caps.ModelsEnumerated ||
		!slices.Equal(caps.Models, []string{"gemini-4-neon-high", "gemini-4-carbon-low"}) ||
		!caps.EffortSupported || !slices.Equal(caps.EffortLevels, AgyEffortLevels) {
		t.Fatalf("unexpected AGY capabilities: %+v", caps)
	}

	// Capabilities falls back cleanly to shipped models when `agy models` fails (e.g. not signed in).
	noModelsRunner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			if cmd[0] == "agy" && cmd[1] == "--version" {
				return ProcessResult{ExitCode: 0, Stdout: "1.6.4\n"}
			}
			return ProcessResult{ExitCode: 1}
		},
	}
	fallbackCaps := NewAgyCodeAgent().Capabilities(noModelsRunner, ws, nil)
	if fallbackCaps.ProbeFailed || fallbackCaps.ModelsEnumerated || !slices.Equal(fallbackCaps.Models, AgyModels) {
		t.Fatalf("unexpected fallback capabilities: %+v", fallbackCaps)
	}

	// Missing binary -> ProbeFailed with shipped capabilities.
	failCaps := NewAgyCodeAgent().Capabilities(&fakeRunner{
		fn: func(_ []string, _ string, _ map[string]string) ProcessResult { return ProcessResult{ExitCode: 127} },
	}, ws, nil)
	if !failCaps.ProbeFailed || !slices.Equal(failCaps.Models, AgyModels) {
		t.Fatalf("expected ProbeFailed with shipped models, got %+v", failCaps)
	}
}

func TestAgyStreamJsonChatProtocolAndNormalizer(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	proc := commands.ProcessPipes{StdinPipe: inW, StdoutPipe: outR}

	var mu sync.Mutex
	var emitted []string
	wire := commands.ChatWireFunc(func(line string) {
		mu.Lock()
		emitted = append(emitted, line)
		mu.Unlock()
	})
	sidCh := make(chan string, 1)
	ended := make(chan struct{})

	proto := NewAgyStreamJsonChatProtocol(proc, "cmd-agy-1", func(id string) {
		sidCh <- id
	})
	if proto.Rename("anything") {
		t.Fatal("expected Rename to return false for AGY")
	}
	proto.Start(wire, func() { close(ended) })

	// Capture stdin writes from SendUser.
	stdinCh := make(chan string, 4)
	go func() {
		r := bufio.NewReader(inR)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				stdinCh <- strings.TrimRight(line, "\r\n")
			}
			if err != nil {
				close(stdinCh)
				return
			}
		}
	}()

	proto.SendUser("hello agy")
	select {
	case sent := <-stdinCh:
		want := `{"event":"user","message":{"role":"user","content":"hello agy"}}`
		if sent != want {
			t.Fatalf("stdin line = %q, want %q", sent, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stdin write")
	}

	const convID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	events := []string{
		`{"event":"init","conversation_id":"` + convID + `","init":{"cwd":"/workspace","tools":["run_command"]}}`,
		`{"event":"step_update","step_update":{"conversation_id":"` + convID + `","step_index":1,"state":"ACTIVE","step_type":"agent_response","thinking_delta":"Plan ","text_delta":"Hel"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"` + convID + `","step_index":1,"state":"DONE","step_type":"agent_response","thinking_delta":"done","text_delta":"lo!"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"` + convID + `","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"go test"}}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"` + convID + `","step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"go test"},"output":"PASS"}}}`,
		`{"event":"result","result":{"conversation_id":"` + convID + `","status":"SUCCESS","response":"Hello!","duration_seconds":1.5,"num_turns":1}}`,
		`{"event":"result","result":{"conversation_id":"` + convID + `","status":"ERROR","error":"quota exceeded"}}`,
	}
	for _, ev := range events {
		_, _ = io.WriteString(outW, ev+"\n")
	}
	_ = outW.Close()
	_ = proto.Close()

	select {
	case sid := <-sidCh:
		if sid != convID {
			t.Fatalf("reported sessionId = %q, want %q", sid, convID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onSessionID")
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onEnd")
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(emitted, "\n")
	for _, want := range []string{
		`{"type":"user","text":"hello agy"}`,
		`"type":"system","subtype":"init","session_id":"` + convID + `"`,
		`"thinking":"Plan done"`,
		`"text":"Hello!"`,
		`"type":"tool_use","id":"agy-step-2","name":"run_command"`,
		`"type":"tool_result","tool_use_id":"agy-step-2","content":"PASS"`,
		`"type":"result","subtype":"success","is_error":false`,
		`"type":"result","subtype":"error","is_error":true,"result":"quota exceeded"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected normalized envelope %q in:\n%s", want, joined)
		}
	}
}

func TestAgyTranscriptNormalizationSweepAndLiveTail(t *testing.T) {
	mount := t.TempDir()
	const sid = "3adc8836-3858-4148-8ec1-8172d76fd405"
	agyAgent := NewAgyCodeAgent()
	rel := agyAgent.TranscriptPath(ContainerCwd, sid)
	if rel != filepath.Join("brain", sid, ".system_generated", "logs", "transcript.jsonl") {
		t.Fatalf("unexpected TranscriptPath: %q", rel)
	}

	fullPath := filepath.Join(configDirFor(mount, apigen.AgentTypeAgy), rel)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-20T19:00:00Z","content":"internal prompt"}`,
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-20T19:00:01Z","content":"<USER_REQUEST>\nFix the bug\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-20T19:00:02Z","model":"gemini-4-neon-high","thinking":"Inspect file","content":"Reading file now.","tool_calls":[{"name":"read_file","args":{"Path":"\"/workspace/main.go\""}}]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-20T19:00:03Z","exit_code":0,"content":"package main"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-20T19:00:04Z","content":"Done!"}`,
	}
	if err := os.WriteFile(fullPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !TranscriptExists(mount, apigen.AgentTypeAgy, sid) {
		t.Fatal("expected TranscriptExists(AGY) to be true")
	}

	store := commands.NewCommandStore()
	logSvc := commands.NewCommandLogService(store, nil)
	sessStore := NewAgentSessionStore(10)
	tsSvc := NewAgentTranscriptService(store, logSvc, sessStore, mount, nil)

	cmdID := "cmd-agy-transcript"
	cmd := commands.NewRunningCommand(cmdID, apigen.CommandKindChat, "main", "abc", "", "Antigravity", "", false, apigen.AgentTypeAgy.String(), "epic.chat", "", time.Now().UTC())
	cmd = cmd.WithSession(commands.AgentSessionRef{SessionID: sid, Source: apigen.AgentSessionSourceReported, RecordedAt: time.Now().UTC()})
	store.Put(cmd)

	// Test live tail first.
	tail := NewAgentTranscriptTailService(tsSvc, logSvc, time.Hour)
	tail.StartTail(cmdID, apigen.AgentTypeAgy)
	tail.PollNow(cmdID)
	drained := tail.StopAndDrain(cmdID)
	if drained != int64(len(lines)) {
		t.Fatalf("expected %d raw lines tailed, got %d", len(lines), drained)
	}
	tailed := logSvc.Log(cmdID, apigen.LogSeverity{}, apigen.LogChannelTranscript)
	if len(tailed) != 6 {
		t.Fatalf("expected 6 normalized envelopes from live tail, got %d", len(tailed))
	}

	// Test exit sweep and session stats (3 conversation turns: 1 user + 2 assistant text).
	tsSvc.OnCommandExit(cmdID)
	swept := logSvc.Log(cmdID, apigen.LogSeverity{}, apigen.LogChannelTranscript)
	if len(swept) != 6 {
		t.Fatalf("expected 6 normalized envelopes from sweep, got %d", len(swept))
	}
	var all []string
	for _, l := range swept {
		all = append(all, l.Content)
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{
		`"text":"Fix the bug"`,
		`"thinking":"Inspect file"`,
		`"text":"Reading file now."`,
		`"type":"tool_use","id":"agy-step-2-0","name":"read_file","input":{"Path":"/workspace/main.go"}`,
		`"type":"tool_result","tool_use_id":"agy-step-2-0","content":"package main"`,
		`"text":"Done!"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in swept transcript:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "internal prompt") {
		t.Fatalf("SYSTEM_MESSAGE must be omitted from normalized transcript:\n%s", joined)
	}

	stats := sessStore.FindBySessionIDs([]string{sid})
	if len(stats) != 1 || stats[0].MessageCount != 3 {
		t.Fatalf("expected MessageCount=3, got %+v", stats)
	}
	if stats[0].FirstTimestamp.IsZero() {
		t.Fatal("expected FirstTimestamp parsed from created_at")
	}
}

func TestLaunchServiceAgyLoginChatInteractiveAndPinning(t *testing.T) {
	mount := t.TempDir()
	signInAgy(t, mount)
	ws := t.TempDir()
	runner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			return ProcessResult{ExitCode: 0}
		},
	}
	fakeCmds := newFakeAgentCommands()
	doc, err := ParseAgentConfigurationDocument(`{
		"version": 2,
		"surfaces": [{
			"surface": "workspace.chat",
			"harness": "AGY",
			"model": "gemini-4-neon",
			"effort": "high",
			"permissionMode": "SKIP_PERMISSIONS",
			"activityTracking": true
		}]
	}`, "test")
	if err != nil {
		t.Fatal(err)
	}
	defaults := fakeDefaults{
		agentType: apigen.AgentTypeAgy,
		configs:   NewAgentSurfaceConfigurations(doc),
	}
	mcp := fakeMcpServers{
		servers: []ScopedMcp{
			{Key: QitsMCPKey, URL: "https://qits.local/mcp", Headers: map[string]string{"Authorization": "Bearer tok"}},
		},
		local: []LocalMcp{{Key: "browser", Command: "qits-browser-mcp"}},
	}
	svc := NewAgentLaunchService(fakeCmds, NewAgentAuthStatus(runner, mount, ws), nil, nil, defaults, mcp, nil, mount, 13337, "")

	// Login terminal.
	loginSpec := svc.RenderLogin(apigen.AgentTypeAgy)
	if loginSpec.Script != "exec agy login" || loginSpec.Environment["HOME"] != mount {
		t.Fatalf("unexpected AGY RenderLogin: %+v", loginSpec)
	}
	loginCmd, err := svc.LaunchLogin(apigen.AgentTypeAgy)
	if err != nil || loginCmd.ActionName != "Antigravity sign-in" {
		t.Fatalf("unexpected AGY LaunchLogin: cmd=%+v err=%v", loginCmd, err)
	}

	// Fresh PinSession does NOT pin a synthetic UUID for AGY.
	pinned, err := svc.PinSession("", false, apigen.AgentTypeAgy)
	if err != nil || pinned.Ref != nil {
		t.Fatalf("expected nil Ref for fresh AGY session, got %+v err=%v", pinned, err)
	}

	// RenderedChat carries HOME=mount, effort, model, qits + local MCP servers.
	rendered, err := svc.RenderedChat(AgentMcpScopeRepository, apigen.AgentSurfaceWorkspaceChat, pinned, apigen.AgentTypeAgy, nil, "")
	if err != nil {
		t.Fatalf("RenderedChat: %v", err)
	}
	if rendered.Spec.Environment["HOME"] != mount {
		t.Fatalf("expected HOME=%s, got %v", mount, rendered.Spec.Environment)
	}
	if rendered.Record.Harness != apigen.AgentTypeAgy || rendered.Record.Effort != "high" || rendered.Record.Model != "gemini-4-neon" {
		t.Fatalf("unexpected AGY launch record: %+v", rendered.Record)
	}
	if len(rendered.Record.McpServers) != 2 {
		t.Fatalf("expected 2 MCP servers (qits + browser), got %+v", rendered.Record.McpServers)
	}
	if !strings.Contains(rendered.Spec.Script, "--effort 'high'") || !strings.Contains(rendered.Spec.Script, "--model 'gemini-4-neon'") {
		t.Fatalf("expected model and effort in script:\n%s", rendered.Spec.Script)
	}

	// LaunchChat wires AgyStreamJsonChatProtocol.
	chatCmd, err := svc.LaunchChat(AgentLaunchRequest{
		Scope:     AgentMcpScopeRepository,
		Surface:   apigen.AgentSurfaceWorkspaceChat,
		AgentType: apigen.AgentTypeAgy,
	})
	if err != nil || chatCmd.ActionName != "Antigravity" {
		t.Fatalf("unexpected LaunchChat: cmd=%+v err=%v", chatCmd, err)
	}
	factory := fakeCmds.factories[chatCmd.ID]
	if factory == nil {
		t.Fatal("expected AGY chat protocol factory")
	}
	proto := factory(commands.ProcessPipes{}, chatCmd.ID)
	if _, ok := proto.(*AgyStreamJsonChatProtocol); !ok {
		t.Fatalf("expected *AgyStreamJsonChatProtocol, got %T", proto)
	}

	// Fork is rejected for AGY.
	const existingID = "aaaaaaaa-1111-2222-3333-444444444444"
	fakeCmds.ownsSession[existingID] = true
	if _, err := svc.PinSession(existingID, true, apigen.AgentTypeAgy); err == nil {
		t.Fatal("expected fork rejected for AGY")
	}
}

func TestLaunchServiceAgyRemoteControlAcrossModes(t *testing.T) {
	mount := t.TempDir()
	signInAgy(t, mount)
	ws := t.TempDir()
	runner := &fakeRunner{
		fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
			return ProcessResult{ExitCode: 0}
		},
	}
	doc, err := ParseAgentConfigurationDocument(`{
		"version": 2,
		"surfaces": [
			{
				"surface": "workspace.chat",
				"harness": "AGY",
				"remoteControl": true,
				"permissionMode": "SKIP_PERMISSIONS",
				"activityTracking": true
			},
			{
				"surface": "workspace.agent",
				"harness": "AGY",
				"remoteControl": false,
				"permissionMode": "SKIP_PERMISSIONS",
				"activityTracking": true
			},
			{
				"surface": "epic.autonomous",
				"harness": "AGY",
				"remoteControl": true,
				"permissionMode": "SKIP_PERMISSIONS",
				"activityTracking": true
			}
		]
	}`, "test")
	if err != nil {
		t.Fatal(err)
	}
	defaults := fakeDefaults{
		agentType: apigen.AgentTypeAgy,
		configs:   NewAgentSurfaceConfigurations(doc),
	}
	fakeCmds := newFakeAgentCommands()
	svc := NewAgentLaunchService(fakeCmds, NewAgentAuthStatus(runner, mount, ws), nil, nil, defaults, nil, nil, mount, 13337, "")

	assertRC := func(t *testing.T, script, launchRecord string, wantRC bool) {
		t.Helper()
		hasFlag := strings.Contains(script, " --remote-control")
		if hasFlag != wantRC {
			t.Fatalf("script %q: has --remote-control=%v, want %v", script, hasFlag, wantRC)
		}
		if strings.Contains(script, "--remote-control '") {
			t.Fatalf("AGY --remote-control must be boolean with no name value: %q", script)
		}
		var rec AgentLaunchRecord
		if err := json.Unmarshal([]byte(launchRecord), &rec); err != nil {
			t.Fatalf("unmarshal launch record: %v", err)
		}
		if rec.RemoteControl != wantRC {
			t.Fatalf("record.RemoteControl = %v, want %v", rec.RemoteControl, wantRC)
		}
		if rec.RemoteControlName != "" {
			t.Fatalf("record.RemoteControlName = %q, want empty for AGY", rec.RemoteControlName)
		}
		for _, note := range rec.Notes {
			if strings.Contains(strings.ToLower(note), "remote control") {
				t.Fatalf("unexpected remote control render note: %q", note)
			}
		}
	}

	t.Run("interactive with surface remoteControl on", func(t *testing.T) {
		if _, err := svc.LaunchInteractive(AgentLaunchRequest{
			Scope:     AgentMcpScopeRepository,
			Surface:   apigen.AgentSurfaceWorkspaceChat,
			AgentType: apigen.AgentTypeAgy,
		}); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedAgents[len(fakeCmds.launchedAgents)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, true)
	})

	t.Run("interactive with surface remoteControl off", func(t *testing.T) {
		if _, err := svc.LaunchInteractive(AgentLaunchRequest{
			Scope:     AgentMcpScopeRepository,
			Surface:   apigen.AgentSurfaceWorkspaceAgent,
			AgentType: apigen.AgentTypeAgy,
		}); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedAgents[len(fakeCmds.launchedAgents)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, false)
	})

	t.Run("interactive ad-hoc overrides surface remoteControl off", func(t *testing.T) {
		if _, err := svc.LaunchInteractive(AgentLaunchRequest{
			Scope:      AgentMcpScopeRepository,
			Surface:    apigen.AgentSurfaceWorkspaceAgent,
			AgentType:  apigen.AgentTypeAgy,
			PersonLed:  true,
			PersonName: "amber-newt",
		}); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedAgents[len(fakeCmds.launchedAgents)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, true)
	})

	t.Run("chat with surface remoteControl on", func(t *testing.T) {
		if _, err := svc.LaunchChat(AgentLaunchRequest{
			Scope:     AgentMcpScopeRepository,
			Surface:   apigen.AgentSurfaceWorkspaceChat,
			AgentType: apigen.AgentTypeAgy,
		}); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedChats[len(fakeCmds.launchedChats)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, true)
	})

	t.Run("chat with surface remoteControl off", func(t *testing.T) {
		if _, err := svc.LaunchChat(AgentLaunchRequest{
			Scope:     AgentMcpScopeRepository,
			Surface:   apigen.AgentSurfaceWorkspaceAgent,
			AgentType: apigen.AgentTypeAgy,
		}); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedChats[len(fakeCmds.launchedChats)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, false)
	})

	t.Run("chat ad-hoc overrides surface remoteControl off", func(t *testing.T) {
		if _, err := svc.LaunchChat(AgentLaunchRequest{
			Scope:      AgentMcpScopeRepository,
			Surface:    apigen.AgentSurfaceWorkspaceAgent,
			AgentType:  apigen.AgentTypeAgy,
			PersonLed:  true,
			PersonName: "amber-newt",
		}); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedChats[len(fakeCmds.launchedChats)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, true)
	})

	t.Run("autonomous with surface remoteControl on", func(t *testing.T) {
		if _, err := svc.LaunchAutonomous("agy-auto"); err != nil {
			t.Fatal(err)
		}
		last := fakeCmds.launchedChats[len(fakeCmds.launchedChats)-1]
		assertRC(t, last.script, last.meta.LaunchRecord, true)
	})
}

func TestAgyLoginHeldByEgressBlocksLaunchLogin(t *testing.T) {
	mount := t.TempDir()
	ws := t.TempDir()
	agyDir := filepath.Join(mount, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "antigravity-oauth-token"),
		[]byte(`{"auth_method":"consumer","token":{"access_token":"qits-egress-placeholder","refresh_token":"qits-egress-placeholder"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !AgyLoginHeldByEgress(mount) {
		t.Fatal("expected AgyLoginHeldByEgress to return true")
	}
	svc := NewAgentLaunchService(newFakeAgentCommands(), NewAgentAuthStatus(nil, mount, ws), nil, nil, nil, nil, nil, mount, 13337, "")
	_, err := svc.LaunchLogin(apigen.AgentTypeAgy)
	if _, ok := err.(*AgyLoginHeldByEgressError); !ok {
		t.Fatalf("expected *AgyLoginHeldByEgressError, got %v", err)
	}
}

// The SessionStart hook is run as Antigravity runs it: its command by sh -c in the folder of
// hooks.json, with the session's $HOME.
func TestAgySessionStartInjectsTheSteeringText(t *testing.T) {
	text := "Keep to the ticket's scope.\n\"Quote\" $HOME `id` \\n %s\n" + strings.Repeat("long ", 20000) + "\nend ü"
	reported := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reported <- string(body)
	}))
	defer server.Close()
	const payload = `{"conversationId":"c","hookEventName":"SessionStart"}`

	for name, c := range map[string]struct {
		text, url, want string
	}{
		"text alone":         {text: text, want: text},
		"text and reporting": {text: text, url: server.URL, want: text},
		"reporting alone":    {url: server.URL},
	} {
		t.Run(name, func(t *testing.T) {
			a := NewAgyCodeAgent()
			a.AppendSystemPrompt(c.text).SessionReporting(c.url).ActivityTracking(true)
			spec, err := a.Start()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(strings.Join(a.RenderNotes(), " "), "steering") {
				t.Fatalf("notes %v", a.RenderNotes())
			}
			var hooks []string
			for _, entry := range agyHooks(t, spec.Script) {
				for _, hook := range entry["SessionStart"] {
					hooks = append(hooks, hook["command"].(string))
				}
			}
			if len(hooks) != 1 {
				t.Fatalf("SessionStart hooks %q", hooks)
			}
			out := inAgyHome(t, spec.Script, "sh -c "+shellQuote(hooks[0]), payload)
			var answer struct {
				InjectSteps []struct {
					SystemMessage struct{ SystemMessage string }
				}
			}
			if err := json.Unmarshal(out, &answer); err != nil {
				t.Fatalf("%v: %.200s", err, out)
			}
			got := ""
			if len(answer.InjectSteps) == 1 {
				got = answer.InjectSteps[0].SystemMessage.SystemMessage
			}
			if got != c.want {
				t.Errorf("injected %.100q, want %.100q", got, c.want)
			}
			if c.url != "" {
				select {
				case body := <-reported:
					if body != payload {
						t.Errorf("reported %q", body)
					}
				default:
					t.Error("the session start was not reported")
				}
			}
		})
	}
}

// agySettings is the --settings object of a rendered agy launch; nil when it has none.
func agySettings(t *testing.T, spec LaunchSpec) map[string]any {
	t.Helper()
	lines := strings.Split(spec.Script, "\n")
	last := lines[len(lines)-1]
	if strings.Count(last, " --settings ") > 1 {
		t.Fatalf("agy takes one --settings: %s", last)
	}
	_, rest, found := strings.Cut(last, " --settings '")
	if !found {
		return nil
	}
	rest = strings.Replace(rest, `'"$QITS_AGY_DIR"'`, `"DIR"`, 1)
	var settings map[string]any
	if err := json.NewDecoder(strings.NewReader(strings.ReplaceAll(rest, `'\''`, "'"))).Decode(&settings); err != nil {
		t.Fatalf("%v: %s", err, rest)
	}
	return settings
}

func TestAgyRendersAllowedToolsAsPermissionRules(t *testing.T) {
	configured := func() CodingAgent {
		return NewAgyCodeAgent().
			McpServer("qits", HTTPMcpWithHeaders("https://mcp.example/mcp", nil)).
			McpServer("a", StdioMcp("a")).McpServer("a__b", StdioMcp("b")).
			AllowedTools(QitsPreApprovedTools).
			AllowedTools([]string{"mcp__a__read-it", "mcp__a__b__run", "mcp__a__b", "mcp__qits__*", "mcp__qits__work_*", "mcp__gone__x", "Bash"})
	}
	for name, render := range map[string]func(CodingAgent) (LaunchSpec, error){
		"start": CodingAgent.Start,
		"chat":  CodingAgent.Chat,
		"run":   func(a CodingAgent) (LaunchSpec, error) { return a.Run("hi") },
	} {
		a := configured()
		spec, err := render(a)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(agySettings(t, spec)["permissions"])
		if string(got) != `{"allow":["mcp(qits/*)","mcp(a/read-it)","mcp(a__b/run)","mcp(a__b/*)"]}` {
			t.Errorf("%s: %s", name, got)
		}
		if notes := a.RenderNotes(); len(notes) != 1 || !strings.HasSuffix(notes[0], ": mcp__qits__work_*, mcp__gone__x, Bash") {
			t.Errorf("%s: %q", name, notes)
		}
	}
	if spec, _ := NewAgyCodeAgent().Chat(); agySettings(t, spec) != nil {
		t.Errorf("settings without a key: %s", spec.Script)
	}
}

func TestLaunchServicePreApprovesTheQitsAndLocalToolsForAgy(t *testing.T) {
	mount := t.TempDir()
	defaults := fakeDefaults{agentType: apigen.AgentTypeAgy, configs: NewAgentSurfaceConfigurations(nil)}
	mcp := fakeMcpServers{
		servers: []ScopedMcp{{Key: QitsMCPKey, URL: "https://qits.local/mcp", Headers: map[string]string{"Authorization": "Bearer tok"}}},
		local:   []LocalMcp{{Key: "browser", Command: "qits-browser-mcp", AllowedTools: []string{"mcp__browser__*"}}},
	}
	svc := NewAgentLaunchService(newFakeAgentCommands(), NewAgentAuthStatus(&fakeRunner{}, mount, mount), nil, nil, defaults, mcp, nil, mount, 13337, "")
	rendered, err := svc.RenderedChat(AgentMcpScopeRepository, apigen.AgentSurfaceWorkspaceChat, PinnedSession{}, apigen.AgentTypeAgy, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(agySettings(t, rendered.Spec)); string(got) != `{"permissions":{"allow":["mcp(qits/*)","mcp(browser/*)"]}}` {
		t.Fatalf("%s", got)
	}
}

func TestAgyShowsTheWorkItemsInItsStatusLine(t *testing.T) {
	a := NewAgyCodeAgent().WorkLinks(true, []string{"qits"}, "example.org")
	spec, err := a.Start()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(agySettings(t, spec)); string(got) !=
		`{"statusLine":{"command":"qits agents claude statusline work-items","stack_with_default":true,"type":"command"},"trustedWorkspaces":["DIR"]}` {
		t.Errorf("%s", got)
	}
	if notes := a.RenderNotes(); len(notes) != 1 || !strings.Contains(notes[0], "status line only") {
		t.Errorf("%q", notes)
	}
	for name, spec := range map[string]func() (LaunchSpec, error){
		"chat":     NewAgyCodeAgent().WorkLinks(true, []string{"qits"}, "example.org").Chat,
		"run":      func() (LaunchSpec, error) { return NewAgyCodeAgent().WorkLinks(true, nil, "").Run("hi") },
		"no links": NewAgyCodeAgent().WorkLinks(false, []string{"qits"}, "example.org").Chat,
	} {
		if spec, err := spec(); err != nil || agySettings(t, spec) != nil {
			t.Errorf("%s: %s %v", name, spec.Script, err)
		}
	}
}

// A terminal of agy asks whether to trust a folder that its settings do not name exactly.
func TestAnAgyTerminalTrustsItsOwnFolder(t *testing.T) {
	bin, dir := t.TempDir(), filepath.Join(t.TempDir(), `it's a "folder" $HOME`)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = --settings ] && printf '%s' \"$2\"; shift; done\n"
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	spec, err := NewAgyCodeAgent().McpServer("qits", HTTPMcpWithHeaders("https://mcp.example/mcp", map[string]string{"A": "b"})).Start()
	if err != nil {
		t.Fatal(err)
	}
	run := exec.Command("bash", "-c", spec.Script)
	run.Dir, run.Env = dir, append(os.Environ(), "PWD="+dir, "HOME="+t.TempDir(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := run.Output()
	var settings struct{ TrustedWorkspaces []string }
	if err != nil || json.Unmarshal(out, &settings) != nil || len(settings.TrustedWorkspaces) != 1 || settings.TrustedWorkspaces[0] != dir {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestAgyChecksTheFilesItEdits(t *testing.T) {
	for name, c := range map[string]struct {
		disabled []string
		report   string
	}{
		"both":     {nil, "qits-edit-check report go typescript"},
		"go off":   {[]string{"gopls-lsp@claude-plugins-official"}, "qits-edit-check report typescript"},
		"both off": {[]string{"gopls-lsp@claude-plugins-official", "typescript-lsp@claude-plugins-official"}, ""},
	} {
		spec, err := NewAgyCodeAgent().DisabledPlugins(c.disabled).Run("hi")
		if err != nil {
			t.Fatal(err)
		}
		if on := strings.Contains(spec.Script, "qits-edit-check"); on != (c.report != "") {
			t.Errorf("%s: %s", name, spec.Script)
		}
		if c.report != "" && (!strings.Contains(spec.Script, `"command":"`+c.report+`"`) ||
			!strings.Contains(spec.Script, `"matcher":"write_file|edit_file","hooks":[{"type":"command","command":"qits-edit-check note"`)) {
			t.Errorf("%s: %s", name, spec.Script)
		}
	}
}

func TestAgyAgentIDValidation(t *testing.T) {
	for _, bad := range []string{"../escape", "a/b", "has space", "-leading", "dot.name"} {
		if _, err := NewAgyCodeAgent().AgentID(bad).Start(); err == nil {
			t.Fatalf("expected invalid agent id %q to be rejected", bad)
		}
	}
	if _, err := NewAgyCodeAgent().AgentID("01a2a3c0-6e62-7739-a1e2-db63a84706dc").Start(); err != nil {
		t.Fatalf("expected valid UUID agent id to succeed: %v", err)
	}
}

func TestAgyPerAgentStateIsolationAndSharedAssets(t *testing.T) {
	sharedHome := t.TempDir()
	sharedAgy := filepath.Join(sharedHome, ".gemini", "antigravity-cli")
	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(sharedAgy, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Seed shared node-level assets.
	writeFile("antigravity-oauth-token", "legacy-token")
	writeFile("bin/tool", "bin-tool")
	writeFile("builtin/skill.md", "builtin-skill")
	writeFile("settings.json", `{"theme":"dark"}`)
	writeFile("telemetry_force_disabled", "1")
	writeFile("media_cas/blob1", "blob-data")
	writeFile("cache/onboarding.json", `{"onboardingComplete":true}`)
	writeFile("cache/marketplaces/m1.json", `{}`)
	writeFile("cache/default_project_id.txt", "proj-1")
	// Seed shared legacy conversation state that MUST NOT leak into fresh per-agent dirs.
	writeFile("conversations/other-conv.pb", "other-pb")
	writeFile("conversation_summaries.db", "shared-db")
	writeFile("cache/conversation_metadata.json", `{"other":true}`)

	runPrelude := func(agentID, body string) string {
		t.Helper()
		spec, err := NewAgyCodeAgent().AgentID(agentID).SkipPermissions().Chat()
		if err != nil {
			t.Fatalf("Chat(%s): %v", agentID, err)
		}
		lines := strings.Split(spec.Script, "\n")
		lines[len(lines)-1] = body
		cmd := exec.Command("bash", "-c", strings.Join(lines, "\n"))
		cmd.Env = append(os.Environ(), "HOME="+sharedHome)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("prelude(%s) failed: %v\n%s", agentID, err, out)
		}
		return string(out)
	}

	// Agent A writes its own conversation, brain, summaries DB, and Remote Control log.
	runPrelude("agent-a", `
		set -e
		mkdir -p "$HOME/.gemini/antigravity-cli/conversations" "$HOME/.gemini/antigravity-cli/brain/sess-a"
		printf 'conv-a' > "$HOME/.gemini/antigravity-cli/conversations/sess-a.pb"
		printf 'brain-a' > "$HOME/.gemini/antigravity-cli/brain/sess-a/note.txt"
		printf 'db-a' > "$HOME/.gemini/antigravity-cli/conversation_summaries.db"
		printf 'meta-a' > "$HOME/.gemini/antigravity-cli/cache/conversation_metadata.json"
		printf 'rc-log-a\n' > "$HOME/.gemini/antigravity-cli/log/cli-qits-cmd-a.log"
	`)

	// Agent B runs on the same sharedHome and inspects what it can see.
	outB := runPrelude("agent-b", `
		set -e
		[ ! -e "$HOME/.gemini/antigravity-cli/conversations/sess-a.pb" ]
		[ ! -e "$HOME/.gemini/antigravity-cli/conversations/other-conv.pb" ]
		[ ! -e "$HOME/.gemini/antigravity-cli/brain/sess-a" ]
		[ ! -e "$HOME/.gemini/antigravity-cli/conversation_summaries.db" ]
		[ ! -e "$HOME/.gemini/antigravity-cli/cache/conversation_metadata.json" ]
		printf 'tok=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/antigravity-oauth-token")"
		printf 'bin=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/bin/tool")"
		printf 'builtin=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/builtin/skill.md")"
		printf 'settings=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/settings.json")"
		printf 'telemetry=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/telemetry_force_disabled")"
		printf 'media=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/media_cas/blob1")"
		printf 'onboard=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/cache/onboarding.json")"
		printf 'proj=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/cache/default_project_id.txt")"
		printf 'log=%s\n' "$(cat "$HOME/.gemini/antigravity-cli/log/cli-qits-cmd-a.log")"
	`)
	for _, want := range []string{
		"tok=legacy-token",
		"bin=bin-tool",
		"builtin=builtin-skill",
		`settings={"theme":"dark"}`,
		"telemetry=1",
		"media=blob-data",
		`onboard={"onboardingComplete":true}`,
		"proj=proj-1",
		"log=rc-log-a",
	} {
		if !strings.Contains(outB, want) {
			t.Fatalf("missing %q in agent-b output:\n%s", want, outB)
		}
	}

	// Switching from legacy token to unified token removes the stale symlink on next launch.
	if err := os.Remove(filepath.Join(sharedAgy, "antigravity-oauth-token")); err != nil {
		t.Fatal(err)
	}
	writeFile("antigravity-oauth-token-unified", "unified-token")
	writeFile("antigravity-oauth-token-unified-session", "unified-session")
	runPrelude("agent-a", `
		set -e
		[ ! -e "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" ]
		[ ! -L "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" ]
		[ "$(cat "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified")" = "unified-token" ]
		[ "$(cat "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified-session")" = "unified-session" ]
		# Agent A's own state persisted across relaunch.
		[ "$(cat "$HOME/.gemini/antigravity-cli/conversations/sess-a.pb")" = "conv-a" ]
	`)
}

func TestAgyLegacyResumeMigrationCopiesOnlyResumedSession(t *testing.T) {
	sharedHome := t.TempDir()
	sharedAgy := filepath.Join(sharedHome, ".gemini", "antigravity-cli")
	const targetSID = "11111111-2222-4333-8444-555555555555"
	const otherSID = "99999999-8888-4777-8666-555555555555"

	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(sharedAgy, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("conversations/"+targetSID+".pb", "target-pb-v1")
	writeFile("brain/"+targetSID+"/.system_generated/logs/transcript.jsonl", "{\"t\":1}\n")
	writeFile("annotations/"+targetSID+".pbtxt", `title:"desk"`)
	writeFile("conversations/"+otherSID+".pb", "other-pb")
	writeFile("brain/"+otherSID+"/.system_generated/logs/transcript.jsonl", "{\"other\":1}\n")
	writeFile("annotations/"+otherSID+".pbtxt", `title:"other"`)

	runResume := func(body string) {
		t.Helper()
		spec, err := NewAgyCodeAgent().AgentID("desk-agent").Resume(targetSID).SkipPermissions().Chat()
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		lines := strings.Split(spec.Script, "\n")
		lines[len(lines)-1] = body
		cmd := exec.Command("bash", "-c", strings.Join(lines, "\n"))
		cmd.Env = append(os.Environ(), "HOME="+sharedHome)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("resume prelude failed: %v\n%s", err, out)
		}
	}

	// First resume migrates only targetSID and leaves legacy files intact.
	runResume(`
		set -e
		[ "$(cat "$HOME/.gemini/antigravity-cli/conversations/` + targetSID + `.pb")" = "target-pb-v1" ]
		[ "$(cat "$HOME/.gemini/antigravity-cli/brain/` + targetSID + `/.system_generated/logs/transcript.jsonl")" = '{"t":1}' ]
		[ "$(cat "$HOME/.gemini/antigravity-cli/annotations/` + targetSID + `.pbtxt")" = 'title:"desk"' ]
		[ ! -e "$HOME/.gemini/antigravity-cli/conversations/` + otherSID + `.pb" ]
		[ ! -e "$HOME/.gemini/antigravity-cli/brain/` + otherSID + `" ]
		[ ! -e "$HOME/.gemini/antigravity-cli/annotations/` + otherSID + `.pbtxt" ]
		# Simulate agent advancing its isolated copy.
		printf 'target-pb-v2' > "$HOME/.gemini/antigravity-cli/conversations/` + targetSID + `.pb"
	`)

	// Legacy files remain untouched (non-destructive for safe rollback).
	legacyPB, err := os.ReadFile(filepath.Join(sharedAgy, "conversations", targetSID+".pb"))
	if err != nil || string(legacyPB) != "target-pb-v1" {
		t.Fatalf("legacy pb altered: %q err=%v", string(legacyPB), err)
	}

	// Second resume does NOT overwrite the already-migrated copy.
	runResume(`
		set -e
		[ "$(cat "$HOME/.gemini/antigravity-cli/conversations/` + targetSID + `.pb")" = "target-pb-v2" ]
	`)
}

func TestTranscriptExistsForAgentChecksIsolatedFirstThenLegacy(t *testing.T) {
	mount := t.TempDir()
	const isolatedSID = "11111111-1111-4111-8111-111111111111"
	const legacySID = "22222222-2222-4222-8222-222222222222"

	isoPath := filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-1", "brain", isolatedSID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(isoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(isoPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(mount, ".gemini", "antigravity-cli", "brain", legacySID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !TranscriptExistsForAgent(mount, "agent-1", apigen.AgentTypeAgy, isolatedSID) {
		t.Fatal("expected isolated transcript to be found for agent-1")
	}
	if TranscriptExistsForAgent(mount, "agent-2", apigen.AgentTypeAgy, isolatedSID) {
		t.Fatal("agent-2 must not see agent-1's isolated transcript")
	}
	if !TranscriptExistsForAgent(mount, "agent-2", apigen.AgentTypeAgy, legacySID) {
		t.Fatal("expected legacy fallback to find legacySID")
	}
}

func TestAgyTranscriptPathIsolatedAndLegacy(t *testing.T) {
	mount := t.TempDir()
	const isolatedSID = "11111111-1111-4111-8111-111111111111"
	const legacySID = "22222222-2222-4222-8222-222222222222"
	const missingSID = "33333333-3333-4333-8333-333333333333"

	isoPath := filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-1", "brain", isolatedSID, ".system_generated", "logs", "transcript.jsonl")
	legacyForIso := filepath.Join(mount, ".gemini", "antigravity-cli", "brain", isolatedSID, ".system_generated", "logs", "transcript.jsonl")
	legacyPath := filepath.Join(mount, ".gemini", "antigravity-cli", "brain", legacySID, ".system_generated", "logs", "transcript.jsonl")
	for _, p := range []string{isoPath, legacyForIso, legacyPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if got := AgyTranscriptPath(mount, "agent-1", isolatedSID); got != isoPath {
		t.Fatalf("both exist: got %q, want %q", got, isoPath)
	}
	if got := AgyTranscriptPath(mount, "agent-2", legacySID); got != legacyPath {
		t.Fatalf("legacy only: got %q, want %q", got, legacyPath)
	}
	wantMissingIso := filepath.Join(mount, ".gemini", "antigravity-cli", "agents", "agent-1", "brain", missingSID, ".system_generated", "logs", "transcript.jsonl")
	if got := AgyTranscriptPath(mount, "agent-1", missingSID); got != wantMissingIso {
		t.Fatalf("missing with valid agentID: got %q, want %q", got, wantMissingIso)
	}
	wantMissingLegacy := filepath.Join(mount, ".gemini", "antigravity-cli", "brain", missingSID, ".system_generated", "logs", "transcript.jsonl")
	if got := AgyTranscriptPath(mount, "", missingSID); got != wantMissingLegacy {
		t.Fatalf("missing without agentID: got %q, want %q", got, wantMissingLegacy)
	}
	for _, bad := range []struct{ m, a, s string }{
		{"", "agent-1", isolatedSID},
		{"   ", "agent-1", isolatedSID},
		{mount, "agent-1", ""},
		{mount, "agent-1", "../escape"},
		{mount, "agent-1", "a/b"},
		{mount, "agent-1", ".."},
		{mount, "agent-1", "."},
	} {
		if got := AgyTranscriptPath(bad.m, bad.a, bad.s); got != "" {
			t.Fatalf("invalid (%q,%q,%q): got %q, want empty", bad.m, bad.a, bad.s, got)
		}
	}
}
