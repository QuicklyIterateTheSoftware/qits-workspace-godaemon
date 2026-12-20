package projectmode

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

func roundTrip(t *testing.T, msg Message) (Message, map[string]any) {
	t.Helper()
	raw, err := Encode(msg)
	if err != nil {
		t.Fatalf("Encode(%T) failed: %v", msg, err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("encoded JSON invalid for %T: %v\nraw=%s", msg, err, raw)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode(%T) failed: %v\nraw=%s", msg, err, raw)
	}
	return got, wire
}

func TestCodecAllFramesRoundTrip(t *testing.T) {
	cases := []struct {
		name     string
		msg      Message
		wantType string
	}{
		{
			name: "hello",
			msg: Hello{
				ProjectID:         "proj-1",
				RepoName:          "qits-qits",
				CapabilityVersion: CapabilityVersion,
				DaemonVersion:     strPtr("1.0.0-SNAPSHOT"),
				DaemonBuildTime:   strPtr("2026-08-08T09:14:03Z"),
			},
			wantType: TypeHello,
		},
		{
			name: "hello-null-build-info",
			msg: Hello{
				ProjectID:         "proj-1",
				RepoName:          "qits-qits",
				CapabilityVersion: 1,
			},
			wantType: TypeHello,
		},
		{
			name:     "heartbeat",
			msg:      Heartbeat{ProjectID: "proj-1"},
			wantType: TypeHeartbeat,
		},
		{
			name:     "clientLog",
			msg:      DaemonLog{Level: "INFO", Message: "hello from daemon"},
			wantType: TypeClientLog,
		},
		{
			name:     "commandChunk-stdout",
			msg:      CommandChunk{CorrelationID: "c1", Stream: StreamStdout, Text: "line\n"},
			wantType: TypeCommandChunk,
		},
		{
			name:     "commandChunk-stderr",
			msg:      CommandChunk{CorrelationID: "c1", Stream: StreamStderr, Text: "oops\n"},
			wantType: TypeCommandChunk,
		},
		{
			name:     "commandExit",
			msg:      CommandExit{CorrelationID: "c1", ExitCode: 137},
			wantType: TypeCommandExit,
		},
		{
			name:     "projectInfo",
			msg:      ProjectInfo{ProjectID: "proj-1", RepoName: "qits-qits", Head: "abc123", Dirty: true},
			wantType: TypeProjectInfo,
		},
		{
			name:     "provisioned",
			msg:      Provisioned{ProjectID: "proj-1", Head: "abc123"},
			wantType: TypeProvisioned,
		},
		{
			name:     "provisionFailed",
			msg:      ProvisionFailed{ProjectID: "proj-1", Message: "git clone exited 128"},
			wantType: TypeProvisionFailed,
		},
		{
			name: "agentActivity-full",
			msg: AgentActivity{
				CommandID:      "cmd-1",
				SessionID:      strPtr("11111111-1111-1111-1111-111111111111"),
				State:          AgentStateIdle,
				HookEvent:      "SessionStart",
				Source:         strPtr("startup"),
				TranscriptPath: strPtr("projects/-workspace/session.jsonl"),
				At:             1700000000000,
			},
			wantType: TypeAgentActivity,
		},
		{
			name: "agentActivity-nulls",
			msg: AgentActivity{
				CommandID: "cmd-1",
				State:     AgentStateBusy,
				HookEvent: "UserPromptSubmit",
				At:        42,
			},
			wantType: TypeAgentActivity,
		},
		{
			name:     "projectChanged",
			msg:      ProjectChanged{ProjectID: "proj-1", Topic: "COMMANDS"},
			wantType: TypeProjectChanged,
		},
		{
			name:     "projectChanged-unknown-topic",
			msg:      ProjectChanged{ProjectID: "proj-1", Topic: "SOMETHING_NEWER"},
			wantType: TypeProjectChanged,
		},
		{
			name:     "ack",
			msg:      Ack{},
			wantType: TypeAck,
		},
		{
			name: "runCommand",
			msg: RunCommand{
				CorrelationID: "c1",
				Argv:          []string{"git", "rev-parse", "HEAD"},
				Cwd:           strPtr("/workspace"),
				Env:           map[string]string{"FOO": "bar"},
			},
			wantType: TypeRunCommand,
		},
		{
			name:     "describe",
			msg:      Describe{CorrelationID: "c1"},
			wantType: TypeDescribe,
		},
		{
			name:     "openStream",
			msg:      OpenStream{Nonce: "Zm9vYmFy", Path: "/projects/daemon/stream/Zm9vYmFy"},
			wantType: TypeOpenStream,
		},
		{
			name: "sessionCredentials",
			msg: SessionCredentials{
				Credentials: []Credential{
					{Key: FrontDeskKey, Token: "qits_tok_desk", Subject: "tok-desk-session-proj-1"},
					{Key: "agent:ui-builder", Token: "qits_tok_ui", Subject: "tok-ui"},
				},
			},
			wantType: TypeSessionCredentials,
		},
		{
			name: "sessions",
			msg: Sessions{
				Sessions: []Session{
					{Key: FrontDeskKey, Surface: strPtr("project.work"), State: DesiredRunning},
					{
						Key:             "0b7c4e1a-5d1f-4c3e-9a77-2f0e8c1d4b6a",
						Surface:         strPtr("epic.chat"),
						State:           DesiredRunning,
						ResumeSessionID: strPtr("11111111-1111-1111-1111-111111111111"),
						Entity: &Entity{
							QualifiedID: strPtr("qits-1234"),
							Title:       strPtr("Refine the desk"),
							Status:      strPtr("REPORTED"),
							Blocked:     true,
							BlockSource: strPtr("AGENT_WAITING"),
						},
					},
					{Key: "other-entity", Surface: strPtr("epic.chat"), State: DesiredStopped},
				},
			},
			wantType: TypeSessions,
		},
		{
			name: "sessionReport",
			msg: SessionReport{
				Sessions: []ReportedSession{
					{
						Key:       FrontDeskKey,
						State:     ReportedRunning,
						CommandID: strPtr("cmd-1"),
						SessionID: strPtr("11111111-1111-1111-1111-111111111111"),
					},
					{
						Key:    "0b7c4e1a-5d1f-4c3e-9a77-2f0e8c1d4b6a",
						State:  ReportedFailed,
						Detail: strPtr("no session credential"),
					},
				},
			},
			wantType: TypeSessionReport,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, wire := roundTrip(t, tc.msg)
			if wire["type"] != tc.wantType {
				t.Fatalf("wire type = %v, want %q", wire["type"], tc.wantType)
			}
			if !reflect.DeepEqual(got, tc.msg) {
				t.Fatalf("round-trip mismatch:\n got: %#v\nwant: %#v", got, tc.msg)
			}
			if got.MessageType() != tc.wantType {
				t.Fatalf("MessageType() = %q, want %q", got.MessageType(), tc.wantType)
			}
		})
	}
}

