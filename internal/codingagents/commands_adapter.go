package codingagents

import (
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// AgentCommands is the narrow seam AgentLaunchService needs from internal/commands.
type AgentCommands interface {
	LaunchAgent(
		name, script string,
		interactive bool,
		environment map[string]string,
		commandID string,
		agentSession *commands.AgentSessionRef,
		onExit commands.CommandExitListener,
		agent commands.AgentLaunchMetadata,
	) (commands.Command, error)

	LaunchChat(
		name, script string,
		environment map[string]string,
		commandID string,
		agentSession *commands.AgentSessionRef,
		onExit commands.CommandExitListener,
		protocolFactory commands.ChatProtocolFactory,
		agent commands.AgentLaunchMetadata,
	) (commands.Command, error)

	ChatSend(commandID, text string) bool
	ChatRename(commandID, name string) bool
	// SendKeystrokes types text and Enter. It waits while another text has the input line; anything
	// but GuardedInputWritten means that text was not submitted.
	SendKeystrokes(commandID, text string) commands.GuardedInput
	HasDraft(commandID string) bool
	SendKeystrokesUnlessDraft(commandID, text string) commands.GuardedInput
	ReportAgentSession(commandID, sessionID, transcriptPath string) error
	OwnsSession(sessionID string) bool
	AgentTypeForSession(sessionID string) (string, bool)
}

// CommandsAgentCommands adapts *commands.CommandService, *commands.CommandRegistry,
// and *commands.CommandStore to AgentCommands.
type CommandsAgentCommands struct {
	commands *commands.CommandService
	registry *commands.CommandRegistry
	store    *commands.CommandStore

	typingWait time.Duration
}

var _ AgentCommands = (*CommandsAgentCommands)(nil)

// NewCommandsAgentCommands constructs a CommandsAgentCommands adapter.
func NewCommandsAgentCommands(
	cmdService *commands.CommandService,
	registry *commands.CommandRegistry,
	store *commands.CommandStore,
) *CommandsAgentCommands {
	return &CommandsAgentCommands{
		commands: cmdService,
		registry: registry,
		store:    store,

		typingWait: TypingWait,
	}
}

func (c *CommandsAgentCommands) LaunchAgent(
	name, script string,
	interactive bool,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	return c.commands.LaunchAgent(name, script, interactive, environment, commandID, agentSession, onExit, agent)
}

func (c *CommandsAgentCommands) LaunchChat(
	name, script string,
	environment map[string]string,
	commandID string,
	agentSession *commands.AgentSessionRef,
	onExit commands.CommandExitListener,
	protocolFactory commands.ChatProtocolFactory,
	agent commands.AgentLaunchMetadata,
) (commands.Command, error) {
	return c.commands.LaunchChat(name, script, environment, commandID, agentSession, onExit, protocolFactory, agent)
}

func (c *CommandsAgentCommands) ChatSend(commandID, text string) bool {
	return c.registry.ChatSend(commandID, text)
}

func (c *CommandsAgentCommands) ChatRename(commandID, name string) bool {
	return c.registry.ChatRename(commandID, name)
}

func (c *CommandsAgentCommands) SendKeystrokes(commandID, text string) commands.GuardedInput {
	return c.typeTurn(commandID, text, false)
}

func (c *CommandsAgentCommands) HasDraft(commandID string) bool {
	return c.registry.HasDraft(commandID)
}

func (c *CommandsAgentCommands) SendKeystrokesUnlessDraft(commandID, text string) commands.GuardedInput {
	return c.typeTurn(commandID, text, true)
}

// typeTurn has the input line for itself from the first character to the Enter: a harness takes two
// texts typed at the same time as one (qits-4749).
func (c *CommandsAgentCommands) typeTurn(commandID, text string, guarded bool) commands.GuardedInput {
	if guarded {
		end, ok := c.registry.BeginTyping(commandID)
		if !ok {
			return commands.GuardedInputHeldForDraft // another turn's text is in the input line
		}
		defer end()
	} else {
		end, claimed := c.registry.WaitTyping(commandID, c.typingWait)
		if claimed != commands.GuardedInputWritten {
			return claimed
		}
		defer end()
	}
	chunks := TurnChunks(text)
	for i, chunk := range chunks {
		if i > 0 {
			time.Sleep(TerminalChunkPause)
		}
		mark := c.registry.OutputMark(commandID)
		if i == 0 && guarded {
			typed := c.registry.InputUnlessDraft(commandID, chunk)
			if typed != commands.GuardedInputWritten {
				return typed
			}
		} else if !c.registry.Input(commandID, chunk) {
			return commands.GuardedInputNotRunning
		}
		if len(chunk) > 0 && !c.consumed(commandID, mark) {
			return commands.GuardedInputNotRunning
		}
	}
	time.Sleep(SubmitPause)
	if !c.registry.Input(commandID, TurnEnter()) {
		return commands.GuardedInputNotRunning
	}
	if strings.HasPrefix(text, RenameCommand) {
		time.Sleep(SubmitPause) // the harness takes the command before the next text comes
	}
	return commands.GuardedInputWritten
}

func (c *CommandsAgentCommands) consumed(commandID string, mark int64) bool {
	if c.registry.AwaitOutput(commandID, mark, ConsumeTimeout) {
		return true
	}
	return c.registry.IsRunning(commandID)
}

func (c *CommandsAgentCommands) ReportAgentSession(commandID, sessionID, transcriptPath string) error {
	_, err := c.commands.ReportAgentSession(commandID, sessionID, transcriptPath)
	return err
}

func (c *CommandsAgentCommands) OwnsSession(sessionID string) bool {
	return c.store.OwnsSession(sessionID)
}

func (c *CommandsAgentCommands) AgentTypeForSession(sessionID string) (string, bool) {
	return c.store.AgentTypeForSession(sessionID)
}
