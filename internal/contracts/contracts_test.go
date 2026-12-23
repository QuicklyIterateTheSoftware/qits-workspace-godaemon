package contracts_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/workspacemode"
)

// TestConsumerPacts verifies all consumer pacts published against this daemon
// (contracts.provider) and its former-providers (qits-workspace-daemon and
// qits-projects-daemon). Each provider writes its own verification report under
// .qits-reports/pact-verification/go-<name>.json.
func TestConsumerPacts(t *testing.T) {
	providers := pactProviders(t)
	dirs, total := map[string]string{}, 0
	for _, name := range providers {
		dir := os.Getenv(contracts.DeployedPactsDirEnv)
		if dir == "" {
			dir = contracts.FetchDeployedPacts(t, name)
		}
		files, err := contracts.FindPacts(name, nil, dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Logf("no deployed consumer has a pact for %s", name)
			continue
		}
		dirs[name], total = dir, total+len(files)
	}
	if total == 0 {
		t.Fatalf("no deployed consumer has a pact for any of %v, so nothing is verified", providers)
	}

	f := newDualFront(t)
	handlers := models.StateHandlers{}
	for state := range allStateNames() {
		stateName := state
		handlers[stateName] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				f.reset()
				return nil, nil
			}
			params, _, err := f.setUp(t, stateName)
			if err != nil {
				return nil, err
			}
			return models.ProviderStateResponse(anyParams(params)), nil
		}
	}

	for _, name := range providers {
		dir, ok := dirs[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			contracts.Verify(t, contracts.Options{
				Provider:         name,
				DeployedPactsDir: dir,
				Required:         true,
				Request: provider.VerifyRequest{
					ProviderBaseURL: f.url,
					StateHandlers:   handlers,
					RequestFilter: func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							// Mirror Java ConsumerPactVerificationTest: inject bearer if consumer did not send one.
							if r.Header.Get("Authorization") == "" {
								if strings.HasPrefix(r.URL.Path, "/projects/container/") {
									r.Header.Set("Authorization", "Bearer "+pjAPIToken)
								} else {
									r.Header.Set("Authorization", "Bearer "+wsToken)
								}
							}
							next.ServeHTTP(w, r)
						})
					},
				},
			})
		})
	}
}

// TestOpenAPI checks docs/openapi.yml against every route served on both the
// workspace-mode and project-mode APIs.
func TestOpenAPI(t *testing.T) {
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		File: "docs/openapi.yml",
		Register: func(m contracts.Mux) {
			registerWorkspaceRoutes(m)
			registerProjectRoutes(m)
		},
	})
}

func registerWorkspaceRoutes(m contracts.Mux) {
	noop := func(http.ResponseWriter, *http.Request) {}
	const p = "/workspaces/container/{workspaceId}"
	for _, route := range []string{
		"GET " + p + "/commands",
		"GET " + p + "/commands/{commandId}",
		"GET " + p + "/commands/{commandId}/log",
		"POST " + p + "/commands/{commandId}/terminate",
		"POST " + p + "/agents/sign-in",
		"GET " + p + "/agents/available",
		"GET " + p + "/agent-sessions",
		"GET " + p + "/agent-plugins",
		"POST " + p + "/agent-plugins/{pluginId}/install",
		"POST " + p + "/prompt-refinements",
		"GET " + p + "/agent-worktrees",
		"POST " + p + "/agent-worktrees",
		"GET " + p + "/agent-worktrees/{agentId}",
		"DELETE " + p + "/agent-worktrees/{agentId}",
		"POST " + p + "/agent-worktrees/{agentId}/yield",
		"POST " + p + "/agent-worktrees/{agentId}/interrupt",
		"POST " + p + "/agent-worktrees/{agentId}/turn",
		"POST " + p + "/agent-worktrees/{agentId}/entity",
		"POST " + p + "/agent-worktrees/{agentId}/blocked",
		"POST " + p + "/agent-worktrees/{agentId}/session-name",
		"GET " + p + "/agent-worktrees/{agentId}/cleanup-check",
		"POST " + p + "/agent-worktrees/{agentId}/session-files",
		"POST " + p + "/agent-worktrees/{agentId}/images",
		"GET " + p + "/agent-worktrees/{agentId}/files",
		"GET " + p + "/agent-worktrees/{agentId}/files/content",
		"GET " + p + "/agent-worktrees/{agentId}/detection",
		"GET " + p + "/agent-worktrees/{agentId}/component-map",
	} {
		m.HandleFunc(route, noop)
	}
}

func registerProjectRoutes(m contracts.Mux) {
	noop := func(http.ResponseWriter, *http.Request) {}
	const p = "/projects/container/{projectId}"
	for _, route := range []string{
		"GET " + p + "/commands",
		"POST " + p + "/commands",
		"GET " + p + "/commands/actions",
		"GET " + p + "/commands/{commandId}",
		"GET " + p + "/commands/{commandId}/log",
		"POST " + p + "/commands/{commandId}/terminate",
		"GET " + p + "/agents/available",
		"POST " + p + "/agents",
		"POST " + p + "/agents/sign-in",
		"GET " + p + "/agent-sessions",
		"POST " + p + "/front-desk/prompt",
		"GET " + p + "/front-desk/last-answer",
		"POST " + p + "/front-desk/turn",
		"POST " + p + "/front-desk/submit",
		"GET " + p + "/named-agents",
		"POST " + p + "/named-agents/{name}/prompt",
		"GET " + p + "/named-agents/{name}/last-answer",
	} {
		m.HandleFunc(route, noop)
	}
}

