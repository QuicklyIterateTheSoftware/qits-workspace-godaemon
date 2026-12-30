package codingagents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

func TestClaudeCodeAgentAdditionalBranches(t *testing.T) {
	origEnv := ProcessEnvFunc
	defer func() { ProcessEnvFunc = origEnv }()
	ProcessEnvFunc = func(string) string { return "" }

	a := NewClaudeCodeAgent().
		FlatOutput().
		PlainTextOutput().
		Model("sonnet").
		Effort("medium").
		Autocompact("200k").
		AppendSystemPrompt("be concise").
		Resume("00000000-0000-4000-8000-000000000001").
		Fork("00000000-0000-4000-8000-000000000002").
		InitialContext("hello").
		Environment("FOO", "bar").
		McpServer("plain", HTTPMcp("http://example/mcp")).
		McpServer("stdio", StdioMcp("my-mcp")).
		McpServer("plain", HTTPMcp("http://example/mcp2")). // overwrite existing key
		WorkLinks(true, []string{"qits", " ", "qits", "other"}, "example.eu").
		DisabledPlugins(nil)

	startSpec, err := a.Start()
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	for _, want := range []string{
		"--ax-screen-reader",
		"--resume 00000000-0000-4000-8000-000000000001 --fork-session --session-id 00000000-0000-4000-8000-000000000002",
		"--model 'sonnet'",
		"--effort 'medium'",
		"--autocompact '200k'",
		"be concise",
		"http://example/mcp2",
		"my-mcp",
		"footerLinksRegexes",
		`"https://qits.example.eu/work/detail/{key}"`,
	} {
		if !strings.Contains(startSpec.Script, want) {
			t.Fatalf("missing %q in script: %s", want, startSpec.Script)
		}
	}

	runSpec, err := a.Run("do it")
	if err != nil || !strings.HasPrefix(runSpec.Script, "claude -p 'do it'") {
		t.Fatalf("unexpected Run spec: %+v err=%v", runSpec, err)
	}
	chatSpec, err := a.Chat()
	if err != nil || !strings.Contains(chatSpec.Script, "--input-format stream-json") {
		t.Fatalf("unexpected Chat spec: %+v err=%v", chatSpec, err)
	}

	// Single quote in session reporting URL fails.
	badHook := NewClaudeCodeAgent().SessionReporting("http://127.0.0.1/bad'url")
	if _, err := badHook.Start(); err == nil {
		t.Fatal("expected quote error in session reporting URL")
	}
	if _, err := badHook.Run("p"); err == nil {
		t.Fatal("expected quote error in Run")
	}
	if _, err := badHook.Chat(); err == nil {
		t.Fatal("expected quote error in Chat")
	}

	// Invalid session config fails.
	badID := NewClaudeCodeAgent().SessionID("not-a-uuid")
	if _, err := badID.Start(); err == nil {
		t.Fatal("expected invalid uuid error")
	}
	if _, err := badID.Run("p"); err == nil {
		t.Fatal("expected invalid uuid error")
	}
	if _, err := badID.Chat(); err == nil {
		t.Fatal("expected invalid uuid error")
	}
	if _, err := NewClaudeCodeAgent().Resume("not-a-uuid").Start(); err == nil {
		t.Fatal("expected invalid resume uuid error")
	}
	if _, err := NewClaudeCodeAgent().Fork("00000000-0000-4000-8000-000000000002").Start(); err == nil {
		t.Fatal("expected fork without resume error")
	}
	if _, err := NewClaudeCodeAgent().
		SessionID("00000000-0000-4000-8000-000000000001").
		Resume("00000000-0000-4000-8000-000000000002").
		Start(); err == nil {
		t.Fatal("expected mutually exclusive session/resume error")
	}

	// remoteControlLogSessionID with resume (no fork) uses resumeSessionID.
	rc := NewClaudeCodeAgent().RemoteControl("rc").Resume("00000000-0000-4000-8000-000000000009")
	rcSpec, err := rc.Start()
	if err != nil || !strings.Contains(rcSpec.Script, "00000000-0000-4000-8000-000000000009.remote.log") {
		t.Fatalf("unexpected rc log path: %s err=%v", rcSpec.Script, err)
	}

	// ProcessEnvFunc == nil branch + overlay precedence in EgressProxyEnv.
	ProcessEnvFunc = nil
	if got := resolveClaudeEnv(nil, "X"); got != "" {
		t.Fatalf("expected empty env, got %q", got)
	}
	if got := EgressProxyEnv(map[string]string{QitsEgressProxyEnv: "127.0.0.1:1"}); got != nil {
		t.Fatalf("expected nil proxy without token, got %v", got)
	}
	if got := EgressProxyEnv(map[string]string{QitsEgressProxyEnv: "127.0.0.1:1", "QITS_TOKEN": "tok"}); got["HTTP_PROXY"] == "" {
		t.Fatalf("expected proxy env from overlay, got %v", got)
	}

	// Claude Capabilities error/timeout/no-effort branches + ParseEffortLevels + ParseClaudeVersion.
	if caps := NewClaudeCodeAgent().Capabilities(&errorRunner{err: os.ErrNotExist}, "", nil); !caps.ProbeFailed {
		t.Fatalf("expected probe failure on exec error")
	}
	if caps := NewClaudeCodeAgent().Capabilities(&fakeRunner{fn: func([]string, string, map[string]string) ProcessResult {
		return ProcessResult{TimedOut: true}
	}}, "", nil); !caps.ProbeFailed || !strings.Contains(caps.ProbeDetail, "did not answer") {
		t.Fatalf("expected timeout probe failure: %+v", caps)
	}
	if caps := NewClaudeCodeAgent().Capabilities(&fakeRunner{fn: func([]string, string, map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 2}
	}}, "", nil); !caps.ProbeFailed {
		t.Fatalf("expected non-zero probe failure: %+v", caps)
	}
	if caps := NewClaudeCodeAgent().Capabilities(&fakeRunner{fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
		if cmd[1] == "--help" {
			return ProcessResult{ExitCode: 0, Stdout: "no effort flag here"}
		}
		return ProcessResult{ExitCode: 0, Stdout: "2.0.0"}
	}}, "", nil); !caps.ProbeFailed || caps.HarnessVersion != "2.0.0" {
		t.Fatalf("expected missing effort probe failure: %+v", caps)
	}
	if levels := ParseEffortLevels("no effort"); levels != nil {
		t.Fatalf("expected nil levels, got %v", levels)
	}
	if levels := ParseEffortLevels("--effort no parens here"); levels != nil {
		t.Fatalf("expected nil levels without parens, got %v", levels)
	}
	if v := ParseClaudeVersion(ProcessResult{ExitCode: 1, Stdout: "1.0"}); v != "" {
		t.Fatalf("expected empty version on non-zero exit, got %q", v)
	}
	if v := ParseClaudeVersion(ProcessResult{ExitCode: 0, Stdout: "1.0.5"}); v != "1.0.5" {
		t.Fatalf("expected 1.0.5, got %q", v)
	}
	if got := EscapeJSRegex("a.b+c-d"); got != `a\.b\+c-d` {
		t.Fatalf("unexpected EscapeJSRegex: %q", got)
	}
	// WorkLinks without sessionReportingURL creates hooks object directly.
	wlOnly, err := NewClaudeCodeAgent().WorkLinks(true, nil, "").Start()
	if err != nil || !strings.Contains(wlOnly.Script, `"MessageDisplay"`) {
		t.Fatalf("expected MessageDisplay hook, got %s err=%v", wlOnly.Script, err)
	}
	// Unknown agent type error.
	if _, err := NewCodingAgent(apigen.AgentType{}); err == nil {
		t.Fatal("expected unknown agent error")
	}
}

