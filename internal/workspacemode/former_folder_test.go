package workspacemode

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

const formerSession = "00000000-0000-4000-8000-000000000042"

// movedAgents is a runtime whose checkout was at /workspace/base before the workspace was filled.
type movedAgents struct {
	t        *testing.T
	rt       *AgentRuntime
	commands *covARFakeAgentCommands
	fx       covARRepoFixture
	memory   *MemoryFiles
}

func newMovedAgents(t *testing.T) *movedAgents {
	t.Helper()
	x := &movedAgents{t: t, fx: covARSetupRepo(t), commands: &covARFakeAgentCommands{chatSendOK: true, keystrokesOK: true}}
	x.rt, _, _, _, _ = covARNewHarness(t, x.fx, x.commands, nil, false)
	x.memory = NewMemoryFiles(x.fx.claudeMount, slog.New(slog.NewTextHandler(io.Discard, nil)))
	x.rt.memory, x.rt.formerBase = x.memory, "/workspace/base"
	return x
}

// file is a file in Claude Code's folder for a working directory.
func (x *movedAgents) file(directory string, name ...string) string {
	return filepath.Join(append([]string{x.fx.claudeMount, ".claude", "projects", claudeFolder(directory)}, name...)...)
}

func (x *movedAgents) has(directory, name, want string) {
	x.t.Helper()
	got, err := os.ReadFile(x.file(directory, "memory", name))
	if err != nil || string(got) != want {
		x.t.Errorf("%s of %s is %q, not %q (%v)", name, directory, got, want, err)
	}
}

func (x *movedAgents) start(req AgentStartRequest) AgentStarted {
	x.t.Helper()
	req.Mode = apigen.AgentLaunchModeInteractive
	started, err := x.rt.Start(req)
	if err != nil {
		x.t.Fatal(err)
	}
	return started
}

func TestAnAgentKeepsItsSessionWhenTheCheckoutMoves(t *testing.T) {
	x := newMovedAgents(t)
	writeTestFile(t, x.file("/workspace/base", formerSession+".jsonl"), "{\"type\":\"user\"}\n")
	writeTestFile(t, x.file("/workspace/base", formerSession, "subagents", "agent-1.jsonl"), "{}\n")
	writeTestFile(t, x.file("/workspace/base", "another.jsonl"), "{}\n")

	// Restorable: the host would be asked for its copy, were the session not found here.
	if started := x.start(AgentStartRequest{AgentID: "desk", Standing: true, Restorable: true, SessionID: formerSession}); !started.Resumed {
		t.Fatalf("the session was not resumed: %+v", started)
	}
	for _, name := range []string{formerSession + ".jsonl", filepath.Join(formerSession, "subagents", "agent-1.jsonl")} {
		former, err := os.Stat(x.file("/workspace/base", name))
		if err != nil {
			t.Fatal(err)
		}
		// The same file and no copy, so its size costs nothing.
		if now, err := os.Stat(x.file(x.fx.base, name)); err != nil || !os.SameFile(former, now) {
			t.Errorf("%s was not linked: %v", name, err)
		}
	}
	if there(x.file(x.fx.base, "another.jsonl")) {
		t.Error("the session of another agent was taken over")
	}
}

