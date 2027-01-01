package commands

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/termscreen"
)

const (
	initialColumns = 80
	initialRows    = 24
)

// CommandSpec describes a terminal or chat process launch for CommandRegistry.
type CommandSpec struct {
	ID           string
	Script       string
	Env          map[string]string
	ExitListener CommandExitListener
	LogWriter    CommandLogWriter
	LogReader    CommandLogReader
	InitialSinks []CommandOutputSink
	OnActivity   func()
	OnChunk      func([]byte)
	Cols         int
	Rows         int
}

// CommandRegistry owns every live CommandSession (PTY) and ChatSession (pipes),
// keyed by command id. Processes survive client disconnects and can be re-attached.
//
// 1:1 port of Java's CommandRegistry.
type CommandRegistry struct {
	workspaceRoot string
	grace         time.Duration

	mu       sync.RWMutex
	sessions map[string]*CommandSession
	chats    map[string]*ChatSession
	watch    TerminalWatch
}

// TerminalWatch knows from the harness's hooks what dialogs a terminal has (qits-5186).
type TerminalWatch interface {
	// UnlessDialog runs write and answers true, unless a dialog is open or may open meanwhile.
	UnlessDialog(commandID string, write func()) bool
	// Interrupted hears that an Esc or a Ctrl-C went to the terminal: no hook tells what it closed.
	Interrupted(commandID string)
	// Answered hears that the person pressed a key that answers a dialog: an Enter, or an option's digit.
	Answered(commandID string)
	// PromptBlock is why no message is typed into the terminal's prompt, if that is something the person
	// pressed or typed there: DRAFT or MENU, else "".
	PromptBlock(commandID string) string
	// DialogOpen reports whether an Enter could answer an open dialog of the terminal.
	DialogOpen(commandID string) bool
	// Starting reports whether the terminal's harness has not started yet (no hook or idle prompt seen).
	Starting(commandID string) bool
	// FreePrompt takes the person's word that the prompt is empty and no menu is open.
	FreePrompt(commandID string)
	// NotificationsBlocked reports whether the person blocked the platform's messages. ok is false for a
	// terminal where they cannot.
	NotificationsBlocked(commandID string) (blocked, ok bool)
	// BlockNotifications holds every platform message for the terminal's agent, until it is called with false.
	BlockNotifications(commandID string, block bool)
	// BeforePersonInput runs under personLock before a person's non-report keystrokes reach the
	// terminal, so leftover daemon housekeeping text can be erased first (qits-5667).
	BeforePersonInput(commandID string)
}

// NewCommandRegistry creates a CommandRegistry running commands in workspaceRoot
// with grace before escalating SIGTERM to SIGKILL.
func NewCommandRegistry(workspaceRoot string, grace time.Duration) *CommandRegistry {
	if grace <= 0 {
		grace = 2 * time.Second
	}
	return &CommandRegistry{
		workspaceRoot: workspaceRoot,
		grace:         grace,
		sessions:      make(map[string]*CommandSession),
		chats:         make(map[string]*ChatSession),
	}
}

// SetWatch sets who knows of the terminals' dialogs.
func (r *CommandRegistry) SetWatch(watch TerminalWatch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watch = watch
}

func (r *CommandRegistry) terminalWatch() TerminalWatch {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.watch
}

// PromptBlock is TerminalWatch's.
func (r *CommandRegistry) PromptBlock(commandID string) string {
	if watch := r.terminalWatch(); watch != nil {
		return watch.PromptBlock(commandID)
	}
	return ""
}

// DialogOpen is TerminalWatch's.
func (r *CommandRegistry) DialogOpen(commandID string) bool {
	watch := r.terminalWatch()
	return watch != nil && watch.DialogOpen(commandID)
}

// Starting is TerminalWatch's.
func (r *CommandRegistry) Starting(commandID string) bool {
	watch := r.terminalWatch()
	return watch != nil && watch.Starting(commandID)
}

// FreePrompt is TerminalWatch's.
func (r *CommandRegistry) FreePrompt(commandID string) {
	if watch := r.terminalWatch(); watch != nil {
		watch.FreePrompt(commandID)
	}
}

// NotificationsBlocked is TerminalWatch's.
func (r *CommandRegistry) NotificationsBlocked(commandID string) (blocked, ok bool) {
	if watch := r.terminalWatch(); watch != nil {
		return watch.NotificationsBlocked(commandID)
	}
	return false, false
}

