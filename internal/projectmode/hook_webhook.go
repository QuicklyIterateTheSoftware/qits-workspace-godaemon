package projectmode

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

const (
	// HooksPath is the path served by the coding-agent lifecycle hook webhook.
	HooksPath = httpapi.HooksPath
	// IdlePromptNotificationType is the notification_type Claude Code sends for its idle reminder.
	IdlePromptNotificationType = "idle_prompt"
	// IdlePromptMessage matches older Claude Code idle reminders lacking notification_type.
	IdlePromptMessage = "waiting for your input"
)

// HookWebhook maps coding-agent lifecycle hook payloads (Claude Code / Kimi Code)
// to AgentActivity control-plane frames, tracks the last state per command for
// reconnect replay, and notifies wired listeners (AgentLaunchService and inboxes).
//
// 1:1 port of qits-projects-daemon HookWebhook.java.
type HookWebhook struct {
	send   func(Message)
	now    func() time.Time
	logger *slog.Logger

	mu               sync.RWMutex
	lastByCommand    map[string]AgentActivity
	agentLaunch      func(commandID, state string)
	activityListener func(commandID, state string)
}

// NewHookWebhook constructs a HookWebhook forwarding AgentActivity frames to send.
func NewHookWebhook(send func(Message)) *HookWebhook {
	return NewHookWebhookWithOptions(send, time.Now, nil)
}

// NewHookWebhookWithOptions constructs a HookWebhook with injectable clock and logger.
func NewHookWebhookWithOptions(send func(Message), now func() time.Time, logger *slog.Logger) *HookWebhook {
	if send == nil {
		send = func(Message) {}
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &HookWebhook{
		send:          send,
		now:           now,
		logger:        logger,
		lastByCommand: make(map[string]AgentActivity),
	}
}

// SetAgentLaunch wires an AgentLaunchService so stored activity drives interactive renames.
func (h *HookWebhook) SetAgentLaunch(launch *codingagents.AgentLaunchService) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if launch == nil {
		h.agentLaunch = nil
		return
	}
	h.agentLaunch = launch.OnActivity
}

