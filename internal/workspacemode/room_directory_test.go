package workspacemode

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// rooms is the workspace in which the refinement sessions of all projects run.
type rooms struct {
	*movedAgents
	others string
	log    *bytes.Buffer
}

func newRooms(t *testing.T) *rooms {
	t.Helper()
	x := &rooms{movedAgents: newMovedAgents(t), others: t.TempDir(), log: &bytes.Buffer{}}
	x.rt.formerBase = ""
	x.settle(x.rt)
	return x
}

func (x *rooms) settle(rt *AgentRuntime) {
	rt.readOnly, rt.otherProjects, rt.logger = true, x.others, slog.New(slog.NewTextHandler(x.log, nil))
	x.rt = rt
}

// checkOut makes the checkout of a project.
func (x *rooms) checkOut(slug string) string {
	x.t.Helper()
	dir := filepath.Join(x.others, slug)
	writeTestFile(x.t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeTestFile(x.t, filepath.Join(dir, "CLAUDE.md"), "of "+slug)
	return dir
}

// newDaemon is a new process on the same volumes.
func (x *rooms) newDaemon() {
	x.t.Helper()
	x.commands = &covARFakeAgentCommands{chatSendOK: true, keystrokesOK: true}
	rt, _, _, _, _ := covARNewHarness(x.t, x.fx, x.commands, nil, false)
	x.settle(rt)
}

func (x *rooms) stop() {
	x.t.Helper()
	x.commands.store.Update(x.commands.lastCommandID, func(c commands.Command) commands.Command {
		c.Status = apigen.CommandStatusExited
		return c
	})
}

func (x *rooms) room(project, session string) AgentStarted {
	x.t.Helper()
	return x.start(AgentStartRequest{AgentID: "room", Standing: true, Harness: apigen.AgentTypeClaude, Restorable: session != "",
		Project: project, SessionID: session})
}

// startsIn checks where the answer, the view and the harness itself are.
func (x *rooms) startsIn(started AgentStarted, dir string) {
	x.t.Helper()
	view, err := x.rt.View(started.AgentID)
	if err != nil || started.Path != dir || view.Path != dir || !strings.HasPrefix(x.commands.lastScript, "cd -- '"+dir+"' ") {
		x.t.Fatalf("starts in %s, is shown in %s and runs %.80q, want %s (%v)", started.Path, view.Path, x.commands.lastScript, dir, err)
	}
}

func (x *rooms) warned(want string) {
	x.t.Helper()
	if got := x.log.String(); (want == "") != (got == "" || !strings.Contains(got, "level=WARN")) || !strings.Contains(got, want) {
		x.t.Fatalf("logged %q, want %q", got, want)
	}
	x.log.Reset()
}

func TestARoomStartsInTheCheckoutOfItsProject(t *testing.T) {
	x := newRooms(t)
	nodes := x.checkOut("nodes")
	x.startsIn(x.room("nodes", ""), nodes)
	x.startsIn(x.start(AgentStartRequest{AgentID: "desk", Standing: true, Harness: apigen.AgentTypeClaude}), x.fx.base)
	x.warned("")
	raw, err := os.ReadFile(filepath.Join(x.fx.agentsRoot, "desk", AgentMetadataFile))
	if err != nil || strings.Contains(string(raw), "project") {
		t.Errorf("the desk's file is another one than before: %s %v", raw, err)
	}
	// A new daemon shows it there before it starts again.
	x.newDaemon()
	if view, err := x.rt.View("room"); err != nil || view.Path != nodes {
		t.Fatalf("after a restart it is shown in %s, %v", view.Path, err)
	}
	if got := x.rt.StandingPath("desk"); got != x.fx.base {
		t.Fatalf("the desk is in %s", got)
	}
}

func TestAnAgentWithAWorktreeIgnoresTheProject(t *testing.T) {
	x := newRooms(t)
	x.checkOut("nodes")
	x.rt.readOnly = false
	started := x.start(AgentStartRequest{AgentID: "worker", WorkID: "w-1", WrapperBranch: "ticket/w-1", Project: "nodes"})
	if want, _ := x.rt.worktrees.WrapperDir("worker"); started.Path != want {
		t.Fatalf("starts in %s, want %s", started.Path, want)
	}
}

func TestWithoutTheProjectsCheckoutARoomStartsInTheOwn(t *testing.T) {
	x := newRooms(t)
	real := x.checkOut("real")
	if err := os.Symlink(real, filepath.Join(x.others, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(x.others, "bare"), 0o755); err != nil {
		t.Fatal(err)
	}
	for project, why := range map[string]string{"missing": "no checkout", "linked": "no checkout", "bare": "no checkout",
		"../real": "no slug", "real/": "no slug", "..": "no slug"} {
		x.startsIn(x.room(project, ""), x.fx.base)
		x.warned(why)
		x.stop()
	}
	x.rt.otherProjects = "" // a workspace that has no other projects
	x.startsIn(x.room("real", ""), x.fx.base)
	x.warned("no checkout")
}

func TestARoomResumesInTheSameDirectory(t *testing.T) {
	x := newRooms(t)
	nodes := x.checkOut("nodes")
	x.startsIn(x.room("nodes", ""), nodes)
	writeTestFile(t, x.file(nodes, formerSession+".jsonl"), "{}\n")
	for _, again := range []func(){x.stop, x.newDaemon} {
		again()
		started := x.room("nodes", formerSession)
		if !started.Resumed || !started.Launched {
			t.Fatalf("the session was not resumed: %+v", started)
		}
		x.startsIn(started, nodes)
	}
}

// The session goes along to the project's checkout, back when that is missing, and there again.
func TestASessionFollowsItsRoom(t *testing.T) {
	x := newRooms(t)
	writeTestFile(t, x.file(x.fx.base, formerSession+".jsonl"), "{}\n")
	resumes := func(project, dir string) {
		t.Helper()
		started := x.room(project, formerSession)
		if !started.Resumed {
			t.Fatalf("the session was not resumed: %+v", started)
		}
		x.startsIn(started, dir)
		// What is said there is in the session wherever it goes on.
		f, err := os.OpenFile(x.file(dir, formerSession+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("{}\n")
		_ = f.Close()
		x.stop()
	}
	resumes("nodes", x.fx.base)
	nodes := x.checkOut("nodes")
	resumes("nodes", nodes)
	if err := os.RemoveAll(nodes); err != nil {
		t.Fatal(err)
	}
	resumes("nodes", x.fx.base)
	x.checkOut("nodes")
	resumes("nodes", nodes)
	if raw, err := os.ReadFile(x.file(nodes, formerSession+".jsonl")); err != nil || strings.Count(string(raw), "{}") != 5 {
		t.Fatalf("the session is %q, %v", raw, err)
	}
}

func TestASessionThatBeganInTheProjectsCheckoutComesBack(t *testing.T) {
	for name, project := range map[string]string{"its checkout is missing": "nodes", "an older qits-workspaces names none": ""} {
		t.Run(name, func(t *testing.T) {
			x := newRooms(t)
			nodes := x.checkOut("nodes")
			x.startsIn(x.room("nodes", ""), nodes)
			writeTestFile(t, x.file(nodes, formerSession+".jsonl"), "{}\n")
			if err := os.RemoveAll(nodes); err != nil {
				t.Fatal(err)
			}
			x.newDaemon()
			started := x.room(project, formerSession)
			if !started.Resumed {
				t.Fatalf("the session was not resumed: %+v", started)
			}
			x.startsIn(started, x.fx.base)
		})
	}
}

func TestARunningRoomKeepsItsDirectory(t *testing.T) {
	x := newRooms(t)
	x.startsIn(x.room("nodes", ""), x.fx.base)
	nodes := x.checkOut("nodes")
	attached := x.room("nodes", "")
	if attached.Launched {
		t.Fatal("a second harness was started")
	}
	x.startsIn(attached, x.fx.base)
	x.stop()
	x.startsIn(x.room("nodes", ""), nodes)
}

// Kimi ends at once when it is told to resume a session of another directory, and the project's checkout
// may be missing at the next start.
func TestAKimiRoomStaysInTheOwnCheckout(t *testing.T) {
	x := newRooms(t)
	x.checkOut("nodes")
	if got := x.rt.standingDirectoryLocked(&runtimeAgent{agentID: "kimi", harness: apigen.AgentTypeKimi}, "nodes"); got != x.fx.base {
		t.Errorf("Kimi starts in %s", got)
	}
	if got := x.rt.standingDirectoryLocked(&runtimeAgent{agentID: "agy", harness: apigen.AgentTypeAgy}, "nodes"); got != filepath.Join(x.others, "nodes") {
		t.Errorf("Antigravity starts in %s", got)
	}
	writeTestFile(t, filepath.Join(x.fx.claudeMount, ".kimi-code", codingagents.NewKimiCodeAgent().TranscriptPath(x.fx.base, "session_now")), "{}\n")
	if !x.rt.SessionFilesExist(apigen.AgentTypeKimi, x.fx.base, "session_now") {
		t.Error("its session would not be resumed")
	}
}

func TestTheFilesOfARoomAreThoseOfItsCheckout(t *testing.T) {
	x := newRooms(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(x.rt.worktrees, nil)
	api.WireAgents(x.rt, nil, nil, nil, nil, nil, "", nil)
	root := func() string {
		t.Helper()
		bundle, root, err := api.filesOf("room")
		if err != nil || bundle.root != root {
			t.Fatalf("%+v %s %v", bundle, root, err)
		}
		return root
	}
	x.room("nodes", "")
	if got := root(); got != x.fx.base {
		t.Fatalf("the files are of %s", got)
	}
	nodes := x.checkOut("nodes")
	x.stop()
	x.room("nodes", "")
	if got := root(); got != nodes {
		t.Fatalf("the files are of %s", got)
	}
}

// Only the workspace that keeps the other projects' checkouts tells its agents of them, and it tells the
// directory that they are in.
func TestTheRuntimeKnowsWhereTheOtherProjectsAre(t *testing.T) {
	x := newFilledWorkspace(t)
	filled := x.runtime(CheckoutRelease, "")
	if got := filled.otherProjectsDir(); got != x.path() {
		t.Errorf("in a filled workspace they are in %q, not %q", got, x.path())
	}
	if got := (&Runtime{}).otherProjectsDir(); got != OtherProjectsDir {
		t.Errorf("in another they are in %q", got)
	}
	rt, _, _ := releaseRuntime(t)
	if rt.agents.otherProjects != "" {
		t.Errorf("a workspace without them has them in %q", rt.agents.otherProjects)
	}
	rt.otherProjects, rt.opts.OtherProjectsDir = NewOtherProjects(OtherProjectsConfig{}), "/others"
	rt.wireCommands(rt.worktrees)
	if rt.agents.otherProjects != "/others" {
		t.Errorf("they are in %q", rt.agents.otherProjects)
	}
}

func TestTheProjectOfAStart(t *testing.T) {
	req, err := parseStartRequest(membersOf(t, `{"agentId":"a","standing":true,"project":"nodes"}`))
	if err != nil || req.Project != "nodes" {
		t.Errorf("%+v %v", req, err)
	}
	if req, err = parseStartRequest(membersOf(t, `{"agentId":"a","standing":true}`)); err != nil || req.Project != "" {
		t.Errorf("%+v %v", req, err)
	}
	if _, err = parseStartRequest(membersOf(t, `{"agentId":"a","standing":true,"project":1}`)); err == nil {
		t.Error("a number is a project")
	}
}