func TestAgentAuthStatusAdditionalBranches(t *testing.T) {
	ws := t.TempDir()
	mount := t.TempDir()

	// Nil runner + unknown harness + exec error + timeout.
	authNil := NewAgentAuthStatus(nil, mount, ws)
	if ok, err := authNil.IsLoggedIn(apigen.AgentTypeClaude); err != nil || ok {
		t.Fatalf("expected false with nil runner, got %v %v", ok, err)
	}
	if ok, err := authNil.IsLoggedIn(apigen.AgentType{}); err != nil || ok {
		t.Fatalf("expected false for unknown harness, got %v %v", ok, err)
	}
	authErr := NewAgentAuthStatus(&errorRunner{err: os.ErrPermission}, mount, ws)
	if ok, _ := authErr.IsLoggedIn(apigen.AgentTypeClaude); ok {
		t.Fatal("expected false on claude exec error")
	}
	if !ParseClaudeLoggedIn(0, "ok") {
		t.Fatal("expected exit code fallback true")
	}
	if ParseClaudeLoggedIn(1, "no") {
		t.Fatal("expected exit code fallback false")
	}
	if ParseClaudeLoggedIn(0, `{"loggedIn": false}`) {
		t.Fatal("expected loggedIn false")
	}
	if IsEgressPlaceholderCredentials("") || IsEgressPlaceholderCredentials("{bad") {
		t.Fatal("expected false for empty/invalid creds")
	}
	if ClaudeLoginHeldByEgress("") || ClaudeLoginHeldByEgress(t.TempDir()) {
		t.Fatal("expected false for empty/missing mount")
	}
}

