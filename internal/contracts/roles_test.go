package contracts_test

import (
	"net/http/httptest"
	"os"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	os.Exit(m.Run())
}

// TestRoles holds the callers docs/openapi.yml names to both APIs behind the
// daemon's own token check: no token answers 401, the container's API token
// is admitted. The token carries no roles, so every caller sends the same one.
func TestRoles(t *testing.T) {
	const token = "contract-roles-token"
	f := newDualFront(t)
	api, err := httpapi.NewAPIServer(httpapi.APIConfig{APIToken: token}, f.handler)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	const only503 = "The golden masters record only its 503, of a daemon that is not ready."
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{
			BaseURL: srv.URL,
			Setup: func(t *testing.T, state string) map[string]any {
				params, _, err := f.setUp(t, state)
				if err != nil {
					t.Fatal(err)
				}
				return anyParams(params)
			},
		},
		Authorization: func(*testing.T, ...string) string { return "Bearer " + token },
		Exceptions: map[string]string{
			"launchAgent any token":     only503,
			"openAgentSignIn any token": only503,
		},
	})
}