// BlockNotifications is TerminalWatch's.
func (r *CommandRegistry) BlockNotifications(commandID string, block bool) {
	if watch := r.terminalWatch(); watch != nil {
		watch.BlockNotifications(commandID, block)
	}
}

// UnlessDialog is TerminalWatch's. Without a watch it always writes.
func (r *CommandRegistry) UnlessDialog(commandID string, write func()) bool {
	if watch := r.terminalWatch(); watch != nil {
		return watch.UnlessDialog(commandID, write)
	}
	write()
	return true
}

// RequireCheckout verifies that workspaceRoot exists and is a directory.
func (r *CommandRegistry) RequireCheckout() error {
	info, err := os.Stat(r.workspaceRoot)
	if err != nil || !info.IsDir() {
		return NewCheckoutUnavailableError(
			fmt.Sprintf("No checkout at %s — the self-provision did not complete.", r.workspaceRoot),
		)
	}
	return nil
}

// Spawn starts a PTY-backed command matching Java's CommandRegistry.spawn.
func (r *CommandRegistry) Spawn(
	commandID, script string,
	env map[string]string,
	exitListener CommandExitListener,
	logWriter CommandLogWriter,
	initialSinks ...CommandOutputSink,
) error {
	_, err := r.Start(CommandSpec{
		ID:           commandID,
		Script:       script,
		Env:          env,
		ExitListener: exitListener,
		LogWriter:    logWriter,
		InitialSinks: initialSinks,
	})
	return err
}

// Start spawns a PTY-backed CommandSession from spec and returns it.
func (r *CommandRegistry) Start(spec CommandSpec) (*CommandSession, error) {
	if err := r.RequireCheckout(); err != nil {
		return nil, err
	}
	cols, rows := spec.Cols, spec.Rows
	if cols <= 0 {
		cols = initialColumns
	}
	if rows <= 0 {
		rows = initialRows
	}

	pty, err := OpenLinuxPty(cols, rows)
	if err != nil {
		return nil, fmt.Errorf("failed to allocate a terminal for command %s: %w", spec.ID, err)
	}
	slave, err := pty.OpenSlave()
	if err != nil {
		_ = pty.Close()
		return nil, fmt.Errorf("failed to open slave terminal for command %s: %w", spec.ID, err)
	}

	cmd := r.buildShellCmd(spec.Script, spec.Env, true)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = ptySysProcAttr()

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = pty.Close()
		return nil, fmt.Errorf("failed to start command %s: %w", spec.ID, err)
	}
	// Close parent's copy of the slave so the master sees EIO/EOF when the child exits.
	_ = slave.Close()

	session := newCommandSession(
		spec.ID,
		cmd,
		pty,
		r.grace,
		spec.ExitListener,
		func() {
			r.mu.Lock()
			delete(r.sessions, spec.ID)
			r.mu.Unlock()
		},
		spec.LogWriter,
		spec.OnActivity,
		spec.OnChunk,
	)
	session.cols, session.rows = cols, rows
	for _, sink := range spec.InitialSinks {
		session.addInitialSink(sink)
	}

	r.mu.Lock()
	r.sessions[spec.ID] = session
	r.mu.Unlock()

	session.startReader()
	return session, nil
}

// SpawnChat starts a pipe-backed chat command matching Java's CommandRegistry.spawnChat.
// A nil factory selects StreamJsonChatProtocol.
func (r *CommandRegistry) SpawnChat(
	commandID, script string,
	env map[string]string,
	factory ChatProtocolFactory,
	exitListener CommandExitListener,
	logWriter CommandLogWriter,
	logReader CommandLogReader,
	initialSinks ...CommandOutputSink,
) error {
	_, err := r.StartChat(CommandSpec{
		ID:           commandID,
		Script:       script,
		Env:          env,
		ExitListener: exitListener,
		LogWriter:    logWriter,
		LogReader:    logReader,
		InitialSinks: initialSinks,
	}, factory)
	return err
}