func TestCodecRunCommandNilCollections(t *testing.T) {
	got, wire := roundTrip(t, RunCommand{CorrelationID: "c1"})
	rc := got.(RunCommand)
	if len(rc.Argv) != 0 || rc.Argv == nil {
		t.Fatalf("expected non-nil empty argv, got %#v", rc.Argv)
	}
	if len(rc.Env) != 0 || rc.Env == nil {
		t.Fatalf("expected non-nil empty env, got %#v", rc.Env)
	}
	if _, ok := wire["argv"].([]any); !ok {
		t.Fatalf("expected argv array on wire, got %T", wire["argv"])
	}
	if _, ok := wire["env"].(map[string]any); !ok {
		t.Fatalf("expected env object on wire, got %T", wire["env"])
	}
}

func TestCodecHelloMissingBuildIdentity(t *testing.T) {
	got, err := Decode([]byte(`{"type":"hello","projectId":"proj-1","repoName":"qits-qits","capabilityVersion":1}`))
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	h := got.(Hello)
	if h.DaemonVersion != nil || h.DaemonBuildTime != nil {
		t.Fatalf("expected nil build identity, got %#v", h)
	}
}

func TestCodecStrictRejections(t *testing.T) {
	badInputs := []string{
		``,
		`[]`,
		`not-json`,
		`{}`,
		`{"type":""}`,
		`{"type":123}`,
		`{"type":"nope"}`,
		`{"type":"commandChunk","correlationId":"c1","stream":"BOGUS","text":"x"}`,
		`{"type":"commandChunk","correlationId":"c1","text":"x"}`,
		`{"type":"hello","capabilityVersion":"four"}`,
	}
	for _, in := range badInputs {
		if _, err := Decode([]byte(in)); err == nil {
			t.Errorf("expected Decode(%s) to fail", in)
		}
	}
	if _, err := Encode(nil); err == nil {
		t.Error("expected Encode(nil) to fail")
	}
	if _, err := Encode(CommandChunk{CorrelationID: "c1", Stream: "INVALID"}); err == nil {
		t.Error("expected Encode invalid stream to fail")
	}
}

