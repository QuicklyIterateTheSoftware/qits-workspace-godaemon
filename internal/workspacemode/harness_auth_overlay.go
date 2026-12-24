package workspacemode

import (
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

// DefaultHarnessAuthTTL is how long a re-checked auth status is cached before
// the next read probes AgentAuthStatus again (HarnessAuthOverlay.DEFAULT_TTL).
const DefaultHarnessAuthTTL = 10 * time.Second

type cachedHarnessAuth struct {
	boot    []codingagents.HarnessCapabilities
	bootPtr *codingagents.HarnessCapabilities
	answer  []codingagents.HarnessCapabilities
	at      time.Time
}

// HarnessAuthOverlay wraps a boot-time HarnessCapabilities supplier and re-reads
// each harness's live sign-in status via AgentAuthStatus at most once per TTL.
// Invalidate drops the cache (wired to command exit so a completed sign-in
// terminal shows up on the very next read).
//
// 1:1 port of Java's HarnessAuthOverlay.
type HarnessAuthOverlay struct {
	boot       func() []codingagents.HarnessCapabilities
	authStatus *codingagents.AgentAuthStatus
	ttl        time.Duration
	now        func() time.Time

	generation atomic.Int64
	mu         sync.Mutex
	cached     *cachedHarnessAuth
}

// NewHarnessAuthOverlay constructs a HarnessAuthOverlay with DefaultHarnessAuthTTL.
func NewHarnessAuthOverlay(
	boot func() []codingagents.HarnessCapabilities,
	authStatus *codingagents.AgentAuthStatus,
) *HarnessAuthOverlay {
	return NewHarnessAuthOverlayWithClock(boot, authStatus, DefaultHarnessAuthTTL, time.Now)
}

// NewHarnessAuthOverlayWithClock constructs a HarnessAuthOverlay with an explicit TTL and clock.
func NewHarnessAuthOverlayWithClock(
	boot func() []codingagents.HarnessCapabilities,
	authStatus *codingagents.AgentAuthStatus,
	ttl time.Duration,
	now func() time.Time,
) *HarnessAuthOverlay {
	if now == nil {
		now = time.Now
	}
	return &HarnessAuthOverlay{
		boot:       boot,
		authStatus: authStatus,
		ttl:        ttl,
		now:        now,
	}
}

// Get returns the boot capability reports with live auth status folded in.
func (o *HarnessAuthOverlay) Get() []codingagents.HarnessCapabilities {
	if o == nil || o.boot == nil {
		return []codingagents.HarnessCapabilities{}
	}
	reported := o.boot()
	if len(reported) == 0 {
		return []codingagents.HarnessCapabilities{}
	}
	now := o.now()
	var bootPtr *codingagents.HarnessCapabilities
	bootPtr = &reported[0]

	o.mu.Lock()
	last := o.cached
	if last != nil && last.bootPtr == bootPtr && len(last.boot) == len(reported) && now.Sub(last.at) < o.ttl {
		out := make([]codingagents.HarnessCapabilities, len(last.answer))
		copy(out, last.answer)
		o.mu.Unlock()
		return out
	}
	o.mu.Unlock()

	gen := o.generation.Load()
	fresh := make([]codingagents.HarnessCapabilities, len(reported))
	for i, entry := range reported {
		fresh[i] = o.recheck(entry)
	}

	o.mu.Lock()
	if o.generation.Load() == gen {
		bootCopy := make([]codingagents.HarnessCapabilities, len(reported))
		copy(bootCopy, reported)
		ansCopy := make([]codingagents.HarnessCapabilities, len(fresh))
		copy(ansCopy, fresh)
		o.cached = &cachedHarnessAuth{
			boot:    bootCopy,
			bootPtr: bootPtr,
			answer:  ansCopy,
			at:      now,
		}
	}
	o.mu.Unlock()
	return fresh
}

// Invalidate drops the cached answer so the next read probes the credential volume again.
func (o *HarnessAuthOverlay) Invalidate() {
	if o == nil {
		return
	}
	o.generation.Add(1)
	o.mu.Lock()
	o.cached = nil
	o.mu.Unlock()
}

func (o *HarnessAuthOverlay) recheck(entry codingagents.HarnessCapabilities) codingagents.HarnessCapabilities {
	harness := entry.Harness
	if harness.IsZero() {
		return entry
	}
	if o.authStatus == nil {
		return entry.WithAuth(false, "Nobody has checked whether this harness is signed in.")
	}
	loggedIn, err := o.authStatus.IsLoggedIn(harness)
	if err != nil {
		return entry.WithAuth(false, "Could not be checked: "+err.Error())
	}
	if loggedIn {
		return entry.WithAuth(true, "Signed in on the shared credential volume.")
	}
	return entry.WithAuth(
		false,
		"Nobody has signed in on the shared credential volume. Open the "+
			harness.String()+
			" sign-in terminal to complete it once for every container on this volume.",
	)
}
