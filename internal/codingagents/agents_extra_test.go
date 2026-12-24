package codingagents

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
		AgentConfig("/cfg", nil).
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
		"Skills you write",
		"http://example/mcp2",
		"my-mcp",
		"footerLinksRegexes",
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

func TestKimiCodeAgentAdditionalBranches(t *testing.T) {
	a := NewKimiCodeAgent().
		Model("k2").
		Autocompact("100k").
		FlatOutput().
		PlainTextOutput().
		InitialContext("start ctx").
		Resume("session_abc123").
		Environment("FOO", "bar").
		WorkLinks(false, nil, "").
		AgentConfig("/cfg", nil).
		DisabledPlugins(nil).
		SessionReporting("http://127.0.0.1:9000/hook").
		ActivityTracking(false).
		McpServer("plain", HTTPMcp("http://example/mcp"))

	startSpec, err := a.Start()
	if err != nil {
		t.Fatalf("kimi Start failed: %v", err)
	}
	for _, want := range []string{"-S session_abc123", "-m 'k2'", "'start ctx'", "config.toml"} {
		if !strings.Contains(startSpec.Script, want) {
			t.Fatalf("missing %q in kimi Start script: %s", want, startSpec.Script)
		}
	}
	runSpec, err := a.Run("prompt")
	if err != nil || !strings.Contains(runSpec.Script, "kimi -p 'prompt' -m 'k2'") {
		t.Fatalf("unexpected kimi Run spec: %+v err=%v", runSpec, err)
	}
	// Stream-json default on Run (when PlainTextOutput is false).
	k2 := NewKimiCodeAgent()
	rj, err := k2.Run("p")
	if err != nil || !strings.Contains(rj.Script, "--output-format stream-json") {
		t.Fatalf("expected stream-json in Run: %+v err=%v", rj, err)
	}

	// Fork rejected on Start, Run, Chat.
	fk := NewKimiCodeAgent().Resume("session_a").Fork("session_b")
	if _, err := fk.Start(); err == nil {
		t.Fatal("expected kimi fork error on Start")
	}
	if _, err := fk.Run("p"); err == nil {
		t.Fatal("expected kimi fork error on Run")
	}
	if _, err := fk.Chat(); err == nil {
		t.Fatal("expected kimi fork error on Chat")
	}

	// Quote in sessionReportingURL fails on Start and Run.
	badHook := NewKimiCodeAgent().SessionReporting("http://bad'url")
	if _, err := badHook.Start(); err == nil {
		t.Fatal("expected quote error on Start")
	}
	if _, err := badHook.Run("p"); err == nil {
		t.Fatal("expected quote error on Run")
	}

	// Capabilities error/timeout/non-zero/bad-json branches.
	if caps := NewKimiCodeAgent().Capabilities(&errorRunner{err: os.ErrNotExist}, "", nil); !caps.ProbeFailed {
		t.Fatalf("expected kimi probe failure on exec error")
	}
	if caps := NewKimiCodeAgent().Capabilities(&fakeRunner{fn: func([]string, string, map[string]string) ProcessResult {
		return ProcessResult{TimedOut: true}
	}}, "", nil); !caps.ProbeFailed || !strings.Contains(caps.ProbeDetail, "did not answer") {
		t.Fatalf("expected kimi timeout probe failure: %+v", caps)
	}
	if caps := NewKimiCodeAgent().Capabilities(&fakeRunner{fn: func([]string, string, map[string]string) ProcessResult {
		return ProcessResult{ExitCode: 3}
	}}, "", nil); !caps.ProbeFailed {
		t.Fatalf("expected kimi exit probe failure: %+v", caps)
	}
	if caps := NewKimiCodeAgent().Capabilities(&fakeRunner{fn: func(cmd []string, _ string, _ map[string]string) ProcessResult {
		if cmd[1] == "provider" {
			return ProcessResult{ExitCode: 0, Stdout: `{"wrong":true}`}
		}
		return ProcessResult{ExitCode: 0, Stdout: "1.0.0"}
	}}, "", nil); !caps.ProbeFailed || caps.ModelsEnumerated {
		t.Fatalf("expected kimi bad shape probe failure: %+v", caps)
	}

	// ParseKimiModelAliases edge cases + StripServerPrefix keepUnprefixed + root cwd key.
	if _, ok := ParseKimiModelAliases("not-json"); ok {
		t.Fatal("expected false for bad json")
	}
	if _, ok := ParseKimiModelAliases(`{"models":[]}`); ok {
		t.Fatal("expected false for non-object models")
	}
	if got := StripServerPrefix("ext", []string{"mcp__ext__a", "b"}, true); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("unexpected StripServerPrefix: %v", got)
	}
	if k := kimiWorkDirKey("/"); !strings.HasPrefix(k, "wd__") {
		t.Fatalf("unexpected root kimiWorkDirKey: %q", k)
	}
	if tp := NewKimiCodeAgent().TranscriptPath("/workspace", "session_1"); !strings.Contains(tp, "wire.jsonl") {
		t.Fatalf("unexpected TranscriptPath: %q", tp)
	}
	if sd := NewKimiCodeAgent().SubagentsDir("/workspace", "session_1"); !strings.HasSuffix(sd, filepath.Join("session_1", "agents")) {
		t.Fatalf("unexpected SubagentsDir: %q", sd)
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
	if ok, err := authNil.IsLoggedIn(apigen.AgentTypeKimi); err != nil || ok {
		t.Fatalf("expected false with nil runner, got %v %v", ok, err)
	}
	if ok, err := authNil.IsLoggedIn(apigen.AgentType{}); err != nil || ok {
		t.Fatalf("expected false for unknown harness, got %v %v", ok, err)
	}
	authErr := NewAgentAuthStatus(&errorRunner{err: os.ErrPermission}, mount, ws)
	if ok, _ := authErr.IsLoggedIn(apigen.AgentTypeClaude); ok {
		t.Fatal("expected false on claude exec error")
	}
	if ok, _ := authErr.IsLoggedIn(apigen.AgentTypeKimi); ok {
		t.Fatal("expected false on kimi exec error")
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
	agentDir := t.TempDir()

	// Non-Claude defaults rejected everywhere.
	kimiSvc := NewAgentPluginService(&fakeRunner{}, mount, mount, fakeDefaults{agentType: apigen.AgentTypeKimi})
	if _, err := kimiSvc.ListInstalled(); err == nil {
		t.Fatal("expected error for kimi ListInstalled")
	}
	if _, err := kimiSvc.Install("gopls-lsp"); err == nil {
		t.Fatal("expected error for kimi Install")
	}
	if _, err := kimiSvc.ListFor(agentDir); err == nil {
		t.Fatal("expected error for kimi ListFor")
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
	if _, err := svcFail.EnableFor(agentDir, "gopls-lsp"); err == nil {
		t.Fatal("expected enable install error")
	}

	// EnableFor refuses to overwrite invalid JSON object.
	badDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDir, "settings.json"), []byte("not-json"), 0o644)
	if _, err := svc.EnableFor(badDir, "gopls-lsp"); err == nil {
		t.Fatal("expected refuse overwrite error")
	}

	// InstalledIDs edge cases.
	if ids := svc.InstalledIDs(); ids != nil {
		t.Fatalf("expected nil InstalledIDs when missing, got %v", ids)
	}
	pdir := filepath.Join(mount, ".claude", "plugins")
	_ = os.MkdirAll(pdir, 0o755)
	_ = os.WriteFile(filepath.Join(pdir, "installed_plugins.json"), []byte(`bad`), 0o644)
	if ids := svc.InstalledIDs(); ids != nil {
		t.Fatalf("expected nil InstalledIDs for bad json, got %v", ids)
	}
	_ = os.WriteFile(filepath.Join(pdir, "installed_plugins.json"), []byte(`{"other":1}`), 0o644)
	if ids := svc.InstalledIDs(); ids != nil {
		t.Fatalf("expected nil InstalledIDs when plugins missing, got %v", ids)
	}
	_ = os.WriteFile(filepath.Join(pdir, "installed_plugins.json"), []byte(`{"plugins":[]}`), 0o644)
	if ids := svc.InstalledIDs(); ids != nil {
		t.Fatalf("expected nil InstalledIDs for non-object plugins, got %v", ids)
	}
	_ = os.WriteFile(filepath.Join(pdir, "installed_plugins.json"), []byte(`{"plugins":{"p1":{},"p2":{}}}`), 0o644)
	if ids := svc.InstalledIDs(); !slices.Equal(ids, []string{"p1", "p2"}) {
		t.Fatalf("unexpected InstalledIDs: %v", ids)
	}

	// ParseEnabledPlugins & enabledPluginsMap edge cases.
	for _, raw := range []string{"", "{bad", `{"other":1}`, `{"enabledPlugins":[]}`} {
		if got := ParseEnabledPlugins(raw); len(got) != 0 {
			t.Fatalf("expected empty for %q, got %v", raw, got)
		}
	}
	if m := enabledPluginsMap("{bad"); len(m) != 0 {
		t.Fatalf("expected empty map for bad json, got %v", m)
	}
	// EnableFor preserves existing keys.
	keepDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(keepDir, "settings.json"), []byte(`{"theme":"dark"}`), 0o644)
	res, err := svc.EnableFor(keepDir, "gopls-lsp")
	if err != nil || len(res) != 1 {
		t.Fatalf("unexpected EnableFor result: %v err=%v", res, err)
	}
	after, _ := os.ReadFile(filepath.Join(keepDir, "settings.json"))
	if !strings.Contains(string(after), `"theme": "dark"`) {
		t.Fatalf("EnableFor dropped existing key: %s", string(after))
	}
}