func TestCodecTolerantListFramesAndRedaction(t *testing.T) {
	// SessionCredentials: skips keyless and non-object entries, defaults absent list to empty.
	msg, err := Decode([]byte(`{"type":"sessionCredentials","credentials":[{"token":"t"},"bad",{"key":"front-desk","token":"t2"}]}`))
	if err != nil {
		t.Fatalf("Decode sessionCredentials failed: %v", err)
	}
	creds := msg.(SessionCredentials)
	if len(creds.Credentials) != 1 {
		t.Fatalf("expected 1 credential, got %d", len(creds.Credentials))
	}
	c, ok := creds.Find(FrontDeskKey)
	if !ok || c.Token != "t2" || c.Subject != "" {
		t.Fatalf("unexpected credential: %#v (ok=%v)", c, ok)
	}
	if strings.Contains(c.String(), "t2") || strings.Contains(c.GoString(), "t2") {
		t.Fatalf("credential String/GoString leaked token: %s", c.String())
	}
	if !strings.Contains(c.String(), "<redacted>") {
		t.Fatalf("expected <redacted> in credential String(): %s", c.String())
	}

	emptyCreds, err := Decode([]byte(`{"type":"sessionCredentials"}`))
	if err != nil {
		t.Fatalf("Decode empty sessionCredentials failed: %v", err)
	}
	if len(emptyCreds.(SessionCredentials).Credentials) != 0 {
		t.Fatalf("expected empty credentials slice")
	}

	// Sessions: unknown/absent state reads as STOPPED, malformed entries skipped, non-object entity is nil.
	msg, err = Decode([]byte(`{"type":"sessions","sessions":[{"state":"RUNNING"},"bad",{"key":"k1","state":"PAUSED"},{"key":"k2","state":"RUNNING","entity":"nope"},{"key":"k3"}]}`))
	if err != nil {
		t.Fatalf("Decode sessions failed: %v", err)
	}
	sess := msg.(Sessions)
	if len(sess.Sessions) != 3 {
		t.Fatalf("expected 3 sessions, got %d: %#v", len(sess.Sessions), sess.Sessions)
	}
	if s, _ := sess.Find("k1"); s.State != DesiredStopped || s.Running() {
		t.Fatalf("expected k1 STOPPED, got %#v", s)
	}
	if s, _ := sess.Find("k2"); s.State != DesiredRunning || !s.Running() || s.Entity != nil {
		t.Fatalf("expected k2 RUNNING with nil entity, got %#v", s)
	}
	if s, _ := sess.Find("k3"); s.State != DesiredStopped {
		t.Fatalf("expected k3 STOPPED, got %#v", s)
	}

	// SessionReport: skips entries missing key or state.
	msg, err = Decode([]byte(`{"type":"sessionReport","sessions":[{"key":"front-desk"},{"state":"RUNNING"},"bad",{"key":"agent:ui","state":"RUNNING"}]}`))
	if err != nil {
		t.Fatalf("Decode sessionReport failed: %v", err)
	}
	rep := msg.(SessionReport)
	if len(rep.Sessions) != 1 {
		t.Fatalf("expected 1 reported session, got %d", len(rep.Sessions))
	}
	if r, ok := rep.Find("agent:ui"); !ok || r.State != ReportedRunning {
		t.Fatalf("unexpected reported session: %#v (ok=%v)", r, ok)
	}
}

