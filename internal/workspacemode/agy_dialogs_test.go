package workspacemode

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

// The dialogs of Antigravity (qits-5303). The payloads are those of its hooks documentation, agy 1.6.4.

func (s *told) agy(event, fields string) {
	s.t.Helper()
	if fields != "" {
		fields = "," + fields
	}
	s.hook(event, `"hookEventName":"`+event+`","conversationId":"main","rootConversationId":"main"`+fields)
}

func (s *told) agySub(event, fields string) {
	s.t.Helper()
	if fields != "" {
		fields = "," + fields
	}
	s.hook(event, `"hookEventName":"`+event+`","conversationId":"sub","rootConversationId":"main"`+fields)
}

func agyCall(id, tool string) string {
	return `"toolCall":{"id":"` + id + `","name":"` + tool + `","args":{}}`
}

// newAgyTold is an Antigravity work agent in the middle of a turn.
func newAgyTold(t *testing.T) *told {
	t.Helper()
	s := &told{t: t}
	s.rt, s.hooks, s.pty = ptyRuntime(t, func(*AgentRuntime, AgentActivity) {})
	started, err := s.rt.Start(AgentStartRequest{AgentID: "one", WorkID: "qits-1", EntityID: "qits-1", WrapperBranch: "ticket/qits-1",
		Surface: apigen.AgentSurfaceWorkspaceChat, Mode: apigen.AgentLaunchModeInteractive, Harness: apigen.AgentTypeAgy})
	if err != nil {
		t.Fatal(err)
	}
	s.id = started.CommandID
	s.agy("PreInvocation", `"lastUserInput":"hello"`)
	return s
}

func TestAMessageWaitsForAnAntigravityDialog(t *testing.T) {
	working, dialog := apigen.AgentTurnResultReasonWorking.String(), apigen.AgentTurnResultReasonDialog.String()
	for name, tc := range map[string]struct {
		reason string // "" once the hooks before are over
		hooks  func(s *told)
	}{
		"a question":          {dialog, func(s *told) { s.agy("PreToolUse", agyCall("1", "ask_question")) }},
		"a call that may ask": {working, func(s *told) { s.agy("PreToolUse", agyCall("1", "run_command")) }},
		"beside a call that has ended": {dialog, func(s *told) {
			s.agy("PreToolUse", agyCall("1", "ask_question"))
			s.agy("PreToolUse", agyCall("2", "read_file"))
			s.agy("PostToolUse", agyCall("2", "read_file"))
		}},
		"beside a subagent's turn": {dialog, func(s *told) {
			s.agy("PreToolUse", agyCall("1", "ask_question"))
			s.agySub("PreInvocation", ``)
			s.agySub("Stop", ``)
		}},
		"a subagent's, after the main turn": {working, func(s *told) {
			s.agySub("PreToolUse", agyCall("1", "run_command"))
			s.agy("Stop", `"fullyIdle":false`)
		}},
		"answered": {"", func(s *told) {
			s.agy("PreToolUse", agyCall("1", "ask_question"))
			s.agy("PostToolUse", agyCall("1", "ask_question"))
		}},
		"refused, without a PostToolUse": {"", func(s *told) {
			s.agy("PreToolUse", agyCall("1", "run_command"))
			s.agy("PreInvocation", ``)
		}},
		"canceled": {"", func(s *told) {
			s.agy("PreToolUse", agyCall("1", "ask_question"))
			s.agy("Stop", `"terminationReason":"USER_CANCELED","fullyIdle":true`)
		}},
		"the subagent has stopped": {"", func(s *told) {
			s.agySub("PreToolUse", agyCall("1", "run_command"))
			s.agy("Stop", `"fullyIdle":false`)
			s.agySub("Stop", ``)
		}},
		"nothing runs any more": {"", func(s *told) {
			s.agySub("PreToolUse", agyCall("1", "run_command"))
			s.agy("Stop", `"fullyIdle":true`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newAgyTold(t)
			tc.hooks(s)
			if tc.reason != "" {
				s.held("m1", tc.reason)
				s.agySub("Stop", ``)
				s.agy("Stop", `"fullyIdle":true`)
			}
			s.await("the message is delivered", func() bool {
				res, err := s.rt.Say("one", "m1", "do it")
				return err == nil && res.Delivered && !res.Restarted
			})
			// The session is also given its name at its first idle prompt (qits-5312), never in a dialog.
			said := func() []string {
				return slices.DeleteFunc(s.pty.lines(), func(l string) bool { return strings.HasPrefix(l, codingagents.RenameCommand) })
			}
			s.await("the message is entered", func() bool { return slices.Equal(said(), []string{"do it"}) })
			time.Sleep(50 * time.Millisecond)
			if got := said(); !slices.Equal(got, []string{"do it"}) {
				t.Fatalf("entered %q", got)
			}
		})
	}
}

// A subagent's hooks are no turn of the agent, and its conversation is not the agent's session.
func TestAnAntigravitySubagentsHooksLeaveTheAgentsStateAlone(t *testing.T) {
	var states []string
	hw := NewHookWebhook(HookWebhookOptions{Send: func(m Message) {
		a := m.(AgentActivity)
		states = append(states, V(a.HookEvent)+" "+V(a.SessionID))
	}})
	defer hw.Close()
	s := &told{t: t, hooks: hw, id: "cmd"}
	s.agy("PreInvocation", ``)
	s.agySub("SessionStart", ``)
	s.agySub("PreInvocation", ``)
	s.agySub("PreToolUse", agyCall("1", "run_command"))
	s.agySub("PostToolUse", agyCall("1", "run_command"))
	s.agySub("Stop", ``)
	s.agy("Stop", ``)
	if !slices.Equal(states, []string{"PreInvocation main", "Stop main"}) {
		t.Fatal(states)
	}
	if len(hw.agyCalls) != 0 {
		t.Fatalf("calls left: %v", hw.agyCalls)
	}
}
