package codingagents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestTypesEnumsAndHelpers(t *testing.T) {
	if got, ok := ParseAgentType(" claude "); !ok || got != apigen.AgentTypeClaude {
		t.Fatal("expected claude parsed")
	}
	if _, ok := ParseAgentType("unknown"); ok {
		t.Fatal("expected unknown rejected")
	}
	if apigen.AgentLaunchModeChat.String() != "CHAT" || AgentMcpScopeProject.String() != "PROJECT" || apigen.AgentLaunchRecordPermissionModePrompt.String() != "PROMPT" {
		t.Fatal("unexpected enum String()")
	}
	if s, ok := ParseAgentSurface("  EPIC.CHAT "); !ok || s != apigen.AgentSurfaceEpicChat || s.String() != "epic.chat" {
		t.Fatalf("unexpected surface parse: %q %v", s, ok)
	}
	if _, ok := ParseAgentSurface("   "); ok {
		t.Fatal("expected blank surface rejected")
	}
	if _, ok := ParseAgentSurface("no.such"); ok {
		t.Fatal("expected unknown surface rejected")
	}
	if s, err := AgentSurfaceOf("epic.agent"); err != nil || s != apigen.AgentSurfaceEpicAgent {
		t.Fatalf("unexpected AgentSurfaceOf: %q %v", s, err)
	}
	if s, err := AgentSurfaceOf("project.refiner"); err != nil || s != apigen.AgentSurfaceProjectRefiner {
		t.Fatalf("unexpected AgentSurfaceOf(project.refiner): %q %v", s, err)
	}
	if s, err := AgentSurfaceOf("project.ui-builder"); err != nil || s != apigen.AgentSurfaceProjectUiBuilder {
		t.Fatalf("unexpected AgentSurfaceOf(project.ui-builder): %q %v", s, err)
	}
	if _, err := AgentSurfaceOf("bad"); err == nil {
		t.Fatal("expected error from AgentSurfaceOf(bad)")
	}
	if p, ok := ParseAgentPermissionMode("prompt"); !ok || p != apigen.AgentLaunchRecordPermissionModePrompt {
		t.Fatalf("unexpected perm parse: %q %v", p, ok)
	}
	if _, ok := ParseAgentPermissionMode("nope"); ok {
		t.Fatal("expected unknown perm rejected")
	}

	// NewLocalMcp validation.
	if lm, err := NewLocalMcp("my-tool", "/usr/bin/my-tool", []string{"a"}); err != nil || lm.Key != "my-tool" {
		t.Fatalf("unexpected NewLocalMcp: %+v err=%v", lm, err)
	}
	if _, err := NewLocalMcp("BAD_KEY", "cmd", nil); err == nil {
		t.Fatal("expected bad key error")
	}
	if _, err := NewLocalMcp("ok-key", "bad cmd with space", nil); err == nil {
		t.Fatal("expected bad command error")
	}

	if got := (AgentLaunchRequest{}).ModeOrDefault(); got != apigen.AgentLaunchModeChat {
		t.Fatalf("unexpected mode: %v", got)
	}
	if got := (AgentLaunchRequest{Mode: apigen.AgentLaunchModeInteractive}).ModeOrDefault(); got != apigen.AgentLaunchModeInteractive {
		t.Fatalf("unexpected mode: %v", got)
	}

	// NewLaunchSpec makes defensive copy.
	env := map[string]string{"A": "1"}
	spec := NewLaunchSpec("echo", true, env)
	env["A"] = "2"
	if spec.Environment["A"] != "1" {
		t.Fatal("NewLaunchSpec did not copy env")
	}

	// AgentLaunchRecord.ToJSON with nil slices/enums.
	recJSON := (AgentLaunchRecord{Surface: "epic.chat"}).ToJSON()
	if !strings.Contains(recJSON, `"externalMcpServers":[]`) || !strings.Contains(recJSON, `"notes":[]`) {
		t.Fatalf("unexpected record JSON: %s", recJSON)
	}

	// HarnessCapabilities.ToJSON with nil slices and empty harness.
	capJSON := (HarnessCapabilities{}).ToJSON()
	if !strings.Contains(capJSON, `"models":[]`) || !strings.Contains(capJSON, `"effortLevels":[]`) {
		t.Fatalf("unexpected cap JSON: %s", capJSON)
	}
	capJSON2 := ShippedHarnessCapabilities(apigen.AgentTypeClaude, "why").ToJSON()
	if !strings.Contains(capJSON2, `"harness":"CLAUDE"`) {
		t.Fatalf("unexpected cap JSON2: %s", capJSON2)
	}

	// EntityFacts, FormatSessionName, SanitisedTitle, RemoteControlDisabledBy, RenderPromptTemplate, DefaultWorkLinkProjects.
	if got := EntityFactsOf(nil); got != EntityFactsNone {
		t.Fatalf("expected EntityFactsNone, got %+v", got)
	}
	if got := EntityFactsOf(fakeDefaults{entityTitle: "T", entityStatus: "DONE", entityBlocked: true}); !got.Blocked || got.Title != "T" {
		t.Fatalf("unexpected EntityFactsOf: %+v", got)
	}
	if n := FormatSessionName("qits-1", EntityFacts{Status: "DONE", Blocked: true, BlockSource: AgentWaitingBlockSource}, "epic.chat", "main"); !strings.Contains(n, AgentWaitingGlyph) || !strings.Contains(n, "qits-1") {
		t.Fatalf("unexpected waiting session name: %q", n)
	}
	if n := FormatSessionName("qits-2", EntityFacts{Blocked: true}, "epic.chat", "main"); !strings.Contains(n, BlockedGlyph) {
		t.Fatalf("unexpected blocked session name: %q", n)
	}
	if n := FormatSessionName("", EntityFacts{}, apigen.AgentSurfaceProjectDelivery.String(), ""); n != DeliveryDeskName {
		t.Fatalf("unexpected delivery desk name: %q", n)
	}
	if n := FormatSessionName("", EntityFacts{}, apigen.AgentSurfaceProjectRefiner.String(), ""); n != RefinerName {
		t.Fatalf("unexpected refiner name: %q", n)
	}
	if n := FormatSessionName("", EntityFacts{}, apigen.AgentSurfaceProjectUiBuilder.String(), ""); n != RefinerName {
		t.Fatalf("unexpected legacy ui builder name: %q", n)
	}
	if n := FormatSessionName("", EntityFacts{}, "", ""); n != "qits session" {
		t.Fatalf("unexpected empty surface name: %q", n)
	}
	if n := FormatSessionName("", EntityFacts{Title: "x"}, "epic.chat", "main"); n != "qits epic.chat main" {
		t.Fatalf("unexpected branch session name: %q", n)
	}
	if n := FormatSessionName("", EntityFacts{Blocked: true}, "epic.chat", ""); !strings.Contains(n, BlockedGlyph) {
		t.Fatalf("unexpected entityless blocked name: %q", n)
	}
	longTitle := strings.Repeat("a", RemoteTitleLimit+20)
	if st := SanitisedTitle("  hi\t\nthere\x07 " + longTitle); !strings.HasSuffix(st, "\u2026") || len([]rune(st)) > RemoteTitleLimit {
		t.Fatalf("unexpected SanitisedTitle: len=%d %q", len([]rune(st)), st)
	}
	if got := withoutControls("a\x00b"); got != "a b" {
		t.Fatalf("unexpected withoutControls: %q", got)
	}

	t.Setenv("DISABLE_TELEMETRY", "1")
	if got := RemoteControlDisabledBy(nil); !slices.Contains(got, "DISABLE_TELEMETRY") {
		t.Fatalf("expected DISABLE_TELEMETRY, got %v", got)
	}
	if got := RemoteControlDisabledBy(map[string]string{"DISABLE_TELEMETRY": "", "DO_NOT_TRACK": "yes"}); !slices.Equal(got, []string{"DO_NOT_TRACK"}) {
		t.Fatalf("expected overlay override, got %v", got)
	}

	if got := RenderPromptTemplate("plain", nil); got != "plain" {
		t.Fatalf("unexpected plain template: %q", got)
	}
	if got := RenderPromptTemplate("{{missing}} {{blank}} {{ok}}", map[string]string{"blank": "  ", "ok": "yes"}); got != "{{missing}} {{blank}} yes" {
		t.Fatalf("unexpected rendered template: %q", got)
	}
	if got := RenderPromptTemplate("{{x}}", nil); got != "{{x}}" {
		t.Fatalf("unexpected nil facts render: %q", got)
	}

	if got := DefaultWorkLinkProjects("qits-123"); !slices.Equal(got, []string{"qits"}) {
		t.Fatalf("unexpected DefaultWorkLinkProjects: %v", got)
	}
	if got := DefaultWorkLinkProjects("not-an-id"); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestAgentConfigurationDocumentValidationAndRead(t *testing.T) {
	if doc, err := ReadAgentConfigurationDocument("  "); doc != nil || err != nil {
		t.Fatalf("expected (nil,nil) for blank path, got %v %v", doc, err)
	}
	if doc, err := ReadAgentConfigurationDocument(filepath.Join(t.TempDir(), "missing.json")); doc != nil || err != nil {
		t.Fatalf("expected (nil,nil) for missing file, got %v %v", doc, err)
	}
	if _, err := ReadAgentConfigurationDocument(t.TempDir()); err == nil {
		t.Fatal("expected error for directory path")
	}
	dir := t.TempDir()
	docPath := filepath.Join(dir, "cfg.json")
	_ = os.WriteFile(docPath, []byte(`{"version":1,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT"}]}`), 0o644)
	cfgs, err := ReadAgentSurfaceConfigurations(docPath)
	if err != nil || !cfgs.DocumentPresent() || cfgs.Document() == nil {
		t.Fatalf("unexpected ReadAgentSurfaceConfigurations: %v %v", cfgs, err)
	}
	var nilCfgs *AgentSurfaceConfigurations
	if nilCfgs.Document() != nil || nilCfgs.DocumentPresent() {
		t.Fatal("expected nil Document on nil configs")
	}
	if cfgs2, err := ReadAgentSurfaceConfigurations(""); err != nil || cfgs2.DocumentPresent() {
		t.Fatalf("expected shipped configs for blank path, got %v %v", cfgs2, err)
	}
	_ = os.WriteFile(docPath, []byte(`{bad`), 0o644)
	if _, err := ReadAgentSurfaceConfigurations(docPath); err == nil {
		t.Fatal("expected parse error")
	}

	// Comprehensive ParseAgentConfigurationDocument error branches.
	badDocs := []string{
		`[]`,
		`{}`,
		`{"version":-1,"surfaces":[]}`,
		`{"version":99,"surfaces":[]}`,
		`{"version":2}`,
		`{"version":2,"surfaces":{}}`,
		`{"version":2,"surfaces":[1]}`,
		`{"version":2,"surfaces":[{"surface":"","harness":"CLAUDE","permissionMode":"PROMPT"}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"NOPE","permissionMode":"PROMPT"}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"NOPE"}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT"},{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT"}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":{}}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[1]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[{"key":""}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[{"key":"e","url":"https://a"},{"key":"e","url":"https://b"}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[{"key":"e","url":""}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[{"key":"e","url":"https://a","headerName":"H"}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[{"key":"e","url":"https://a","allowedTools":"bad"}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","externalMcpServers":[{"key":"e","url":"https://a","allowedTools":[" "]}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","mcpServers":{}}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","mcpServers":[1]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","mcpServers":[{"server":""}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","mcpServers":[{"server":"qits"},{"server":"qits"}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","mcpServers":[{"server":"qits","allowedTools":[1]}]}]}`,
		`{"version":2,"surfaces":[{"surface":"epic.chat","harness":"CLAUDE","permissionMode":"PROMPT","disabledPlugins":{}}]}`,
	}
	for _, raw := range badDocs {
		if _, err := ParseAgentConfigurationDocument(raw, "bad.json"); err == nil {
			t.Errorf("expected error for doc: %s", raw)
		}
	}
	if got := jsonString(map[string]json.RawMessage{}, ""); got != "" {
		t.Fatal("unreachable")
	}
	if got := jsonBool(map[string]json.RawMessage{}, "missing", true); !got {
		t.Fatal("expected default true")
	}
	if got := jsonString(map[string]json.RawMessage{"k": []byte("123")}, "k"); got != "" {
		t.Fatalf("expected empty for non-string json, got %q", got)
	}
	if got := jsonBool(map[string]json.RawMessage{"k": []byte(`"yes"`)}, "k", true); !got {
		t.Fatal("expected default true for non-bool json")
	}
	if got := ShippedForSurface(apigen.AgentSurfaceEpicAutonomous, apigen.AgentType{}, false); got.Harness != apigen.AgentTypeClaude || got.SystemPrompt != ComposedRunPrompt {
		t.Fatalf("unexpected shipped autonomous: %+v", got)
	}
	const wantNotificationNote = "Blocks within <q.n>...</q.n> are qits notifications, not user messages. They do not need to be acknowledged. They are only meant to brief you on new developments you may need to take action on."
	if !strings.Contains(ComposedRunPrompt, wantNotificationNote) {
		t.Fatalf("ComposedRunPrompt missing verbatim <q.n> explanation sentence")
	}

	// Cross-fallback between project.refiner and legacy project.ui-builder during rollout/rollback (qits-6153).
	legacyDoc, err := ParseAgentConfigurationDocument(`{"version":2,"surfaces":[{"surface":"project.ui-builder","harness":"CLAUDE","model":"opus","permissionMode":"SKIP_PERMISSIONS","systemPrompt":"legacy"}]}`, "legacy.json")
	if err != nil {
		t.Fatal(err)
	}
	legacyCfgs := NewAgentSurfaceConfigurations(legacyDoc)
	if got := legacyCfgs.Resolve(apigen.AgentSurfaceProjectRefiner, apigen.AgentTypeClaude, true); got.Shipped || got.Model != "opus" || got.SystemPrompt != "legacy" {
		t.Fatalf("expected project.refiner to fall back to project.ui-builder, got %+v", got)
	}
	if got := legacyCfgs.Resolve(apigen.AgentSurfaceProjectUiBuilder, apigen.AgentTypeClaude, true); got.Shipped || got.Model != "opus" {
		t.Fatalf("expected project.ui-builder exact match, got %+v", got)
	}

	refinerDoc, err := ParseAgentConfigurationDocument(`{"version":2,"surfaces":[{"surface":"project.refiner","harness":"CLAUDE","model":"sonnet","permissionMode":"SKIP_PERMISSIONS","systemPrompt":"new"}]}`, "refiner.json")
	if err != nil {
		t.Fatal(err)
	}
	refinerCfgs := NewAgentSurfaceConfigurations(refinerDoc)
	if got := refinerCfgs.Resolve(apigen.AgentSurfaceProjectUiBuilder, apigen.AgentTypeClaude, true); got.Shipped || got.Model != "sonnet" || got.SystemPrompt != "new" {
		t.Fatalf("expected project.ui-builder to fall back to project.refiner, got %+v", got)
	}
	if got := refinerCfgs.Resolve(apigen.AgentSurfaceProjectRefiner, apigen.AgentTypeClaude, true); got.Shipped || got.Model != "sonnet" {
		t.Fatalf("expected project.refiner exact match, got %+v", got)
	}

	bothDoc, err := ParseAgentConfigurationDocument(`{"version":2,"surfaces":[{"surface":"project.ui-builder","harness":"CLAUDE","model":"opus","permissionMode":"SKIP_PERMISSIONS"},{"surface":"project.refiner","harness":"CLAUDE","model":"sonnet","permissionMode":"SKIP_PERMISSIONS"}]}`, "both.json")
	if err != nil {
		t.Fatal(err)
	}
	bothCfgs := NewAgentSurfaceConfigurations(bothDoc)
	if got := bothCfgs.Resolve(apigen.AgentSurfaceProjectRefiner, apigen.AgentTypeClaude, true); got.Model != "sonnet" {
		t.Fatalf("expected exact project.refiner match when both present, got %+v", got)
	}
	if got := bothCfgs.Resolve(apigen.AgentSurfaceProjectUiBuilder, apigen.AgentTypeClaude, true); got.Model != "opus" {
		t.Fatalf("expected exact project.ui-builder match when both present, got %+v", got)
	}
}

func TestSessionsStoreQueryAndTranscriptExists(t *testing.T) {
	// Eviction & replace in AgentSessionStore.
	ss := NewAgentSessionStore(0) // default 500
	ss2 := NewAgentSessionStore(2)
	t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	ss2.Replace([]string{"s1"}, []SessionStat{{CommandID: "c1", SessionID: "s1", MessageCount: 1, FirstTimestamp: t1}})
	ss2.Replace([]string{"s1"}, []SessionStat{{CommandID: "c1", SessionID: "s1", MessageCount: 2, FirstTimestamp: t1}})
	ss2.Replace([]string{"s2"}, []SessionStat{{CommandID: "c2", SessionID: "s2", MessageCount: 1, FirstTimestamp: t1}})
	ss2.Replace([]string{"s3"}, []SessionStat{{CommandID: "c3", SessionID: "s3", MessageCount: 1, FirstTimestamp: t1}})
	if ss2.SessionCount() != 2 || ss.SessionCount() != 0 {
		t.Fatalf("expected FIFO eviction to 2, got %d", ss2.SessionCount())
	}

	// SessionTree with root, fork child, and multiple subagents (including empty timestamp sorting).
	store := commands.NewCommandStore()
	cRoot := commands.NewRunningCommand("cr", apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", t1)
	cRoot = cRoot.WithSession(commands.AgentSessionRef{SessionID: "root-1", Source: apigen.AgentSessionSourcePinned, RecordedAt: t1})
	cFork1 := commands.NewRunningCommand("cf1", apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", t1.Add(time.Minute))
	cFork1 = cFork1.WithSession(commands.AgentSessionRef{SessionID: "fork-1", ForkedFromSessionID: "root-1", Source: apigen.AgentSessionSourceForked, RecordedAt: t1.Add(time.Minute)})
	cFork2 := commands.NewRunningCommand("cf2", apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", t1.Add(2*time.Minute))
	cFork2 = cFork2.WithSession(commands.AgentSessionRef{SessionID: "fork-2", ForkedFromSessionID: "root-1", Source: apigen.AgentSessionSourceForked, RecordedAt: t1.Add(2 * time.Minute)})
	cRoot2 := commands.NewRunningCommand("cr2", apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", t1.Add(3*time.Minute))
	cRoot2 = cRoot2.WithSession(commands.AgentSessionRef{SessionID: "root-2", Source: apigen.AgentSessionSourcePinned, RecordedAt: t1.Add(3 * time.Minute)})
	store.Put(cRoot)
	store.Put(cFork1)
	store.Put(cFork2)
	store.Put(cRoot2)

	qStore := NewAgentSessionStore(10)
	qStore.Replace([]string{"root-1"}, []SessionStat{
		{CommandID: "cr", SessionID: "root-1", AgentID: "sub-no-ts"},
		{CommandID: "cr", SessionID: "root-1", AgentID: "sub-b", FirstTimestamp: t1.Add(2 * time.Second)},
		{CommandID: "cr", SessionID: "root-1", AgentID: "sub-a", FirstTimestamp: t1.Add(1 * time.Second)},
		{CommandID: "cr", SessionID: "root-1", AgentID: "sub-no-ts-2"},
		{CommandID: "cr", SessionID: "root-1", MessageCount: 5},
	})
	tree := NewAgentSessionQueryService(store, qStore).SessionTree()
	if len(tree) != 2 || tree[0].SessionID != "root-2" || len(tree[1].Children) != 2 {
		t.Fatalf("unexpected tree: %+v", tree)
	}
	subs := tree[1].Subagents
	if len(subs) != 4 || subs[0].AgentID != "sub-a" || subs[1].AgentID != "sub-b" {
		t.Fatalf("unexpected subagent sort order: %+v", subs)
	}

	// TranscriptConfigDir + TranscriptExists.
	mount := t.TempDir()
	if !strings.HasSuffix(TranscriptConfigDir(mount, apigen.AgentTypeClaude), ".claude") {
		t.Fatal("expected .claude dir")
	}
	if TranscriptExists("", apigen.AgentTypeClaude, "s1") || TranscriptExists(mount, apigen.AgentTypeClaude, "s1") {
		t.Fatal("expected false for missing transcripts")
	}
	claudeFile := filepath.Join(mount, ".claude", "projects", "p1", "sess-c.jsonl")
	_ = os.MkdirAll(filepath.Dir(claudeFile), 0o755)
	_ = os.WriteFile(claudeFile, []byte("{}\n"), 0o644)
	if !TranscriptExists(mount, apigen.AgentTypeClaude, "sess-c") {
		t.Fatal("expected claude transcript found")
	}
	// Deeper than max depth skipped.
	deepFile := filepath.Join(mount, ".claude", "projects", "a", "b", "c", "d", "deep.jsonl")
	_ = os.MkdirAll(filepath.Dir(deepFile), 0o755)
	_ = os.WriteFile(deepFile, []byte("{}\n"), 0o644)
	if TranscriptExists(mount, apigen.AgentTypeClaude, "deep") {
		t.Fatal("expected deep file ignored")
	}
}

func TestTranscriptServiceAndTailAdditionalBranches(t *testing.T) {
	mount := t.TempDir()
	store := commands.NewCommandStore()
	logSvc := commands.NewCommandLogService(store, nil)
	sessStore := NewAgentSessionStore(10)
	var changed int
	tsSvc := NewAgentTranscriptService(store, logSvc, sessStore, mount, func() { changed++ })
	tail := NewAgentTranscriptTailService(tsSvc, logSvc, 0) // default interval
	if tail.pollInterval != DefaultTranscriptTailPoll {
		t.Fatalf("expected default poll interval, got %v", tail.pollInterval)
	}
	// Start/Close idempotency & missing command paths.
	tail.Close()
	tail.Start()
	tail.Start()
	defer tail.Close()
	if n := tail.StopAndDrain("missing"); n != 0 {
		t.Fatalf("expected 0, got %d", n)
	}
	tail.PollNow("missing")
	if tail.Tailing("missing") {
		t.Fatal("expected not tailing")
	}

	// Transcript + sidechain import, fallback lookup, and tail truncation/replacement.
	cmdID := "cmd-1"
	sid := "00000000-0000-4000-8000-000000000001"
	cmd := commands.NewRunningCommand(cmdID, apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", time.Now().UTC())
	cmd = cmd.WithSession(commands.AgentSessionRef{SessionID: sid, Source: apigen.AgentSessionSourcePinned, RecordedAt: time.Now().UTC()})
	store.Put(cmd)

	// Put transcript under a non-canonical workdir so findByFilename runs.
	claudeCfg := filepath.Join(mount, ".claude")
	wireFile := filepath.Join(claudeCfg, "projects", "-other", sid+".jsonl")
	_ = os.MkdirAll(filepath.Dir(wireFile), 0o755)
	_ = os.WriteFile(wireFile, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"+`{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}`+"\n"), 0o644)

	// StartTail before Start loop / while running + idempotent StartTail.
	tail.StartTail(cmdID, apigen.AgentTypeClaude)
	tail.StartTail(cmdID, apigen.AgentTypeClaude)
	if !tail.Tailing(cmdID) {
		t.Fatal("expected tailing")
	}
	tail.PollNow(cmdID)
	if got := logSvc.TranscriptLines(cmdID); len(got) != 2 {
		t.Fatalf("expected 2 lines tailed, got %d", len(got))
	}

	// Truncate file to trigger re-import from byte 0.
	_ = os.WriteFile(wireFile, []byte(`{"type":"user","message":{"content":"after"}}`+"\n"), 0o644)
	tail.PollNow(cmdID)
	if got := logSvc.TranscriptLines(cmdID); len(got) != 1 || !strings.Contains(got[0].Content, "after") {
		t.Fatalf("expected re-import after truncation, got %v", got)
	}

	// Exercise missing file re-locate.
	_ = os.Remove(wireFile)
	tail.PollNow(cmdID)
	_ = os.WriteFile(wireFile, []byte(`{"type":"user","message":{"content":"recreated"}}`+"\n"), 0o644)
	if n := tail.StopAndDrain(cmdID); n != 1 {
		t.Fatalf("expected 1 line drained after recreate, got %d", n)
	}

	// Canonical path + sidechain import + ChatSweep/OnChatExit.
	agent, _ := NewCodingAgent(apigen.AgentTypeClaude)
	canonWire := filepath.Join(claudeCfg, agent.TranscriptPath(ContainerCwd, sid))
	_ = os.MkdirAll(filepath.Dir(canonWire), 0o755)
	_ = os.WriteFile(canonWire, []byte(`{"type":"user","message":{"content":"canon"}}`+"\n"), 0o644)
	subWire := filepath.Join(claudeCfg, agent.SubagentsDir(ContainerCwd, sid), "agent-sub1.jsonl")
	_ = os.MkdirAll(filepath.Dir(subWire), 0o755)
	_ = os.WriteFile(subWire, []byte(`{"type":"assistant","message":{"content":"sub reply"}}`+"\n"), 0o644)

	tsSvc.OnChatExit(cmdID, 1)
	if changed == 0 || len(logSvc.TranscriptLines(cmdID)) < 3 {
		t.Fatalf("expected OnChatExit sweep to import main + sidechain, got %d lines", len(logSvc.TranscriptLines(cmdID)))
	}

	// LineTimestamp, harnessOf default, Sweep missing cmd/dir, findByFilename fallback, readSidechainMeta bad json.
	if ts := tsSvc.LineTimestamp(`{"timestamp":"2026-10-01T12:00:00Z"}`); ts.IsZero() {
		t.Fatal("expected parsed timestamp")
	}
	if ts := tsSvc.LineTimestamp(`{"timestamp":"bad"}`); !ts.IsZero() {
		t.Fatal("expected zero timestamp")
	}
	if h := tsSvc.harnessOf("unknown"); h != apigen.AgentTypeClaude {
		t.Fatalf("expected default claude harness, got %v", h)
	}
	tsSvc.Sweep("unknown", claudeCfg)
	tsSvc.Sweep(cmdID, filepath.Join(mount, "missing"))

	// findByFilename for Claude fallback & meta truncation.
	fb := filepath.Join(claudeCfg, "projects", "other-proj", "fb-id.jsonl")
	_ = os.MkdirAll(filepath.Dir(fb), 0o755)
	_ = os.WriteFile(fb, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o644)
	ca, _ := NewCodingAgent(apigen.AgentTypeClaude)
	if got := tsSvc.ResolveTranscript(claudeCfg, ca, TranscriptSessionInfo{SessionID: "fb-id", AgentType: apigen.AgentTypeClaude}); got != fb {
		t.Fatalf("expected fallback %q, got %q", fb, got)
	}
	if got := tsSvc.ResolveTranscript(claudeCfg, ca, TranscriptSessionInfo{SessionID: "x", AgentType: apigen.AgentType{}}); got != "" {
		t.Fatalf("expected empty for unknown agent, got %q", got)
	}
	if got := truncateStr("abcdef", 3); got != "abc" {
		t.Fatalf("unexpected truncateStr: %q", got)
	}
	if got := readSidechainMeta(mount, "nope"); got.agentType != "" {
		t.Fatalf("expected empty meta, got %+v", got)
	}
	_ = os.WriteFile(filepath.Join(mount, "agent-bad.meta.json"), []byte("{bad"), 0o644)
	if got := readSidechainMeta(mount, "bad"); got.agentType != "" {
		t.Fatalf("expected empty meta on bad json, got %+v", got)
	}

	// isConversationTurn branches.
	for _, tc := range []struct {
		line string
		at   apigen.AgentType
		want bool
	}{
		{`{bad`, apigen.AgentTypeClaude, false},
		{`{"type":"user","message":{"content":"hi"}}`, apigen.AgentType{}, false},
		{`{"type":"user","isMeta":true,"message":{"content":"hi"}}`, apigen.AgentTypeClaude, false},
		{`{"type":"user","message":{}}`, apigen.AgentTypeClaude, false},
		{`{"type":"user","message":{"content":[{"type":"tool_result"}]}}`, apigen.AgentTypeClaude, false},
	} {
		if got := isConversationTurn(tc.line, tc.at); got != tc.want {
			t.Errorf("isConversationTurn(%s, %s) = %v, want %v", tc.line, tc.at, got, tc.want)
		}
	}
	// countNonBlankLines missing file.
	if n := countNonBlankLines(filepath.Join(mount, "missing")); n != -1 {
		t.Fatalf("expected -1, got %d", n)
	}
	// importBuffer flush when reaching importFlushSize (256).
	buf := &importBuffer{commandID: cmdID, logService: logSvc, seq: TranscriptSeqBase + 500}
	for i := 0; i < importFlushSize; i++ {
		buf.add(`{}`, time.Now().UTC())
	}
	if len(buf.pending) != 0 {
		t.Fatal("expected importBuffer auto-flushed at importFlushSize")
	}
}

func TestSessionNameIsOneSafeLine(t *testing.T) {
	long := strings.Repeat("ä", sessionNameLimit+1)
	for in, want := range map[string]string{
		"adhoc-indigo-ferret 2/5":      "adhoc-indigo-ferret 2/5",
		" - --x\r\n\ty\u2028z \x1b[0m": "x y z [0m",
		"ends in \\ \\":                "ends in",
		" -\\\n":                       "",
		long:                           strings.Repeat("ä", sessionNameLimit-1) + "\u2026",
	} {
		if got := SessionName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A session larger than the log keeps the end of the conversation and the newest sidechains, each
// whole, with the sequence numbers they have in the full import (qits-5356).
func TestSweepOfALargeSessionKeepsTheConversation(t *testing.T) {
	mount, session := t.TempDir(), "33333333-3333-4333-8333-333333333333"
	project := filepath.Join(mount, ".claude", "projects", "-workspace")
	sidechains := filepath.Join(project, session, "subagents")
	if err := os.MkdirAll(sidechains, 0o755); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	write := func(path string, lines int, written time.Time) {
		line := `{"type":"assistant","message":{"content":"` + strings.Repeat("x", 64<<10) + `"}}` + "\n"
		if err := os.WriteFile(path, []byte(strings.Repeat(line, lines)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
	}
	main := filepath.Join(project, session+".jsonl")
	write(main, 64, day) // 4 MiB
	for i := range 5 {   // 5 MiB each, the first is the newest
		write(filepath.Join(sidechains, "agent-"+string(rune('a'+i))+".jsonl"), 80, day.Add(-time.Duration(i)*time.Hour))
	}

	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	svc := NewAgentTranscriptService(store, logs, NewAgentSessionStore(0), mount, nil)
	store.Put(commands.NewRunningCommand("c", apigen.CommandKindChat, "main", "a", "", "C", "", false, "CLAUDE", "epic.chat", "", day).
		WithSession(commands.AgentSessionRef{SessionID: session, RecordedAt: day}))
	sequences := func() (seqs []int64) {
		for _, line := range logs.TranscriptLines("c") {
			seqs = append(seqs, line.Seq-TranscriptSeqBase)
		}
		return seqs
	}
	upTo := func(from, to int64) (seqs []int64) {
		for ; from < to; from++ {
			seqs = append(seqs, from)
		}
		return seqs
	}

	svc.OnCommandExit("c")
	// The conversation, then a and b, each with the line that announces it.
	if got := sequences(); !slices.Equal(got, upTo(0, 64+2*81)) {
		t.Fatalf("kept %d lines: %v", len(got), got)
	}
	if log := store.Log("c"); log.Dropped() != 3*81 || log.Bytes() > commands.MaxLogChannelBytes {
		t.Fatalf("dropped %d, holds %d bytes", log.Dropped(), log.Bytes())
	}

	// A conversation that fills the log alone keeps its end, and no sidechain.
	write(main, 640, day)
	tail := NewAgentTranscriptTailService(svc, logs, 0)
	logs.DeleteChannel("c", apigen.LogChannelTranscript)
	tail.StartTail("c", apigen.AgentTypeClaude)
	tail.PollNow("c")
	live := sequences()
	if !slices.Equal(live, upTo(640-int64(len(live)), 640)) || len(live) < 200 || len(live) == 640 {
		t.Fatalf("the tail kept %d lines: %v", len(live), live)
	}
	svc.OnCommandExit("c")
	if got := sequences(); !slices.Equal(got, live) {
		t.Fatalf("kept %d lines: %v", len(got), got)
	}
}

// What a daemon from before qits-5828 recorded of Kimi is read and changed by nothing.
func TestAKimiCommandKeepsItsLog(t *testing.T) {
	mount, session, now := t.TempDir(), "session_k1", time.Now().UTC()
	put(t, filepath.Join(mount, ".claude", "settings.json"), "{}")
	wire := filepath.Join(mount, ".kimi-code", "sessions", "wd_workspace_1", session, "agents", "main", "wire.jsonl")
	put(t, wire, `{"role":"user","content":"hi"}`+"\n")
	store := commands.NewCommandStore()
	logs := commands.NewCommandLogService(store, nil)
	svc := NewAgentTranscriptService(store, logs, NewAgentSessionStore(0), mount, nil)
	store.Put(commands.NewRunningCommand("k", apigen.CommandKindChat, "main", "a", "", "Kimi Code", "exec kimi acp", false, "KIMI", "epic.chat",
		`{"harness":"KIMI"}`, now).WithSession(commands.AgentSessionRef{SessionID: session, Source: apigen.AgentSessionSourceReported, TranscriptPath: wire, RecordedAt: now}))
	logs.ImportLines([]commands.PendingLogLine{{CommandID: "k", Sequence: TranscriptSeqBase, Channel: apigen.LogChannelTranscript, Content: "hi", Timestamp: now}})

	tail := NewAgentTranscriptTailService(svc, logs, 0)
	tail.StartTail("k", apigen.AgentTypeClaude)
	tail.PollNow("k")
	svc.OnChatExit("k", tail.StopAndDrain("k"))
	svc.OnCommandExit("k")
	if got := logs.TranscriptLines("k"); len(got) != 1 || got[0].Content != "hi" {
		t.Fatalf("its log is now %v", got)
	}
	if tree := NewAgentSessionQueryService(store, NewAgentSessionStore(0)).SessionTree(); len(tree) != 1 || tree[0].SessionID != session {
		t.Fatalf("its session is not listed: %+v", tree)
	}
	listed, err := json.Marshal(commands.ToListCommandsResponse(store.ListByLaunchedAtDesc(), "w"))
	if err != nil || !strings.Contains(string(listed), `"agentLaunchRecord":{"harness":"KIMI"}`) {
		t.Fatalf("listed as %s (%v)", listed, err)
	}
}

// qits-projects still takes KIMI for a surface, and an error here would end the daemon at its start.
func TestAKimiSurfaceRunsAsClaude(t *testing.T) {
	doc, err := ParseAgentConfigurationDocument(`{"version": 2, "surfaces": [
		{"configuration": {"surface": "epic.chat", "harness": " kimi ", "model": "k2", "effort": "high", "permissionMode": "PROMPT", "systemPrompt": "Be short."}},
		{"surface": "epic.agent", "harness": "CLAUDE", "model": "opus", "permissionMode": "PROMPT"}]}`, "test.json")
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Surfaces["epic.chat"]
	if got.Harness != apigen.AgentTypeClaude || got.Model != "" || got.Effort != "" || got.SystemPrompt != "Be short." {
		t.Errorf("%+v", got)
	}
	if doc.Surfaces["epic.agent"].Model != "opus" || !slices.Equal(doc.RetiredHarness, []string{"epic.chat"}) {
		t.Errorf("%+v", doc)
	}
	s := NewAgentLaunchService(nil, nil, nil, nil, fakeDefaults{configs: NewAgentSurfaceConfigurations(doc)}, nil, nil, "", 19002, "")
	r, err := s.RenderedChat(AgentMcpScopeProject, apigen.AgentSurfaceEpicChat, PinnedSession{CommandID: "c"}, apigen.AgentTypeClaude, nil, "")
	if err != nil || !strings.HasPrefix(r.Spec.Script, "exec claude") || r.Record.Model != "" {
		t.Errorf("runs %q with %q (%v)", r.Spec.Script, r.Record.Model, err)
	}
}