// StartChat spawns a pipe-backed ChatSession from spec and returns it.
// A nil factory selects StreamJsonChatProtocol (with Remote Control off).
func (r *CommandRegistry) StartChat(spec CommandSpec, factory ChatProtocolFactory) (*ChatSession, error) {
	if err := r.RequireCheckout(); err != nil {
		return nil, err
	}

	cmd := r.buildShellCmd(spec.Script, spec.Env, false)
	// Keep stderr off the JSON stdout stream so it cannot corrupt parsing.
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = pipeSysProcAttr()

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create chat stdin pipe for %s: %w", spec.ID, err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("failed to create chat stdout pipe for %s: %w", spec.ID, err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, fmt.Errorf("failed to start chat %s: %w", spec.ID, err)
	}

	pipes := ProcessPipes{
		StdinPipe:  stdinPipe,
		StdoutPipe: stdoutPipe,
	}
	var proto ChatProtocol
	if factory != nil {
		proto = factory(pipes, spec.ID)
	} else {
		proto = NewStreamJsonChatProtocol(pipes, spec.ID, "")
	}

	session := newChatSession(
		spec.ID,
		cmd,
		r.grace,
		proto,
		spec.ExitListener,
		func() {
			r.mu.Lock()
			delete(r.chats, spec.ID)
			r.mu.Unlock()
		},
		spec.LogWriter,
		spec.LogReader,
		spec.OnActivity,
		spec.OnChunk,
	)
	for _, sink := range spec.InitialSinks {
		session.addInitialSink(sink)
	}

	r.mu.Lock()
	r.chats[spec.ID] = session
	r.mu.Unlock()

	session.startReader()
	return session, nil
}

func (r *CommandRegistry) buildShellCmd(
	script string,
	env map[string]string,
	controllingTerminal bool,
) *exec.Cmd {
	cmd := exec.Command("bash", "-lc", script)
	cmd.Dir = r.workspaceRoot

	merged := make([]string, 0, len(os.Environ())+len(env)+1)
	hasTerm := false
	for _, kv := range os.Environ() {
		if len(kv) >= 5 && kv[:5] == "TERM=" {
			hasTerm = true
		}
		merged = append(merged, kv)
	}
	for k, v := range env {
		if k == "TERM" {
			hasTerm = true
		}
		merged = append(merged, k+"="+v)
	}
	if controllingTerminal && !hasTerm {
		merged = append(merged, "TERM=xterm-256color")
	}
	cmd.Env = merged
	return cmd
}

// Session returns the running terminal session for commandID, or nil.
func (r *CommandRegistry) Session(commandID string) *CommandSession {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sessions[commandID]
}

// Chat returns the running chat session for commandID, or nil.
func (r *CommandRegistry) Chat(commandID string) *ChatSession {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.chats[commandID]
}

// Attach attaches a live sink to a running terminal or chat command.
func (r *CommandRegistry) Attach(commandID string, sink CommandOutputSink) bool {
	if s := r.Session(commandID); s != nil {
		s.Attach(sink)
		return true
	}
	if c := r.Chat(commandID); c != nil {
		c.Attach(sink)
		return true
	}
	return false
}

// Detach removes sink from a running terminal or chat command.
func (r *CommandRegistry) Detach(commandID string, sink CommandOutputSink) {
	if s := r.Session(commandID); s != nil {
		s.Detach(sink)
	}
	if c := r.Chat(commandID); c != nil {
		c.Detach(sink)
	}
}

// Input writes server-originated bytes to a running terminal session.
func (r *CommandRegistry) Input(commandID string, data []byte) bool {
	s := r.Session(commandID)
	if s == nil {
		return false
	}
	s.Input(data)
	return true
}

// SendInput writes server-originated bytes to a running terminal session.
func (r *CommandRegistry) SendInput(commandID string, data []byte) bool {
	return r.Input(commandID, data)
}

// PersonInput writes keystrokes typed by a human in an attached browser terminal
// and updates the session's draft state.
func (r *CommandRegistry) PersonInput(commandID string, data []byte) bool {
	s := r.Session(commandID)
	if s == nil {
		return false
	}
	watch := r.terminalWatch()
	var beforeInput func()
	if watch != nil && StripTerminalReports(string(data)) != "" {
		beforeInput = func() { watch.BeforePersonInput(commandID) }
	}
	before := s.draft.Interrupts()
	_ = s.personInput(data, beforeInput)
	if watch != nil && s.draft.Interrupts() != before {
		watch.Interrupted(commandID)
	} else if watch != nil && answers(string(data)) {
		watch.Answered(commandID)
	}
	return true
}