func TestAgentPluginServiceAdditionalBranches(t *testing.T) {
	mount := t.TempDir()

	// Without a harness there are no plugins.
	none := NewAgentPluginService(&fakeRunner{}, mount, mount, nil)
	if _, err := none.ListInstalled(); err == nil {
		t.Fatal("expected error for ListInstalled without a harness")
	}
	if _, err := none.Install("gopls-lsp"); err == nil {
		t.Fatal("expected error for Install without a harness")
	}

	svc := NewAgentPluginService(&fakeRunner{}, mount, mount, fakeDefaults{agentType: apigen.AgentTypeClaude})
	if _, err := svc.Install("INVALID_ID"); err == nil {
		t.Fatal("expected invalid plugin id error")
	}
	svcErr := NewAgentPluginService(&errorRunner{err: os.ErrNotExist}, mount, mount, fakeDefaults{agentType: apigen.AgentTypeClaude})
	if _, err := svcErr.Install("gopls-lsp"); err == nil {
		t.Fatal("expected install exec error")
	}
	svcFail := NewAgentPluginService(&fakeRunner{fn: func([]string, string, map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 1, Stderr: "nope"}
	}}, mount, mount, fakeDefaults{agentType: apigen.AgentTypeClaude})
	if _, err := svcFail.Install("gopls-lsp"); err == nil {
		t.Fatal("expected a failed install to be an error")
	}

	// ParseEnabledPlugins edge cases.
	for _, raw := range []string{"", "{bad", `{"other":1}`, `{"enabledPlugins":[]}`} {
		if got := ParseEnabledPlugins(raw); len(got) != 0 {
			t.Fatalf("expected empty for %q, got %v", raw, got)
		}
	}
}

func TestJSONOrderedHelpers(t *testing.T) {
	var nilObj *orderedObject
	if nilObj.has("a") || nilObj.clone() != nil || nilObj.len() != 0 {
		t.Fatal("nil orderedObject methods returned unexpected values")
	}
	obj := newOrderedObject().set("b", 1).set("nested", newOrderedObject().set("x", true)).set("b", 2)
	if !obj.has("b") || obj.len() != 2 || obj.encode() != `{"b":2,"nested":{"x":true}}` {
		t.Fatalf("unexpected orderedObject state: %s", obj.encode())
	}
	cp := obj.clone()
	cp.set("b", 99)
	if v, _ := obj.get("b"); v != 2 {
		t.Fatal("clone mutated original")
	}
	// Unmarshalable value falls back to "{}" on encode().
	badObj := newOrderedObject().set("ch", make(chan int))
	if badObj.encode() != "{}" {
		t.Fatalf("expected {} fallback, got %q", badObj.encode())
	}
	// Decode nested object + array + error cases.
	dec, err := decodeJSONObjectOrdered(`{"a":1,"b":[1,"two",{"c":true}],"d":null}`)
	if err != nil || dec.len() != 3 {
		t.Fatalf("unexpected decode: %v err=%v", dec, err)
	}
	for _, bad := range []string{"", "[]", "{", `{"a":`, `{"a":[1`, `{1:2}`} {
		if _, err := decodeJSONObjectOrdered(bad); err == nil {
			t.Fatalf("expected error decoding %q", bad)
		}
	}
	if got := urlEncodeRFC3986("AZaz09-_.~ /?+"); got != "AZaz09-_.~%20%2F%3F%2B" {
		t.Fatalf("unexpected urlEncodeRFC3986: %q", got)
	}
}

func TestRemoteControlLogEdgeCases(t *testing.T) {
	if got := ResolveRemoteControlLog("/cfg", "", "s1"); !strings.Contains(got, "s1.remote.log") {
		t.Fatalf("unexpected ResolveRemoteControlLog: %q", got)
	}
	if _, ok := ReadRemoteControlLog(""); ok {
		t.Fatal("expected false for empty path")
	}
	if _, ok := ReadRemoteControlLog(t.TempDir()); ok {
		t.Fatal("expected false for dir")
	}
	if CompactRemoteControlLog("") || CompactRemoteControlLog(t.TempDir()) {
		t.Fatal("expected false for empty/dir compact")
	}
	// ReadOnly file dir prevents CreateTemp -> returns false.
	dir := t.TempDir()
	f := filepath.Join(dir, "rc.log")
	_ = os.WriteFile(f, []byte("[bridge] hi\n"), 0o644)
	_ = os.Chmod(dir, 0o555)
	defer func() { _ = os.Chmod(dir, 0o755) }()
	// Skip permission assertion if running as root.
	if os.Geteuid() != 0 && CompactRemoteControlLog(f) {
		t.Fatal("expected false when dir is read-only")
	}
}

func TestTurnTextIsOneLine(t *testing.T) {
	if got := string(TurnText("a\nb")); got != `a\nb` {
		t.Fatalf("unexpected TurnText: %q", got)
	}
	if chunks := TurnChunks(""); len(chunks) != 1 || len(chunks[0]) != 0 {
		t.Fatalf("expected single empty chunk, got %v", chunks)
	}
}
