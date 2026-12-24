package workspacemode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const itemUUID = "01a2a261-d625-74ef-a528-301000000917"

func TestWorkQualifiedIDOf(t *testing.T) {
	for _, c := range []struct{ work, entity, want string }{
		{itemUUID, "qits-7", "qits-7"},
		{itemUUID, "contract-00000001-10", "contract-00000001-10"},
		{"qits-7", "", "qits-7"},
		{itemUUID, "", ""},
		{itemUUID, itemUUID, ""},
		{"a1a2a261-d625-74ef-a528-301000000917", "", ""}, // reads like <project>-<number>
		{"", "qits-7", ""},
		{"", "", ""},
	} {
		if got := workQualifiedIDOf(c.work, c.entity); V(got) != c.want || (got == nil) != (c.want == "") {
			t.Errorf("work %q, entity %q: %q, want %q", c.work, c.entity, V(got), c.want)
		}
	}
}

// The readable id is answered while the agent is known, after a restart, and from the agent.json of an
// older daemon, which holds the same members.
func TestAgentWorktreeNamesItsWorkItemReadably(t *testing.T) {
	rt, _, fx := adhocRuntime(t)
	api := NewWorkspaceAPI(nil)
	api.WireWorktrees(NewAgentWorktrees(fx.base, fx.agentsRoot, "wrapper"), nil)
	api.WireAgents(rt, nil, nil, nil, nil, nil, "", nil)
	check := func(when, want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent-worktrees/one", nil))
		var got map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", when, rec.Code, rec.Body)
		}
		if _, technical := got["workId"]; technical || string(got["workQualifiedId"]) != want {
			t.Fatalf("%s: %s, want workQualifiedId %s and no workId", when, rec.Body, want)
		}
	}
	req := adhocStart("one")
	if _, err := rt.Start(req); err != nil {
		t.Fatal(err)
	}
	check("without an item", "null")
	req.WorkID, req.EntityID = itemUUID, "qits-7"
	if _, err := rt.Start(req); err != nil {
		t.Fatal(err)
	}
	check("running", `"qits-7"`)
	delete(rt.agents, "one")
	check("after a restart", `"qits-7"`)

	file := filepath.Join(fx.agentsRoot, "one", AgentMetadataFile)
	for old, want := range map[string]string{
		`{"agentId":"one","workId":"` + itemUUID + `","entityId":"qits-7","wrapperBranch":"ticket/qits-7","harness":"CLAUDE","sessionId":null}`: `"qits-7"`,
		`{"agentId":"one","workId":"` + itemUUID + `","entityId":null,"wrapperBranch":"ticket/qits-7","harness":"CLAUDE","sessionId":null}`:     "null",
	} {
		if err := os.WriteFile(file, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		check("from an older file", want)
	}
}