// answers reports whether a person's input is an Enter or a digit. xterm.js sends a frame for each key.
func answers(input string) bool {
	key := StripTerminalReports(input)
	return key == "\r" || key == "\n" || strings.HasPrefix(key, "\x1b[13u") || (len(key) == 1 && key[0] >= '1' && key[0] <= '9')
}

// Interrupt sends an Esc to a running terminal.
func (r *CommandRegistry) Interrupt(commandID string) bool {
	s := r.Session(commandID)
	if s == nil {
		return false
	}
	s.Interrupt()
	if watch := r.terminalWatch(); watch != nil {
		watch.Interrupted(commandID)
	}
	return true
}

// BeginTyping claims a running terminal's input line for one server turn. ok is false, and nothing is
// claimed, while another turn has it.
func (r *CommandRegistry) BeginTyping(commandID string) (end func(), ok bool) {
	s := r.Session(commandID)
	if s == nil {
		return func() {}, true
	}
	if !s.tryTyping() {
		return nil, false
	}
	return s.endTyping, true
}

// WaitTyping is BeginTyping that waits while another turn has the line, at most timeout. Only with
// GuardedInputWritten the line is claimed, and end has to be called. GuardedInputLineBusy: the time
// is over. GuardedInputNotRunning: there is no terminal, or it ended.
func (r *CommandRegistry) WaitTyping(commandID string, timeout time.Duration) (end func(), claimed GuardedInput) {
	s := r.Session(commandID)
	if s == nil {
		return nil, GuardedInputNotRunning
	}
	if claimed = s.waitTyping(timeout); claimed != GuardedInputWritten {
		return nil, claimed
	}
	return s.endTyping, claimed
}

// HoldTyping claims a running terminal's input line and holds the person's keystrokes out until
// releasePerson is called. With wait <= 0 it does not wait while another turn has the line and
// returns GuardedInputHeldForDraft; with wait > 0 it waits up to wait and returns
// GuardedInputLineBusy if the time is over. Only with GuardedInputWritten are the locks held,
// and endTyping has to be called (it releases personLock first if releasePerson was not called,
// then ends the typing claim). Lock order: typing -> personLock -> p.line -> r.mu -> stdinLock.
func (r *CommandRegistry) HoldTyping(commandID string, wait time.Duration) (releasePerson, endTyping func(), claimed GuardedInput) {
	s := r.Session(commandID)
	if s == nil {
		return nil, nil, GuardedInputNotRunning
	}
	if wait <= 0 {
		if !s.tryTyping() {
			return nil, nil, GuardedInputHeldForDraft
		}
	} else if claimed = s.waitTyping(wait); claimed != GuardedInputWritten {
		return nil, nil, claimed
	}
	s.personLock.Lock()
	select {
	case <-s.ended:
		s.personLock.Unlock()
		s.endTyping()
		return nil, nil, GuardedInputNotRunning
	default:
	}
	var releaseOnce sync.Once
	releasePerson = func() { releaseOnce.Do(s.personLock.Unlock) }
	var endOnce sync.Once
	endTyping = func() {
		releasePerson()
		endOnce.Do(s.endTyping)
	}
	return releasePerson, endTyping, GuardedInputWritten
}

// HoldInputLine is BeginTyping, and the person's keystrokes wait until end is called. In a chat it is the
// person's messages that wait.
func (r *CommandRegistry) HoldInputLine(commandID string) (end func(), ok bool) {
	if c := r.Chat(commandID); c != nil {
		if !c.personLock.TryLock() {
			return nil, false
		}
		return c.personLock.Unlock, true
	}
	s := r.Session(commandID)
	if s == nil || !s.tryTyping() {
		return nil, false
	}
	s.personLock.Lock()
	return func() {
		s.personLock.Unlock()
		s.endTyping()
	}, true
}

// PersonKeys counts the person's inputs to a running terminal. Terminal reports are not counted.
func (r *CommandRegistry) PersonKeys(commandID string) uint64 {
	s := r.Session(commandID)
	if s == nil {
		return 0
	}
	return s.draft.Keys()
}

