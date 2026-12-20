package workspacemode

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const goserviceTestdataDir = "../../../qits-workspaces-goservice/internal/daemonproto/testdata"

func loadFixtures(t *testing.T, dir, ext string) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(goserviceTestdataDir, dir, "*"+ext))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no fixtures in %s/%s: %v", goserviceTestdataDir, dir, err)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimSuffix(filepath.Base(p), ext)] = b
	}
	return out
}

func TestCodecRoundTripsEveryJavaFixture(t *testing.T) {
	frames := loadFixtures(t, "encode", ".json")
	if len(frames) != 32 {
		t.Errorf("%d encode fixtures, want 32", len(frames))
	}
	seenTypes := map[string]bool{}
	for name, frame := range frames {
		t.Run(name, func(t *testing.T) {
			msg, err := Decode(frame)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			seenTypes[msg.Type()] = true
			again, err := Encode(msg)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if !bytes.Equal(again, frame) {
				t.Errorf("re-encoded mismatch\n got %s\nwant %s", again, frame)
			}
		})
	}
	for _, typ := range []string{
		TypeHello, TypeHeartbeat, TypeClientLog, TypeCommandChunk,
		TypeCommandExit, TypeWorkspaceInfo, TypeProvisioned, TypeProvisionFailed,
		TypeConfigView, TypeGitStatus, TypeAgentActivity, TypeAgentBranch,
		TypeAgentHarnessExit, TypeTranscriptChunk, TypeAck, TypeRunCommand,
		TypeDescribe, TypeDescribeConfig, TypePullBranch, TypeOpenStream,
		TypeTranscriptResync,
	} {
		if !seenTypes[typ] {
			t.Errorf("missing encode fixture for type %s", typ)
		}
	}
}