func TestAnAgentKeepsItsMemoryWhenTheCheckoutMoves(t *testing.T) {
	x := newMovedAgents(t)
	writeTestFile(t, x.file("/workspace/base", "memory", "MEMORY.md"), "- [Style](style.md)\n- [Tests](tests.md)\n")
	writeTestFile(t, x.file("/workspace/base", "memory", "style.md"), "short")
	writeTestFile(t, x.file("/workspace/base", "memory", "tests.md"), "first")
	written := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(x.file("/workspace/base", "memory", "tests.md"), written, written); err != nil {
		t.Fatal(err)
	}
	// Claude Code makes an empty one at each start.
	if err := os.MkdirAll(x.file(x.fx.base, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	x.start(AgentStartRequest{AgentID: "desk", Standing: true})
	x.has(x.fx.base, "MEMORY.md", "- [Style](style.md)\n- [Tests](tests.md)\n")
	x.has(x.fx.base, "style.md", "short")
	// Its time decides which of two edits wins between machines.
	if info, err := os.Stat(x.file(x.fx.base, "memory", "tests.md")); err != nil || !info.ModTime().Equal(written) {
		t.Errorf("tests.md has another time: %v", err)
	}

	// From here on each side has its own: an edit stays on its side, and a deleted file stays deleted.
	writeTestFile(t, x.file(x.fx.base, "memory", "style.md"), "long")
	writeTestFile(t, x.file("/workspace/base", "memory", "late.md"), "late")
	if err := os.Remove(x.file(x.fx.base, "memory", "tests.md")); err != nil {
		t.Fatal(err)
	}
	x.start(AgentStartRequest{AgentID: "other", Standing: true})
	x.has("/workspace/base", "style.md", "short")
	x.has(x.fx.base, "style.md", "long")
	if there(x.file(x.fx.base, "memory", "tests.md")) || there(x.file(x.fx.base, "memory", "late.md")) {
		t.Error("the memory was taken over twice")
	}
	// The other machines learn of it, as the note is a memory file.
	list, err := x.memory.List()
	if err != nil {
		t.Fatal(err)
	}
	noted := false
	for _, file := range list.Files {
		noted = noted || file.Path == claudeFolder(x.fx.base)+"/qits-taken-over-workspace-base.md"
	}
	if !noted || !list.Complete {
		t.Errorf("the note is not carried to other machines: %+v", list)
	}
}

// The desk (/workspace) and the project's agents (/workspace/base) had a folder each and now have one.
func TestTheMemoryOfTheDeskAndTheAgentsComesTogether(t *testing.T) {
	x := newMovedAgents(t)
	writeTestFile(t, x.file("/workspace/base", "memory", "MEMORY.md"), "# Memory\n- [Style](style.md)\n- [Same](same.md)\n")
	writeTestFile(t, x.file("/workspace/base", "memory", "style.md"), "of the agents")
	writeTestFile(t, x.file("/workspace/base", "memory", "same.md"), "same")
	writeTestFile(t, x.file("/workspace", "memory", "MEMORY.md"), "# Memory\n- [Style](style.md)\n- [Same](same.md)\n- [Desk](desk.md)")
	writeTestFile(t, x.file("/workspace", "memory", "style.md"), "of the desk")
	writeTestFile(t, x.file("/workspace", "memory", "same.md"), "same")
	writeTestFile(t, x.file("/workspace", "memory", "desk.md"), "desk")

	x.start(AgentStartRequest{AgentID: "agent", Standing: true})
	x.rt.formerBase = "/workspace"
	x.start(AgentStartRequest{AgentID: "desk", Standing: true})

	x.has(x.fx.base, "style.md", "of the agents")
	x.has(x.fx.base, "style-workspace.md", "of the desk")
	x.has(x.fx.base, "desk.md", "desk")
	x.has(x.fx.base, "MEMORY.md", "- [More memory](MEMORY-workspace.md): the index of what was remembered in the folder -workspace\n"+
		"# Memory\n- [Style](style.md)\n- [Same](same.md)\n")
	x.has(x.fx.base, "MEMORY-workspace.md", "# Memory\n- [Style](style-workspace.md)\n- [Same](same.md)\n- [Desk](desk.md)")
	if there(x.file(x.fx.base, "memory", "same-workspace.md")) {
		t.Error("a file that both had is there twice")
	}
}

// One file that is no text stops nothing: were the takeover not noted, what an agent deleted would come back.
func TestAnUnreadableMemoryFileIsLeftOut(t *testing.T) {
	x := newMovedAgents(t)
	const broken = "\xff\xfe"
	for name, text := range map[string]string{"MEMORY.md": "- [Style](style.md)\n", "bad.md": broken, "style.md": "short", "tests.md": "first"} {
		writeTestFile(t, x.file("/workspace/base", "memory", name), text)
	}
	for _, name := range []string{"MEMORY.md", "style.md"} {
		writeTestFile(t, x.file(x.fx.base, "memory", name), broken)
	}
	x.start(AgentStartRequest{AgentID: "desk", Standing: true})
	x.has(x.fx.base, "tests.md", "first")
	x.has(x.fx.base, "style.md", broken)
	x.has(x.fx.base, "style-workspace-base.md", "short")
	x.has(x.fx.base, "MEMORY-workspace-base.md", "- [Style](style-workspace-base.md)\n")
	if there(x.file(x.fx.base, "memory", "bad.md")) {
		t.Error("a file that is no text was taken over")
	}
	if err := os.Remove(x.file(x.fx.base, "memory", "tests.md")); err != nil {
		t.Fatal(err)
	}
	x.start(AgentStartRequest{AgentID: "other", Standing: true})
	if there(x.file(x.fx.base, "memory", "tests.md")) {
		t.Error("a deleted memory came back")
	}
}

func TestWhoTakesNothingOver(t *testing.T) {
	x := newMovedAgents(t)
	writeTestFile(t, x.file("/workspace/base", formerSession+".jsonl"), "{}\n")
	writeTestFile(t, x.file("/workspace/base", "memory", "style.md"), "short")

	// An agent with a worktree of its own keeps its path.
	x.start(AgentStartRequest{AgentID: "worker", WorkID: "w-1", WrapperBranch: "ticket/w-1", SessionID: formerSession})
	// Another harness has no folder there.
	x.start(AgentStartRequest{AgentID: "agy", Standing: true, Harness: apigen.AgentTypeAgy, AgyTermsAccepted: true, SessionID: formerSession})
	// In a workspace that was not filled the path is the former one still.
	x.rt.formerBase = ""
	x.start(AgentStartRequest{AgentID: "old", Standing: true, SessionID: formerSession})

	folders, err := os.ReadDir(x.file(""))
	if err != nil || len(folders) != 1 {
		t.Errorf("folders were made: %v, %v", folders, err)
	}
}

// Kimi ends at once when it is told to resume a session of another directory.
func TestAKimiSessionOfTheFormerPathIsNotResumed(t *testing.T) {
	x := newMovedAgents(t)
	kimi := codingagents.NewKimiCodeAgent()
	for directory, session := range map[string]string{"/workspace/base": "session_former", x.fx.base: "session_now"} {
		writeTestFile(t, filepath.Join(x.fx.claudeMount, ".kimi-code", kimi.TranscriptPath(directory, session)), "{}\n")
	}
	if x.rt.SessionFilesExist(apigen.AgentTypeKimi, x.fx.base, "session_former") {
		t.Error("a session of the former path would be resumed")
	}
	if !x.rt.SessionFilesExist(apigen.AgentTypeKimi, x.fx.base, "session_now") {
		t.Error("a session of this path would not be resumed")
	}
}

func TestTheFormerPathOfEachKindOfWorkspace(t *testing.T) {
	x := newFilledWorkspace(t)
	if got := x.runtime("", "").formerBase(); got != x.path() {
		t.Errorf("the agents' former path is %q", got)
	}
	if got := x.runtime(CheckoutRelease, "").formerBase(); got != x.ws {
		t.Errorf("the desk's former path is %q", got)
	}
	x.ws = t.TempDir()
	if got := x.runtime("", "").formerBase(); got != "" {
		t.Errorf("a workspace that was not filled has the former path %q", got)
	}
}