// OtherKeys counts the person's keys to a running terminal that do more than edit its input line.
func (r *CommandRegistry) OtherKeys(commandID string) uint64 {
	s := r.Session(commandID)
	if s == nil {
		return 0
	}
	return s.draft.OtherKeys()
}

// Interrupts counts each Esc and Ctrl-C that a running terminal got.
func (r *CommandRegistry) Interrupts(commandID string) uint64 {
	s := r.Session(commandID)
	if s == nil {
		return 0
	}
	return s.draft.Interrupts()
}

// InterruptedAt is DraftTracker.InterruptedAt of a running terminal.
func (r *CommandRegistry) InterruptedAt(commandID string) time.Time {
	s := r.Session(commandID)
	if s == nil {
		return time.Time{}
	}
	return s.draft.InterruptedAt()
}

// TerminalTitle returns the last OSC 0/2 title seen from a running terminal and its sequence.
func (r *CommandRegistry) TerminalTitle(commandID string) (string, uint64) {
	s := r.Session(commandID)
	if s == nil {
		return "", 0
	}
	return s.TerminalTitle()
}

// InterruptTitleSeq returns the title sequence recorded right before the most recent Esc/Ctrl-C write.
func (r *CommandRegistry) InterruptTitleSeq(commandID string) uint64 {
	s := r.Session(commandID)
	if s == nil {
		return 0
	}
	return s.InterruptTitleSeq()
}

// LastKeys is DraftTracker.LastKeys of a running terminal.
func (r *CommandRegistry) LastKeys(commandID string) (text, closer uint64) {
	s := r.Session(commandID)
	if s == nil {
		return 0, 0
	}
	return s.draft.LastKeys()
}

// OnlyInterrupted is DraftTracker.OnlyInterrupted of a running terminal.
func (r *CommandRegistry) OnlyInterrupted(commandID string) bool {
	s := r.Session(commandID)
	return s != nil && s.draft.OnlyInterrupted()
}

// Left is DraftTracker.Left of a running terminal.
func (r *CommandRegistry) Left(commandID string) string {
	s := r.Session(commandID)
	if s == nil {
		return ""
	}
	return s.draft.Left()
}

// SetLeft sets what Left tells. The caller has the input line.
func (r *CommandRegistry) SetLeft(commandID, text string) {
	if s := r.Session(commandID); s != nil {
		s.draft.SetLeft(text)
	}
}

// HasDraft reports whether a running terminal session has an unsent browser draft.
func (r *CommandRegistry) HasDraft(commandID string) bool {
	s := r.Session(commandID)
	return s != nil && s.HasDraft()
}

// MarkDraft explicitly sets the draft flag for a running terminal session.
func (r *CommandRegistry) MarkDraft(commandID string, hasDraft bool) bool {
	s := r.Session(commandID)
	if s == nil {
		return false
	}
	s.MarkDraft(hasDraft)
	return true
}

// ClearDraft is DraftTracker.ClearDraft of a running terminal.
func (r *CommandRegistry) ClearDraft(commandID string, keys uint64) {
	if s := r.Session(commandID); s != nil {
		s.draft.ClearDraft(keys)
	}
}

// InputUnlessDraft writes server bytes to a running terminal only if there is
// no unsent human draft.
func (r *CommandRegistry) InputUnlessDraft(commandID string, data []byte) GuardedInput {
	s := r.Session(commandID)
	if s == nil {
		return GuardedInputNotRunning
	}
	if s.InputUnlessDraft(data) {
		return GuardedInputWritten
	}
	return GuardedInputHeldForDraft
}

// OutputMark returns the running terminal's current output read counter, or -1.
func (r *CommandRegistry) OutputMark(commandID string) int64 {
	s := r.Session(commandID)
	if s == nil {
		return -1
	}
	return s.OutputMark()
}

// AwaitOutput waits until a running terminal produces output after mark.
func (r *CommandRegistry) AwaitOutput(commandID string, mark int64, timeout time.Duration) bool {
	s := r.Session(commandID)
	return s != nil && s.AwaitOutputAfter(mark, timeout)
}

// DrawScreen is CommandSession.DrawScreen of a running terminal; false without one.
func (r *CommandRegistry) DrawScreen(commandID string) (end func(), ok bool) {
	s := r.Session(commandID)
	if s == nil {
		return nil, false
	}
	return s.DrawScreen(), true
}

