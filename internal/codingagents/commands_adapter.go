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
	// SendKeystrokes types text and Enter, refusing with GuardedInputHeldForDraft if the person has
	// an unsent draft in the input line. It waits while another server turn has the input line;
	// anything but GuardedInputWritten means that text was not submitted.
	SendKeystrokes(commandID, text string) commands.GuardedInput
	HasDraft(commandID string) bool
	// SendKeystrokesUnlessDraft does not wait, and types nothing behind a person's text. Without a text it
	// presses the Enter alone.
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

// typeTurn has the input line for itself from the first character to the Enter, holding the person's
// keystrokes out until after Enter so they cannot join the turn: a harness takes two texts typed at
// the same time as one (qits-4749). Each piece and the Enter are written only while no dialog is
// open (qits-5186) and the person has no unsent draft (qits-5790). What an aborted turn leaves in
// the line is erased before the next text.
func (c *CommandsAgentCommands) typeTurn(commandID, text string, guarded bool) commands.GuardedInput {
	wait := c.typingWait
	if guarded {
		wait = 0
	}
	releasePerson, endTyping, claimed := c.registry.HoldTyping(commandID, wait)
	if claimed != commands.GuardedInputWritten {
		return claimed
	}
	defer endTyping()
	for left := c.registry.Left(commandID); left != ""; {
		keys, rest := EraseEnd(left)
		if erased := c.write(commandID, keys); erased != commands.GuardedInputWritten {
			return erased
		}
		left = rest
		c.registry.SetLeft(commandID, left)
		time.Sleep(TerminalChunkPause)
	}
	typed := ""
	for i, chunk := range TurnChunks(text) {
		if i > 0 {
			time.Sleep(TerminalChunkPause)
		}
		mark := c.registry.OutputMark(commandID)
		if written := c.write(commandID, chunk); written != commands.GuardedInputWritten {
			return written
		}
		typed += string(chunk)
		c.registry.SetLeft(commandID, typed)
		if len(chunk) > 0 && !c.consumed(commandID, mark) {
			return commands.GuardedInputNotRunning
		}
	}
	time.Sleep(SubmitPause)
	if entered := c.write(commandID, TurnEnter()); entered != commands.GuardedInputWritten {
		return entered
	}
	c.registry.SetLeft(commandID, "")
	releasePerson()
	if strings.HasPrefix(text, RenameCommand) || text == RemoteControlCommand {
		time.Sleep(SubmitPause) // the harness takes the command before the next text comes
	}
	return commands.GuardedInputWritten
}

// write writes data if no dialog is open and the person has no unsent text.
func (c *CommandsAgentCommands) write(commandID string, data []byte) commands.GuardedInput {
	written := commands.GuardedInputNotRunning
	if !c.registry.UnlessDialog(commandID, func() {
		written = c.registry.InputUnlessDraft(commandID, data)
	}) {
		return commands.GuardedInputHeldForDialog
	}
	return written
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