func TestCodecDecodeMatchesJava(t *testing.T) {
	inputs := loadFixtures(t, "decode", ".json")
	wants := loadFixtures(t, "decode", ".want")
	if len(inputs) != len(wants) || len(inputs) < 30 {
		t.Fatalf("%d inputs, %d wants", len(inputs), len(wants))
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			want := string(wants[name])
			msg, err := Decode(input)
			if want == "error" {
				if err == nil {
					t.Fatalf("decoded %#v, want error", msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			got, err := Encode(msg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("\n got %s\nwant %s", got, want)
			}
		})
	}
}

func TestCodecBuiltFramesMatchJavaFixtures(t *testing.T) {
	frames := loadFixtures(t, "encode", ".json")
	at := time.UnixMilli(1765100000999)
	code := 137
	awaiting, background := false, true
	cases := map[string]Message{
		"ack":       Ack{},
		"heartbeat": Heartbeat{WorkspaceID: S("ws-1")},
		"openStream": OpenStream{
			Nonce: S("n0nce_-AZaz09"),
			Path:  S("/workspaces/daemon/stream/n0nce_-AZaz09"),
		},
		"describe":         Describe{CorrelationID: S("d-1")},
		"describeConfig":   DescribeConfig{CorrelationID: S("cfg-1")},
		"pullBranch":       PullBranch{CorrelationID: S("p-1"), Branch: S("main")},
		"transcriptResync": TranscriptResync{SessionID: S("sess-1"), File: S("main"), Size: 4096},
		"runCommand-empty": RunCommand{CorrelationID: S("c-2")},
		"agentHarnessExit": AgentHarnessExit{
			AgentID:       S("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
			CommandID:     S("cmd-1"),
			AgentType:     S("CLAUDE"),
			Status:        S("SUCCEEDED"),
			ExitCode:      new(int),
			StoppedBy:     S(StoppedBySelf),
			At:            &at,
			RemoteSession: S("session_01abc"),
			RemoteArchive: S("ARCHIVED"),
		},
		"agentActivity-full": AgentActivity{
			CommandID:      S("cmd-1"),
			SessionID:      S("sess-1"),
			State:          S(StateEnded),
			HookEvent:      S(EventOomKilled),
			Source:         S("daemon"),
			TranscriptPath: S("/claude-home/projects/x/sess-1.jsonl"),
			At:             1765100000123,
			ExitCode:       &code,
			Message:        S("killed by the OOM killer"),
			AwaitingInput:  &awaiting,
			AgentID:        S("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
			BackgroundWork: &background,
		},
	}
	for name, msg := range cases {
		got, err := Encode(msg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, frames[name]) {
			t.Errorf("%s:\n got %s\nwant %s", name, got, frames[name])
		}
	}
}

func TestCodecNullVsEmptyStringAndCapabilityVersion(t *testing.T) {
	if CapabilityVersion != 14 {
		t.Fatalf("CapabilityVersion = %d, want 14", CapabilityVersion)
	}
	h := Hello{
		WorkspaceID:       S(""),
		RepoID:            nil,
		CapabilityVersion: CapabilityVersion,
	}
	encoded, err := Encode(h)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"hello","workspaceId":"","repoId":null,"branch":null,"parent":null,"capabilityVersion":14,"daemonVersion":null,"daemonBuildTime":null}`
	if string(encoded) != want {
		t.Errorf("\n got %s\nwant %s", encoded, want)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	dh := decoded.(Hello)
	if dh.WorkspaceID == nil || *dh.WorkspaceID != "" {
		t.Errorf("workspaceId = %v, want pointer to empty string", dh.WorkspaceID)
	}
	if dh.RepoID != nil {
		t.Errorf("repoId = %v, want nil", dh.RepoID)
	}
}

func TestCodecWorkspaceChangedAndOpenStreamTarget(t *testing.T) {
	wc := WorkspaceChanged{WorkspaceID: S("ws-1"), Topic: S("COMMANDS")}
	b, err := Encode(wc)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"workspaceChanged","workspaceId":"ws-1","topic":"COMMANDS"}` {
		t.Errorf("got %s", b)
	}
	back, err := Decode(b)
	if err != nil || V(back.(WorkspaceChanged).Topic) != "COMMANDS" {
		t.Fatalf("got %#v, err=%v", back, err)
	}

	osMsg, err := Decode([]byte(`{"type":"openStream","nonce":"n1","path":"/p","target":"API"}`))
	if err != nil {
		t.Fatalf("openStream target API: %v", err)
	}
	if osMsg.(OpenStream).Target != TargetAPI {
		t.Errorf("target = %q, want %q", osMsg.(OpenStream).Target, TargetAPI)
	}
	if _, err := Decode([]byte(`{"type":"openStream","nonce":"n1","path":"/p","target":"UNKNOWN"}`)); err == nil {
		t.Error("expected error for unknown OpenStream target")
	}
}

func TestCodecRefusesInvalidEncodeAndDecode(t *testing.T) {
	for name, m := range map[string]Message{
		"bad stream":       CommandChunk{Stream: "stdout"},
		"bad target":       OpenStream{Target: "EDITOR"},
		"bad chunk file":   TranscriptChunk{SessionID: S("s"), File: S("../x")},
		"bad chunk sess":   TranscriptChunk{SessionID: S("a..b"), File: S("main")},
		"no chunk session": TranscriptChunk{File: S("main")},
		"negative offset":  TranscriptChunk{SessionID: S("s"), File: S("main"), Offset: -1},
		"negative size":    TranscriptResync{SessionID: S("s"), File: S("main"), Size: -1},
		"bad resync file":  TranscriptResync{SessionID: S("s"), File: S("subagents/x")},
	} {
		if b, err := Encode(m); err == nil {
			t.Errorf("%s: encoded %s", name, b)
		}
	}
	for _, in := range []string{``, `null`, `[]`, `"hello"`, `{`, `{"type":7}`} {
		if m, err := Decode([]byte(in)); err == nil {
			t.Errorf("%q decoded %#v", in, m)
		}
	}
}

func TestCodecStringEscapesAndNumbers(t *testing.T) {
	got := string(appendJSONString(nil, "a\"\\/\b\f\n\r\t\x00\x1f\x7f<>&\u2028é\xff"))
	want := "\"a\\\"\\\\/\\b\\f\\n\\r\\t\\u0000\\u001F\x7f<>&\u2028é\uFFFD\""
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	for in, want := range map[string]int{
		"5": 5, "4294967301": 5, "13.9": 13, "-2.5": -2,
		"1e3": 1000, "1e20": 2147483647, "-1e20": -2147483648,
	} {
		if got := intOf(json.Number(in)); got != want {
			t.Errorf("intOf(%s) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int64{
		"9007199254740993": 9007199254740993, "2.9": 2,
		"1e30": 9223372036854775807, "-1e30": -9223372036854775808,
	} {
		if got := longOf(json.Number(in)); got != want {
			t.Errorf("longOf(%s) = %d, want %d", in, got, want)
		}
	}
}