func pactProviders(t *testing.T) []string {
	t.Helper()
	root := contracts.RepositoryRoot(".")
	d, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	if !d.ProviderDeclared {
		t.Fatalf("%s declares no contracts.provider", contracts.ReleaseConfig)
	}
	raw, err := os.ReadFile(filepath.Join(root, contracts.ReleaseConfig))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Contracts struct {
			FormerProviders []string `yaml:"former-providers"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return append([]string{d.Provider}, doc.Contracts.FormerProviders...)
}

func allStateNames() map[string]bool {
	out := make(map[string]bool, len(workspaceStateNames)+len(projectStateNames))
	for k := range workspaceStateNames {
		out[k] = true
	}
	for k := range projectStateNames {
		out[k] = true
	}
	return out
}

func anyParams(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// dualFront routes /workspaces/container/{id}/... to the current workspace-mode
// handler and /projects/container/{id}/... to the current project-mode handler.
type dualFront struct {
	url     string
	handler http.Handler
	mu      sync.Mutex
	wsAPI   *workspacemode.WorkspaceAPI
	pjAPI   http.Handler
	cleanup func()
}

func newDualFront(t *testing.T) *dualFront {
	t.Helper()
	f := &dualFront{}
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ws, pj := f.wsAPI, f.pjAPI
		f.mu.Unlock()

		path := r.URL.Path
		if rest, ok := stripContainerPrefix(path, "/workspaces/container/"); ok {
			if ws == nil {
				http.Error(w, "no workspace provider state is set up", http.StatusInternalServerError)
				return
			}
			r2 := r.Clone(r.Context())
			u := *r.URL
			u.Path = rest
			r2.URL = &u
			ws.ServeHTTP(w, r2)
			return
		}
		if rest, ok := stripContainerPrefix(path, "/projects/container/"); ok {
			if pj == nil {
				http.Error(w, "no project provider state is set up", http.StatusInternalServerError)
				return
			}
			r2 := r.Clone(r.Context())
			u := *r.URL
			u.Path = rest
			r2.URL = &u
			pj.ServeHTTP(w, r2)
			return
		}
		http.Error(w, "unexpected path prefix: "+path, http.StatusNotFound)
	})
	srv := httptest.NewServer(f.handler)
	t.Cleanup(srv.Close)
	t.Cleanup(f.reset)
	f.url = srv.URL
	return f
}

func stripContainerPrefix(path, prefix string) (string, bool) {
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	after := path[len(prefix):]
	slash := strings.IndexByte(after, '/')
	if slash <= 0 {
		return "/", true
	}
	return after[slash:], true
}

func (f *dualFront) reset() {
	f.mu.Lock()
	c := f.cleanup
	f.wsAPI = nil
	f.pjAPI = nil
	f.cleanup = nil
	f.mu.Unlock()
	if c != nil {
		c()
	}
}

func (f *dualFront) setUp(t testing.TB, state string) (params, literals map[string]string, err error) {
	f.reset()
	st := &stateTB{TB: t}
	defer func() {
		switch r := recover().(type) {
		case nil:
		case stateFailure:
			st.close()
			params, literals, err = nil, nil, fmt.Errorf("setting up provider state %q: %s", state, r)
		default:
			st.close()
			panic(r)
		}
	}()

	switch {
	case isWorkspaceState(state):
		inst, p := startWorkspaceState(st, state)
		f.mu.Lock()
		f.wsAPI = inst.api
		f.cleanup = st.close
		f.mu.Unlock()
		return p, inst.literals(), nil

	case isProjectState(state):
		api, p := startProjectState(st, state)
		f.mu.Lock()
		f.pjAPI = api
		f.cleanup = st.close
		f.mu.Unlock()
		return p, nil, nil

	default:
		return nil, nil, fmt.Errorf("unknown provider state %q", state)
	}
}

// stateTB isolates per-state cleanups and converts Fatal calls from off-test
// goroutines (pact-go state handlers) into panics recovered by dualFront.setUp.
type stateTB struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

type stateFailure string

func (s *stateTB) Cleanup(fn func()) {
	s.mu.Lock()
	s.cleanups = append(s.cleanups, fn)
	s.mu.Unlock()
}

func (s *stateTB) FailNow()          { panic(stateFailure("failed")) }
func (s *stateTB) Fatal(args ...any) { panic(stateFailure(fmt.Sprint(args...))) }
func (s *stateTB) Fatalf(format string, args ...any) {
	panic(stateFailure(fmt.Sprintf(format, args...)))
}

func (s *stateTB) close() {
	s.mu.Lock()
	fs := s.cleanups
	s.cleanups = nil
	s.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}