func TestCodecProtocolConstantsAndNamedAgents(t *testing.T) {
	if CapabilityVersion != 4 {
		t.Fatalf("CapabilityVersion = %d, want 4", CapabilityVersion)
	}
	if ControlSocketPathPrefix != "/projects/daemon/" {
		t.Fatalf("ControlSocketPathPrefix = %q", ControlSocketPathPrefix)
	}
	if ContainerProxyPathPrefix != "/projects/container/" {
		t.Fatalf("ContainerProxyPathPrefix = %q", ContainerProxyPathPrefix)
	}
	if ProvisionCorrelationID != "provision" {
		t.Fatalf("ProvisionCorrelationID = %q", ProvisionCorrelationID)
	}
	if key, err := NamedAgentKey("ui-builder"); err != nil || key != "agent:ui-builder" {
		t.Fatalf("NamedAgentKey(ui-builder) = %q, %v", key, err)
	}
	if name, ok := NamedAgentName("agent:ui-builder"); !ok || name != "ui-builder" {
		t.Fatalf("NamedAgentName(agent:ui-builder) = %q, %v", name, ok)
	}
	if !IsNamedAgentKey("agent:a" + strings.Repeat("b", 31)) {
		t.Fatal("expected 32-char named agent key to be valid")
	}
	invalid := []string{
		"", "front-desk", "desk-agents", "agent:", "agent:Ui", "agent:1ui",
		"agent:-ui", "agent:ui_builder", "agent:ui/builder", "agent:../x",
		"agent:a" + strings.Repeat("b", 32), "Agent:ui-builder",
	}
	for _, k := range invalid {
		if IsNamedAgentKey(k) {
			t.Errorf("expected %q to be invalid named agent key", k)
		}
	}
	if _, err := NamedAgentKey("Bad/Name"); err == nil {
		t.Fatal("expected NamedAgentKey to reject invalid name")
	}
}

func TestCodecMessageTypesAndDecodeErrors(t *testing.T) {
	allMsgs := []Message{
		Hello{}, Heartbeat{}, DaemonLog{}, CommandChunk{Stream: StreamStdout},
		CommandExit{}, ProjectInfo{}, Provisioned{}, ProvisionFailed{},
		AgentActivity{}, ProjectChanged{}, Ack{}, RunCommand{}, Describe{},
		OpenStream{}, SessionCredentials{}, Sessions{}, SessionReport{},
	}
	for _, m := range allMsgs {
		if m.MessageType() == "" {
			t.Fatalf("empty MessageType for %T", m)
		}
		m.isDaemonMessage()
	}
	// Invalid field types for every decoded message type.
	badFrames := []string{
		`{"type":"heartbeat","projectId":123}`,
		`{"type":"clientLog","level":123}`,
		`{"type":"commandChunk","stream":123}`,
		`{"type":"commandExit","exitCode":"x"}`,
		`{"type":"projectInfo","dirty":"yes"}`,
		`{"type":"provisioned","head":1}`,
		`{"type":"provisionFailed","message":1}`,
		`{"type":"agentActivity","at":"x"}`,
		`{"type":"projectChanged","topic":1}`,
		`{"type":"runCommand","argv":"bad"}`,
		`{"type":"describe","correlationId":1}`,
		`{"type":"openStream","nonce":1}`,
		`{"type":"sessionCredentials","credentials":"bad"}`,
		`{"type":"sessions","sessions":"bad"}`,
		`{"type":"sessionReport","sessions":"bad"}`,
	}
	for _, raw := range badFrames {
		msg, err := Decode([]byte(raw))
		if raw == `{"type":"sessionCredentials","credentials":"bad"}` ||
			raw == `{"type":"sessions","sessions":"bad"}` ||
			raw == `{"type":"sessionReport","sessions":"bad"}` {
			if err != nil || msg == nil {
				t.Errorf("tolerant decode failed for %s: %v", raw, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("expected decode error for %s", raw)
		}
	}
	// Encode nil slices on RunCommand / SessionCredentials / SessionReport.
	if b, err := Encode(RunCommand{}); err != nil || !strings.Contains(string(b), `"argv":[]`) {
		t.Fatalf("Encode RunCommand empty: %s %v", b, err)
	}
	if b, err := Encode(SessionCredentials{}); err != nil || !strings.Contains(string(b), `"credentials":[]`) {
		t.Fatalf("Encode SessionCredentials empty: %s %v", b, err)
	}
	if b, err := Encode(SessionReport{}); err != nil || !strings.Contains(string(b), `"sessions":[]`) {
		t.Fatalf("Encode SessionReport empty: %s %v", b, err)
	}
	// Unsupported Message type.
	type fakeMsg struct{ Message }
	if _, err := Encode(fakeMsg{}); err == nil {
		t.Fatalf("expected error encoding unsupported message type")
	}
	// Find miss cases.
	if _, ok := (SessionCredentials{}).Find("missing"); ok {
		t.Fatalf("expected miss")
	}
	if _, ok := (Sessions{}).Find("missing"); ok {
		t.Fatalf("expected miss")
	}
	if _, ok := (SessionReport{}).Find("missing"); ok {
		t.Fatalf("expected miss")
	}
}