// SetAgentLaunchListener wires a bare (commandID, state) listener instead of AgentLaunchService.
func (h *HookWebhook) SetAgentLaunchListener(listener func(commandID, state string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agentLaunch = listener
}

// SetActivityListener wires the listener that hears every stored state (e.g. inbox flush).
func (h *HookWebhook) SetActivityListener(listener func(commandID, state string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.activityListener = listener
}

// HandleHTTP decodes hook stdin JSON from httpapi.NewHooksServer and forwards it to Handle.
// Undecodable payloads are logged at debug level and silently dropped.
func (h *HookWebhook) HandleHTTP(commandID string, body []byte) {
	trimmed := bytes.TrimSpace(body)
	var payload map[string]any
	if len(trimmed) == 0 {
		payload = map[string]any{}
	} else if err := json.Unmarshal(trimmed, &payload); err != nil || payload == nil {
		h.logger.Debug("projects-daemon dropped an undecodable hook payload", "err", err)
		return
	}
	hookEvent, _ := payload["hook_event_name"].(string)
	h.Handle(hookEvent, payload, commandID)
}

// Handle maps one hook event payload to an AgentActivity frame and notifies listeners.
// Uninteresting events and payloads without a non-blank commandID are ignored.
//
// A dialog of the main turn cannot outlive that turn, but one of a background agent can. So a Stop
// ends WAITING only when its task list rules such an agent out. Any other Stop, and a StopFailure,
// which carries no list, is dropped and listeners still hear WAITING, so queued renames/turns stay
// held. A later Stop clears it, or the idle_prompt, which Claude Code sends only when no background
// agent runs (qits-4736).
func (h *HookWebhook) Handle(hookEvent string, body map[string]any, commandID string) {
	idlePrompt := hookEvent == "Notification" && IsIdlePrompt(body)
	state := mapHookState(hookEvent)
	if idlePrompt {
		state = AgentStateIdle
	}
	if state == "" || strings.TrimSpace(commandID) == "" {
		return
	}

	h.mu.Lock()
	current, hasCurrent := h.lastByCommand[commandID]
	if (hookEvent == "Stop" || hookEvent == "StopFailure") && mayHaveBackgroundAgent(body) && hasCurrent && current.State == AgentStateWaiting {
		h.mu.Unlock()
		h.notify(commandID, current.State)
		return
	}
	activity := AgentActivity{
		CommandID:      commandID,
		SessionID:      optionalMapString(body, "session_id"),
		State:          state,
		HookEvent:      hookEvent,
		Source:         optionalMapString(body, "source"),
		TranscriptPath: optionalMapString(body, "transcript_path"),
		At:             h.now().UnixMilli(),
	}
	if state == AgentStateEnded {
		delete(h.lastByCommand, commandID)
	} else {
		h.lastByCommand[commandID] = activity
	}
	h.mu.Unlock()

	h.send(activity)
	h.notify(commandID, state)
}

// LastState returns the last stored activity state for commandID, if any.
func (h *HookWebhook) LastState(commandID string) (string, bool) {
	if commandID == "" {
		return "", false
	}
	h.mu.RLock()
	activity, ok := h.lastByCommand[commandID]
	h.mu.RUnlock()
	if !ok {
		return "", false
	}
	return activity.State, true
}

// ReportCurrent re-emits the last known AgentActivity for every still-tracked command
// so a reconnected host rebuilds its live projection.
func (h *HookWebhook) ReportCurrent() {
	h.mu.RLock()
	snapshot := make([]AgentActivity, 0, len(h.lastByCommand))
	for _, activity := range h.lastByCommand {
		snapshot = append(snapshot, activity)
	}
	h.mu.RUnlock()
	for _, activity := range snapshot {
		h.send(activity)
	}
}

func (h *HookWebhook) notify(commandID, state string) {
	h.mu.RLock()
	launch := h.agentLaunch
	activity := h.activityListener
	h.mu.RUnlock()

	if launch != nil {
		safeNotify(h.logger, "launch", commandID, func() {
			launch(commandID, state)
		})
	}
	if activity != nil {
		safeNotify(h.logger, "activity", commandID, func() {
			activity(commandID, state)
		})
	}
}

func safeNotify(logger *slog.Logger, listener, commandID string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			logger.Debug("hook listener panicked", "listener", listener, "commandId", commandID, "panic", daemonlog.Panic(r))
		}
	}()
	fn()
}

// IsIdlePrompt reports whether a Notification body is Claude Code's idle reminder rather
// than a prompt a person must answer. A non-nil notification_type other than idle_prompt
// is never an idle reminder; only when notification_type is absent/null is message checked.
func IsIdlePrompt(body map[string]any) bool {
	if body == nil {
		return false
	}
	if t, ok := body["notification_type"]; ok && t != nil {
		s, isStr := t.(string)
		return isStr && s == IdlePromptNotificationType
	}
	if msg, ok := body["message"].(string); ok {
		return strings.Contains(strings.ToLower(msg), IdlePromptMessage)
	}
	return false
}

// mayHaveBackgroundAgent reports whether a background task that can own a dialog may still run:
// anything but a shell or a monitor. An unknown type or an unreadable or missing list counts as one.
func mayHaveBackgroundAgent(body map[string]any) bool {
	tasks, ok := body["background_tasks"].([]any)
	if !ok {
		return true
	}
	for _, item := range tasks {
		task, _ := item.(map[string]any)
		if t, _ := task["type"].(string); t != "shell" && t != "monitor" {
			return true
		}
	}
	return false
}

func mapHookState(hookEvent string) string {
	switch hookEvent {
	case "SessionStart":
		return AgentStateIdle
	case "UserPromptSubmit":
		return AgentStateBusy
	case "Stop", "StopFailure":
		// StopFailure ends a turn on an API error: the session is idle again.
		return AgentStateIdle
	case "Notification":
		return AgentStateWaiting
	case "SessionEnd":
		return AgentStateEnded
	default:
		return ""
	}
}

func optionalMapString(body map[string]any, key string) *string {
	if body == nil {
		return nil
	}
	v, ok := body[key].(string)
	if !ok {
		return nil
	}
	return &v
}
