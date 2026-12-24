package codingagents

import (
	"errors"
	"slices"
	"sync"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

// HarnessCapabilityService probes every known harness once for its models,
// effort levels, version, and credential-volume authentication state.
// Reports are cached for boot-time probing and can be refreshed explicitly.
type HarnessCapabilityService struct {
	processes     ProcessRunner
	authStatus    *AgentAuthStatus
	claudeMount   string
	workspaceRoot string

	mu     sync.RWMutex
	cached []HarnessCapabilities
}

// NewHarnessCapabilityService creates a HarnessCapabilityService.
func NewHarnessCapabilityService(
	processes ProcessRunner,
	authStatus *AgentAuthStatus,
	claudeMount, workspaceRoot string,
) *HarnessCapabilityService {
	return &HarnessCapabilityService{
		processes:     processes,
		authStatus:    authStatus,
		claudeMount:   claudeMount,
		workspaceRoot: workspaceRoot,
	}
}

// ReportAll probes every harness in AllAgentTypes() order.
func (s *HarnessCapabilityService) ReportAll() []HarnessCapabilities {
	types := AllAgentTypes()
	reports := make([]HarnessCapabilities, 0, len(types))
	for _, h := range types {
		reports = append(reports, s.Report(h))
	}
	return reports
}

// CachedReportAll returns the cached capability reports, probing and caching on first call.
func (s *HarnessCapabilityService) CachedReportAll() []HarnessCapabilities {
	s.mu.RLock()
	if len(s.cached) > 0 {
		out := slices.Clone(s.cached)
		s.mu.RUnlock()
		return out
	}
	s.mu.RUnlock()
	return s.Refresh()
}

// Refresh re-probes all harnesses, updates the cache, and returns the fresh reports.
func (s *HarnessCapabilityService) Refresh() []HarnessCapabilities {
	reports := s.ReportAll()
	s.mu.Lock()
	s.cached = slices.Clone(reports)
	s.mu.Unlock()
	return reports
}

// Report probes a single harness and folds in the fail-closed auth status.
func (s *HarnessCapabilityService) Report(harness apigen.AgentType) HarnessCapabilities {
	var caps HarnessCapabilities
	agent, err := NewCodingAgent(harness)
	if err != nil {
		caps = ShippedHarnessCapabilities(harness, harness.String()+" could not be probed: "+err.Error())
	} else {
		caps = agent.Capabilities(s.processes, s.workspaceRoot, s.probeEnvironment(harness))
	}
	signedIn, detail := s.checkAuth(harness)
	return caps.WithAuth(signedIn, detail)
}

func (s *HarnessCapabilityService) checkAuth(harness apigen.AgentType) (bool, string) {
	if s.authStatus == nil {
		return false, "Nobody has checked whether this harness is signed in."
	}
	loggedIn, err := s.authStatus.IsLoggedIn(harness)
	if err != nil {
		if errors.Is(err, commands.ErrCheckoutUnavailable) {
			return false, "Could not be checked: " + err.Error()
		}
		return false, "Could not be checked: " + err.Error()
	}
	if loggedIn {
		return true, "Signed in on the shared credential volume."
	}
	return false, "Nobody has signed in on the shared credential volume. Open the " +
		harness.String() + " sign-in terminal to complete it once for every container on this volume."
}

func (s *HarnessCapabilityService) probeEnvironment(harness apigen.AgentType) map[string]string {
	if s.claudeMount == "" {
		return nil
	}
	if UsesHomeMount(harness) {
		return map[string]string{"HOME": s.claudeMount}
	}
	if harness == apigen.AgentTypeKimi {
		return map[string]string{"KIMI_CODE_HOME": s.claudeMount + "/.kimi-code"}
	}
	return nil
}
