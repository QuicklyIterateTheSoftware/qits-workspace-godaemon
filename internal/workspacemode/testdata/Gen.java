import com.fasterxml.jackson.databind.ObjectMapper;
import eu.wohlben.qits.workspacedaemon.protocol.*;
import io.vertx.core.json.JsonObject;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Writes the frame fixtures of qits-workspaces-goservice's internal/daemonproto from the released
 * qits-workspace-daemon-protocol jar. Throwaway: not committed anywhere.
 *
 * encode/NAME.json  the frame as the host encodes it (Jackson over DaemonCodec.encode); checked
 *                   to equal what the daemon encodes (Vert.x JsonObject over the same map).
 * decode/NAME.json  an input frame; decode/NAME.want is Java's re-encode of its decode, or
 *                   "error" when DaemonCodec.decode refuses it.
 */
public class Gen {
  static final ObjectMapper MAPPER = new ObjectMapper();

  public static void main(String[] args) throws Exception {
    Path out = Path.of(args[0]);
    Files.createDirectories(out.resolve("encode"));
    Files.createDirectories(out.resolve("decode"));

    String tricky =
        "line1\nline2\t\"quoted\" \\ back/slash <tag> & 'apos' ü € 😀"
            + " \u0000 \u0001 \b \f \r \u001f \u007f \u0080     ﻿";

    Map<String, DaemonMessage> frames = new LinkedHashMap<>();
    frames.put(
        "hello",
        new Hello("ws-1", "repo-1", "feature", "main", 14, "2026.1207.54643", "2026-12-07T05:46:43Z"));
    frames.put("hello-nulls", new Hello("ws-1", "repo-1", null, null, 10, null, null));
    frames.put("heartbeat", new Heartbeat("ws-1"));
    frames.put("clientLog", new DaemonLog("INFO", tricky));
    frames.put("clientLog-nulls", new DaemonLog(null, null));
    frames.put("commandChunk-stdout", new CommandChunk("c-1", Stream.STDOUT, "hi\n"));
    frames.put("commandChunk-stderr", new CommandChunk("provision", Stream.STDERR, tricky));
    frames.put("commandExit", new CommandExit("c-1", 137));
    frames.put("commandExit-negative", new CommandExit("c-2", -1));
    frames.put(
        "workspaceInfo", new WorkspaceInfo("ws-1", "repo-1", null, null, "deadbeef", true));
    frames.put("provisioned", new Provisioned("ws-1", "0123456789abcdef"));
    frames.put("provisionFailed", new ProvisionFailed("ws-1", "clone failed: exit 128"));
    frames.put(
        "configView",
        new ConfigView("ws-1", "cfg-1", "{\"components\":[{\"id\":\"a\",\"path\":\"x/y\"}]}", null));
    frames.put("configView-warning", new ConfigView("ws-1", "cfg-2", "{}", "invalid qits config"));
    frames.put("gitStatus", new GitStatus("ws-1", false, ""));
    frames.put(
        "agentActivity-minimal",
        new AgentActivity("cmd-1", "sess-1", "BUSY", "UserPromptSubmit", "claude", null, 1765100000123L));
    frames.put(
        "agentActivity-full",
        new AgentActivity(
            "cmd-1",
            "sess-1",
            "ENDED",
            "OomKilled",
            "daemon",
            "/claude-home/projects/x/sess-1.jsonl",
            1765100000123L,
            137,
            "killed by the OOM killer",
            false,
            "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
            true));
    frames.put(
        "agentActivity-awaiting",
        new AgentActivity("cmd-2", null, "WAITING", "Notification", null, null, 0L, true));
    frames.put(
        "agentBranchPushed",
        new AgentBranchPushed(
            "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "qits-qits", "ticket/qits-3342", "cafebabe"));
    frames.put(
        "agentHarnessExit",
        new AgentHarnessExit(
            "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
            "cmd-1",
            "CLAUDE",
            "SUCCEEDED",
            0,
            AgentHarnessExit.SELF,
            Instant.ofEpochMilli(1765100000999L),
            "session_01abc",
            "ARCHIVED"));
    frames.put(
        "agentHarnessExit-nulls",
        new AgentHarnessExit("a-1", "cmd-1", "KIMI", "FAILED", null, AgentHarnessExit.KILLED, null));
    frames.put(
        "transcriptChunk",
        new TranscriptChunk(
            "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
            "cmd-1",
            "sess-1",
            "main",
            9007199254740993L,
            "{\"type\":\"user\",\"text\":\"" + "é\\n" + "\"}\n"));
    frames.put(
        "transcriptChunk-sidechain",
        new TranscriptChunk(null, "cmd-1", "sess.1_x-2", "subagents/agent-a1_b-2.jsonl", 0L, ""));
    frames.put("ack", new Ack());
    List<String> argv = new ArrayList<>(List.of("git", "status", "--porcelain"));
    Map<String, String> env = new LinkedHashMap<>();
    env.put("ZED", "1");
    env.put("ALPHA", tricky);
    env.put("MID", "");
    frames.put("runCommand", new RunCommand("c-1", argv, "/workspace", env));
    frames.put("runCommand-empty", new RunCommand("c-2", null, null, null));
    frames.put("describe", new Describe("d-1"));
    frames.put("describeConfig", new DescribeConfig("cfg-1"));
    frames.put("pullBranch", new PullBranch("p-1", "main"));
    frames.put("pullBranch-nulls", new PullBranch(null, null));
    frames.put(
        "openStream",
        new OpenStream("n0nce_-AZaz09", "/workspaces/daemon/stream/n0nce_-AZaz09", StreamTarget.API));
    frames.put("transcriptResync", new TranscriptResync("sess-1", "main", 4096L));

    for (Map.Entry<String, DaemonMessage> e : frames.entrySet()) {
      Map<String, Object> map = DaemonCodec.encode(e.getValue());
      String host = MAPPER.writeValueAsString(map);
      String daemon = new JsonObject(map).encode();
      if (!host.equals(daemon)) {
        throw new IllegalStateException(e.getKey() + ": host " + host + " daemon " + daemon);
      }
      // The frame must decode back to the same bytes.
      @SuppressWarnings("unchecked")
      String again =
          MAPPER.writeValueAsString(DaemonCodec.encode(DaemonCodec.decode(MAPPER.readValue(host, Map.class))));
      if (!again.equals(host)) {
        throw new IllegalStateException(e.getKey() + ": round trip " + again);
      }
      Files.writeString(out.resolve("encode/" + e.getKey() + ".json"), host, StandardCharsets.UTF_8);
    }

    Map<String, String> inputs = new LinkedHashMap<>();
    inputs.put("reordered-extra-keys", "{\"head\":\"abc\",\"unknown\":[1,{\"x\":null}],\"workspaceId\":\"ws-1\",\"type\":\"provisioned\"}");
    inputs.put("whitespace", " {\n \"type\" : \"heartbeat\" ,\t\"workspaceId\" : \"ws-1\"\n} ");
    inputs.put("escaped-input", "{\"type\":\"clientLog\",\"level\":\"WARN\",\"message\":\"\\u0041\\/\\ud83d\\ude00\\u2028\"}");
    inputs.put("number-as-string-field", "{\"type\":\"heartbeat\",\"workspaceId\":42}");
    inputs.put("bool-as-string-field", "{\"type\":\"heartbeat\",\"workspaceId\":true}");
    inputs.put("hello-capability-missing", "{\"type\":\"hello\",\"workspaceId\":\"ws-1\"}");
    inputs.put("hello-capability-string", "{\"type\":\"hello\",\"workspaceId\":\"ws-1\",\"capabilityVersion\":\"14\"}");
    inputs.put("hello-capability-fraction", "{\"type\":\"hello\",\"capabilityVersion\":13.9}");
    inputs.put("workspaceInfo-dirty-string", "{\"type\":\"workspaceInfo\",\"dirty\":\"true\"}");
    inputs.put("agentActivity-awaiting-string", "{\"type\":\"agentActivity\",\"commandId\":\"c\",\"state\":\"IDLE\",\"at\":5,\"awaitingInput\":\"yes\",\"exitCode\":\"1\"}");
    inputs.put("agentActivity-at-missing", "{\"type\":\"agentActivity\",\"commandId\":\"c\",\"state\":\"IDLE\"}");
    inputs.put("agentHarnessExit-at-string", "{\"type\":\"agentHarnessExit\",\"agentId\":\"a\",\"at\":\"5\"}");
    inputs.put("runCommand-argv-not-list", "{\"type\":\"runCommand\",\"correlationId\":\"c\",\"argv\":\"git\",\"env\":[1]}");
    inputs.put("runCommand-env-values", "{\"type\":\"runCommand\",\"correlationId\":\"c\",\"argv\":[\"a\",7,true],\"env\":{\"B\":\"2\",\"A\":3,\"C\":false}}");
    inputs.put("openStream-target-api", "{\"type\":\"openStream\",\"nonce\":\"n\",\"path\":\"/p\",\"target\":\"API\"}");
    inputs.put("openStream-target-blank", "{\"type\":\"openStream\",\"nonce\":\"n\",\"path\":\"/p\",\"target\":\"  \"}");
    inputs.put("openStream-target-editor", "{\"type\":\"openStream\",\"nonce\":\"n\",\"path\":\"/p\",\"target\":\"EDITOR\"}");
    inputs.put("commandChunk-no-stream", "{\"type\":\"commandChunk\",\"correlationId\":\"c\",\"text\":\"x\"}");
    inputs.put("commandChunk-bad-stream", "{\"type\":\"commandChunk\",\"correlationId\":\"c\",\"stream\":\"stdout\",\"text\":\"x\"}");
    inputs.put("no-type", "{\"workspaceId\":\"ws-1\"}");
    inputs.put("null-type", "{\"type\":null}");
    inputs.put("unknown-type", "{\"type\":\"editorState\"}");
    inputs.put("removed-type-startDaemon", "{\"type\":\"startDaemon\",\"serviceId\":\"x\"}");
    inputs.put("transcriptChunk-no-offset", "{\"type\":\"transcriptChunk\",\"commandId\":\"c\",\"sessionId\":\"s\",\"file\":\"main\",\"data\":\"x\"}");
    inputs.put("transcriptChunk-negative-offset", "{\"type\":\"transcriptChunk\",\"sessionId\":\"s\",\"file\":\"main\",\"offset\":-1,\"data\":\"x\"}");
    inputs.put("transcriptChunk-no-data", "{\"type\":\"transcriptChunk\",\"sessionId\":\"s\",\"file\":\"main\",\"offset\":0}");
    inputs.put("transcriptChunk-bad-file", "{\"type\":\"transcriptChunk\",\"sessionId\":\"s\",\"file\":\"../etc/passwd\",\"offset\":0,\"data\":\"x\"}");
    inputs.put("transcriptChunk-bad-session", "{\"type\":\"transcriptChunk\",\"sessionId\":\"a..b\",\"file\":\"main\",\"offset\":0,\"data\":\"x\"}");
    inputs.put("transcriptChunk-session-slash", "{\"type\":\"transcriptChunk\",\"sessionId\":\"a/b\",\"file\":\"main\",\"offset\":0,\"data\":\"x\"}");
    inputs.put("transcriptChunk-offset-string", "{\"type\":\"transcriptChunk\",\"sessionId\":\"s\",\"file\":\"main\",\"offset\":\"0\",\"data\":\"x\"}");
    inputs.put("transcriptResync-negative", "{\"type\":\"transcriptResync\",\"sessionId\":\"s\",\"file\":\"main\",\"size\":-5}");
    inputs.put("transcriptResync-subagent", "{\"type\":\"transcriptResync\",\"sessionId\":\"s\",\"file\":\"subagents/agent-x.jsonl\",\"size\":5}");
    inputs.put("transcriptResync-subagent-bad", "{\"type\":\"transcriptResync\",\"sessionId\":\"s\",\"file\":\"subagents/x.jsonl\",\"size\":5}");
    inputs.put("ack-with-fields", "{\"type\":\"ack\",\"workspaceId\":\"ws-1\"}");

    for (Map.Entry<String, String> e : inputs.entrySet()) {
      String want;
      try {
        @SuppressWarnings("unchecked")
        Map<String, Object> map = MAPPER.readValue(e.getValue(), Map.class);
        want = MAPPER.writeValueAsString(DaemonCodec.encode(DaemonCodec.decode(map)));
      } catch (Exception refused) {
        want = "error";
      }
      Files.writeString(out.resolve("decode/" + e.getKey() + ".json"), e.getValue(), StandardCharsets.UTF_8);
      Files.writeString(out.resolve("decode/" + e.getKey() + ".want"), want, StandardCharsets.UTF_8);
    }
    System.out.println(frames.size() + " encode fixtures, " + inputs.size() + " decode fixtures");
  }
}
