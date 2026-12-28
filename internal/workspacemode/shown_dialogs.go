package workspacemode

import "time"

// shownDialogs are since when a harness shows its dialogs (AgentActivity.DialogSince, qits-5596). The host
// calls for a person when one stays open, so a dialog leaves here when it may have ended. personTurns.asking
// and .dialog, which hold the platform's text, keep it until it has ended for certain.
type shownDialogs struct {
	opened map[string]time.Time // by conversation, those that a PermissionRequest told of

	// notice is when a Notification told of a dialog that opened does not have. It does not say whose the
	// dialog is. anyone: it may be of a conversation that announced no call.
	notice time.Time
	anyone bool
	// notMain: the main conversation has begun or ended a turn since, which it cannot in a dialog.
	notMain bool

	reported time.Time // what since was when the host was last told to look
}

// since is when the oldest of them opened, zero without one.
func (d *shownDialogs) since() time.Time {
	since := d.notice
	for _, at := range d.opened {
		if since.IsZero() || at.Before(since) {
			since = at
		}
	}
	return since
}

func (d *shownDialogs) named(id string) {
	if _, open := d.opened[id]; open {
		return
	}
	if d.opened == nil {
		d.opened = make(map[string]time.Time)
	}
	d.opened[id] = time.Now()
}

// notified takes in the Notification of a dialog. Beside one that is known it is taken for that one's.
func (d *shownDialogs) notified(anyone bool) {
	if d.since().IsZero() {
		d.notice, d.anyone, d.notMain = time.Now(), anyone, false
	}
}

// toolsEnded: the calls of the conversation id have ended. asked: one of them was announced.
func (d *shownDialogs) toolsEnded(id string, asked bool) {
	if (asked || d.anyone) && (id != "" || !d.notMain) {
		d.notice = time.Time{}
	}
}

// answered takes away the oldest dialog, if it opened before at: the harness shows them one by one.
func (d *shownDialogs) answered(at time.Time) {
	since := d.since()
	if since.After(at) {
		return
	}
	if d.notice.Equal(since) {
		d.notice = time.Time{}
		return
	}
	for id, opened := range d.opened {
		if opened.Equal(since) {
			delete(d.opened, id)
			return
		}
	}
}

// dialogChangedLocked has the last frame sent again when a dialog has opened or ended.
func (r *AgentRuntime) dialogChangedLocked(agent *runtimeAgent, commandID string) {
	p := &agent.person
	if p.hooked != commandID {
		return
	}
	if !p.dialogOpen() {
		p.shown.opened, p.shown.notice = nil, time.Time{}
	}
	since := p.shown.since()
	if since.Equal(p.shown.reported) {
		return
	}
	p.shown.reported = since
	if r.onDialog != nil && !r.closed {
		go r.onDialog(commandID) // it asks for r.mu again
	}
}

// Answered is commands.TerminalWatch's. No hook tells that a dialog was answered, only that its call has
// ended, which may take long. The person's next key does not wait for it.
func (r *AgentRuntime) Answered(commandID string) {
	at := time.Now()
	go func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if agent := r.agents[r.commandAgents[commandID]]; agent != nil && agent.person.hooked == commandID {
			agent.person.shown.answered(at)
			r.dialogChangedLocked(agent, commandID)
		}
	}()
}

// tellDialog adds to a frame what is known now of the dialogs of its command.
func (p *personTurns) tellDialog(commandID string, activity *AgentActivity) {
	if p.hooked != commandID || V(activity.State) == StateEnded {
		return
	}
	if since := p.shown.since(); !since.IsZero() {
		ms := since.UnixMilli()
		activity.DialogSince = &ms
	} else if V(activity.State) == StateWaiting && V(activity.HookEvent) == "Notification" {
		activity.AwaitingInput = nil // the dialog has ended since
	}
}