// LookAtScreen is CommandSession.LookAtScreen of a running terminal.
func (r *CommandRegistry) LookAtScreen(commandID string, look func(*termscreen.Screen)) bool {
	s := r.Session(commandID)
	return s != nil && s.LookAtScreen(look)
}

// Resize resizes a running terminal session.
func (r *CommandRegistry) Resize(commandID string, cols, rows int) bool {
	s := r.Session(commandID)
	if s == nil {
		return false
	}
	s.Resize(cols, rows)
	return true
}

// Signal sends a named signal (e.g. "TERM") to a running terminal session's group.
func (r *CommandRegistry) Signal(commandID, signalName string) bool {
	s := r.Session(commandID)
	return s != nil && s.Signal(signalName)
}

// ChatSend delivers a user turn to a running chat command.
func (r *CommandRegistry) ChatSend(commandID, text string) bool {
	c := r.Chat(commandID)
	if c == nil {
		return false
	}
	c.SendUser(text)
	return true
}

// PersonChatSend is ChatSend for a message that a person sends.
func (r *CommandRegistry) PersonChatSend(commandID, text string) bool {
	c := r.Chat(commandID)
	if c == nil {
		return false
	}
	c.PersonSend(text)
	return true
}

// ChatSentAt is when a running chat got its last message; zero for a terminal.
func (r *CommandRegistry) ChatSentAt(commandID string) time.Time {
	c := r.Chat(commandID)
	if c == nil || c.sentAt.Load() == 0 {
		return time.Time{}
	}
	return time.Unix(0, c.sentAt.Load())
}

// ChatRename renames a running chat command in its remote session list.
func (r *CommandRegistry) ChatRename(commandID, name string) bool {
	c := r.Chat(commandID)
	return c != nil && c.Rename(name)
}

// ChatInterrupt interrupts the active turn of a running chat if its protocol supports it.
func (r *CommandRegistry) ChatInterrupt(commandID string) bool {
	c := r.Chat(commandID)
	return c != nil && c.Interrupt()
}

// Terminate stops a running terminal or chat command.
func (r *CommandRegistry) Terminate(commandID string) bool {
	if s := r.Session(commandID); s != nil {
		s.Terminate(r.grace)
		return true
	}
	if c := r.Chat(commandID); c != nil {
		c.Terminate(r.grace)
		return true
	}
	return false
}

// TerminateAll stops every running terminal and chat command sharing one grace
// period: SIGTERM all first, then wait against one shared deadline, then escalate.
func (r *CommandRegistry) TerminateAll() {
	r.Shutdown(r.grace)
}

// Shutdown stops every running terminal and chat command sharing grace.
// Idempotent and safe on an empty registry.
func (r *CommandRegistry) Shutdown(grace time.Duration) {
	if grace <= 0 {
		grace = r.grace
	}
	r.mu.RLock()
	terminals := make([]*CommandSession, 0, len(r.sessions))
	for _, s := range r.sessions {
		terminals = append(terminals, s)
	}
	chats := make([]*ChatSession, 0, len(r.chats))
	for _, c := range r.chats {
		chats = append(chats, c)
	}
	r.mu.RUnlock()

	if len(terminals) == 0 && len(chats) == 0 {
		return
	}

	// Phase 1: SIGTERM every group before waiting on any.
	for _, s := range terminals {
		s.BeginTerminate()
	}
	for _, c := range chats {
		c.BeginTerminate()
	}

	// Phase 2: share one deadline across all sessions and escalate concurrently.
	deadline := time.Now().Add(grace)
	var wg sync.WaitGroup
	for _, s := range terminals {
		wg.Add(1)
		go func(sess *CommandSession) {
			defer wg.Done()
			sess.FinishTerminate(deadline)
		}(s)
	}
	for _, c := range chats {
		wg.Add(1)
		go func(chat *ChatSession) {
			defer wg.Done()
			chat.FinishTerminate(deadline)
		}(c)
	}
	wg.Wait()
}

// IsRunning reports whether commandID is alive in the registry.
func (r *CommandRegistry) IsRunning(commandID string) bool {
	if s := r.Session(commandID); s != nil {
		return s.IsAlive()
	}
	if c := r.Chat(commandID); c != nil {
		return c.IsAlive()
	}
	return false
}
