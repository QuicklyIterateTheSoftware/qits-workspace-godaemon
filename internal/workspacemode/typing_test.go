package workspacemode

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// ptyHarness is the real way into a terminal, whose program is no harness: it writes each entered
// line to a file.
type ptyHarness struct {
	*codingagents.CommandsAgentCommands
	entered  string
	launches int
	script   string // of the last launch
	first    string // shell code that runs before the prompt
	refuses  error  // what a launch fails with
}

// LaunchChat runs a program that takes every message and answers none.
func (p *ptyHarness) LaunchChat(
	name, _ string, environment map[string]string, commandID string, session *commands.AgentSessionRef,
	onExit commands.CommandExitListener, protocol commands.ChatProtocolFactory, agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	p.launches++
	return p.CommandsAgentCommands.LaunchChat(name, "exec cat > /dev/null", environment, commandID, session, onExit, protocol, agent)
}

func (p *ptyHarness) LaunchAgent(
	name, asked string, interactive bool, environment map[string]string, commandID string,
	session *commands.AgentSessionRef, onExit commands.CommandExitListener, agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	if p.refuses != nil {
		return commands.Command{}, p.refuses
	}
	p.launches++
	p.script = asked
	cd, _, _ := strings.Cut(asked, "\n") // into the agent's directory
	script := cd + "\n" + p.first + `echo READY; while IFS= read -r l; do printf '%s\n' "$l" >> '` + p.entered + `'; done`
	return p.CommandsAgentCommands.LaunchAgent(name, script, interactive, environment, commandID, session, onExit, agent)
}