func TestJSONOrderedHelpers(t *testing.T) {
	var nilObj *orderedObject
	if nilObj.has("a") || nilObj.keys() != nil || nilObj.clone() != nil || nilObj.len() != 0 {
		t.Fatal("nil orderedObject methods returned unexpected values")
	}
	obj := newOrderedObject().set("b", 1).set("nested", newOrderedObject().set("x", true)).set("b", 2)
	if !obj.has("b") || obj.len() != 2 || !slices.Equal(obj.keys(), []string{"b", "nested"}) {
		t.Fatalf("unexpected orderedObject state: %v", obj.keys())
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

func TestTerminalTurnGateAdditionalBranches(t *testing.T) {
	if got := string(TurnText("a\nb")); got != `a\nb` {
		t.Fatalf("unexpected TurnText: %q", got)
	}
	if chunks := TurnChunks(""); len(chunks) != 1 || len(chunks[0]) != 0 {
		t.Fatalf("expected single empty chunk, got %v", chunks)
	}

	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	gate := NewTerminalTurnGate(func(cmdID, text string) bool {
		mu.Lock()
		got = append(got, cmdID+":"+text)
		mu.Unlock()
		if text == "fail" {
			return false
		}
		if text == "timeout-turn" {
			close(done)
		}
		return true
	}, 25*time.Millisecond)

	// Default timeout constructor smoke test.
	defGate := NewTerminalTurnGate(nil, 0)
	defGate.Started("")
	defGate.Forget("")
	defGate.Close()

	// Type triggers fallback timeout flush.
	gate.Type("t1", "timeout-turn")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fallback flush")
	}
	if !gate.IsStarted("t1") {
		t.Fatal("expected t1 started after timeout")
	}
	// Direct write once started.
	gate.Started("t1") // idempotent when already started
	if !gate.Type("t1", "direct") {
		t.Fatal("expected direct write true")
	}
	// Forget clears started and held.
	gate.Forget("t1")
	if gate.IsStarted("t1") {
		t.Fatal("expected t1 forgotten")
	}
	gate.Type("t2", "held")
	gate.Forget("t2")

	// Flush stops early when typist returns false.
	gate.Type("t3", "fail")
	gate.Type("t3", "skipped")
	gate.flush("t3")

	// Close stops future Type/Started/timedOut/flush.
	gate.Type("t4", "pending")
	gate.Close()
	if gate.Type("t4", "after-close") {
		t.Fatal("expected false after Close")
	}
	gate.Started("t5")
	gate.timedOut("t4")
	gate.flush("t5")
}