func (p *ptyHarness) lines() []string {
	raw, _ := os.ReadFile(p.entered)
	// A harness takes these keys for itself.
	text := strings.NewReplacer("\x1b[B", "", "\x1b[27u", "", "\x1b", "").Replace(string(raw))
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// workAgent is a started work agent in a PTY. send hears its frames, as the control socket does.
func workAgent(t *testing.T, send func(rt *AgentRuntime, activity AgentActivity)) (*AgentRuntime, *HookWebhook, *ptyHarness, string) {
	t.Helper()
	rt, hooks, pty := ptyRuntime(t, send)
	started, err := rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", EntityID: "qits-1", WrapperBranch: "ticket/qits-1",
		Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	rt.registry.AwaitOutput(started.CommandID, 0, 5*time.Second)
	hooks.Handle("SessionStart", mustRawMap(t, `{"source":"startup"}`), started.CommandID)
	for !rt.terminalTurns.IsStarted(started.CommandID) {
		time.Sleep(time.Millisecond)
	}
	return rt, hooks, pty, started.CommandID
}

// ptyRuntime is a runtime whose interactive agents run in a PTY. send hears their frames.
func ptyRuntime(t *testing.T, send func(rt *AgentRuntime, activity AgentActivity)) (*AgentRuntime, *HookWebhook, *ptyHarness) {
	t.Helper()
	fx := covARSetupRepo(t)
	rt, store, reg, _, _ := covARNewHarness(t, fx, nil, nil, false)
	service := commands.NewCommandService(store, reg, commands.NewCommandLifecycleService(store, nil),
		commands.NewCommandLogService(store, nil), NewDaemonWorkspaceContext("ws-1", nil, nil), nil)
	pty := &ptyHarness{CommandsAgentCommands: codingagents.NewCommandsAgentCommands(service, reg, store),
		entered: filepath.Join(fx.tmp, "entered")}
	rt.commands, rt.terminalTurns.typist = pty, pty.SendKeystrokes
	t.Cleanup(reg.TerminateAll)
	hooks := NewHookWebhook(HookWebhookOptions{
		Send:       func(m Message) { send(rt, rt.Tag(m).(AgentActivity)) },
		OnHook:     rt.ObserveHook,
		OnActivity: rt.OnActivity,
	})
	t.Cleanup(hooks.Close)
	return rt, hooks, pty
}

// A turn's end releases a pending /rename and the platform's message at the same time. Each has to
// arrive as a line of its own (qits-4749).
func TestAMessageAndARenameAtATurnsEndAreTwoLines(t *testing.T) {
	message := "Run the guide " + strings.Repeat("0123456789", 70) + " END"
	for _, after := range []time.Duration{0, 20, 100, 200, 280} {
		t.Run((after * time.Millisecond).String(), func(t *testing.T) {
			t.Parallel()
			said := make(chan error, 1)
			rt, hooks, pty, id := workAgent(t, func(rt *AgentRuntime, activity AgentActivity) {
				if V(activity.HookEvent) != "Stop" {
					return
				}
				go func() {
					time.Sleep(after * time.Millisecond)
					_, err := rt.Turn("one", message)
					said <- err
				}()
			})
			hooks.Handle("UserPromptSubmit", mustRawMap(t, `{"prompt":"x"}`), id)
			rt.agents["one"].launch.SetEntityForKey("", "qits-1", codingagents.EntityFacts{Title: "A title", Status: "IMPLEMENTING"})
			hooks.Handle("Stop", mustRawMap(t, `{"background_tasks":[],"session_crons":[]}`), id)
			if err := <-said; err != nil {
				t.Fatal(err)
			}
			// When the message was first, the rename stays pending until the agent is idle again.
			rt.OnActivity(id, StateBusy)
			rt.OnActivity(id, StateIdle)

			for range 300 {
				if len(pty.lines()) >= 2 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			lines := pty.lines()
			slices.Sort(lines)
			if len(lines) != 2 || !strings.HasPrefix(lines[0], "/rename ") || !strings.HasSuffix(lines[0], " qits-1 A title") || lines[1] != message {
				t.Fatalf("entered %q", lines)
			}
		})
	}
}

func TestATurnThatIsNotTypedIsNotDelivered(t *testing.T) {
	rt, _, pty, id := workAgent(t, func(*AgentRuntime, AgentActivity) {})
	notTyped := func(err error) {
		t.Helper()
		var refused *AgentWorktreeError
		if !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable {
			t.Fatalf("%v", err)
		}
	}
	rt.terminalTurns.typist = func(string, string) commands.GuardedInput { return commands.GuardedInputLineBusy }
	said, err := rt.Turn("one", "message")
	notTyped(err)
	if said.Delivered || pty.launches != 1 {
		t.Fatalf("%+v after %d launches", said, pty.launches)
	}

	// The agent is stopped while a turn waits: neither blocks the other, and the stop holds.
	rt.terminalTurns.typist = pty.SendKeystrokes
	end, ok := rt.registry.BeginTyping(id)
	if !ok {
		t.Fatal("the line is taken")
	}
	waiting := make(chan error, 1)
	go func() {
		_, err := rt.Turn("one", "message")
		waiting <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if stopped, err := rt.Yield("one"); err != nil || !stopped {
		t.Fatalf("%v %v", stopped, err)
	}
	select {
	case err := <-waiting:
		notTyped(err)
	case <-time.After(5 * time.Second):
		t.Fatal("the turn still waits for a terminal that ended")
	}
	end()
	if pty.launches != 1 || pty.lines()[0] != "" {
		t.Fatalf("%d launches, entered %q", pty.launches, pty.lines())
	}
}

// The gate has already said that a held turn is delivered, so it does not drop one.
func TestAHeldTurnWaitsOnForTheInputLine(t *testing.T) {
	var typed []string
	tries := 0
	gate := NewTerminalTurnGate(func(_, text string) commands.GuardedInput {
		if tries++; tries < 3 {
			return commands.GuardedInputLineBusy
		}
		typed = append(typed, text)
		return commands.GuardedInputWritten
	}, time.Hour, nil)
	gate.Type("c", "one")
	gate.Type("c", "two")
	gate.flush("c")
	if !slices.Equal(typed, []string{"one", "two"}) {
		t.Fatalf("typed %q", typed)
	}
}

func TestAHarnessIsStartedOnceItsHookWasHandled(t *testing.T) {
	gate := NewTerminalTurnGate(func(string, string) commands.GuardedInput {
		return commands.GuardedInputWritten
	}, time.Hour, nil)
	defer gate.Close()
	for i := range 200 {
		id := strconv.Itoa(i)
		if i%2 == 0 {
			gate.Type(id, "held")
		}
		if gate.Started(id); !gate.IsStarted(id) {
			t.Fatalf("command %s has not started after its SessionStart", id)
		}
	}
}

// The held turns are typed on another goroutine, and a new turn may come before that runs.
func TestATurnDoesNotOvertakeHeldOnes(t *testing.T) {
	var typed []string
	gate := NewTerminalTurnGate(func(_, text string) commands.GuardedInput {
		typed = append(typed, text)
		return commands.GuardedInputWritten
	}, time.Hour, nil)
	gate.Type("c", "one")
	gate.started["c"] = struct{}{} // as Started does, but its goroutine does not run yet
	gate.Type("c", "two")
	gate.flush("c")
	gate.Type("c", "three")
	if !slices.Equal(typed, []string{"one", "two", "three"}) {
		t.Fatalf("typed %q", typed)
	}
}
