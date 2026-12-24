package workspacemode

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

func TestTheSourceOfTheProgramsRecords(t *testing.T) {
	projects := codingagents.NewWorkLinkProjectsWithFetch("example.eu", func() string { return "tok" }, func(string, string) (string, error) {
		return `{"entries":[{"project":{"id":"p-1","slug":"alpha"}}]}`, nil
	}, time.Now)
	for end := time.Now().Add(2 * time.Second); projects.Slug("p-1") == "" && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	for _, c := range []struct{ url, project, source, workspace string }{
		{"wss://h/workspaces/daemon/42", "p-1", "_workspace/alpha/repo-a/ws-42/programs", "ws-42"},
		{"wss://h/workspaces/daemon/42", "p-2", "", "ws-42"},
		{"wss://h/workspaces/daemon/x", "p-1", "", ""},
		{"", "p-1", "", ""},
	} {
		r := &Runtime{cfg: Config{URL: c.url, ProjectID: c.project, RepoName: "repo-a"}, workLinkProjects: projects}
		if source, workspace := r.programsSource(); source != c.source || workspace != c.workspace {
			t.Errorf("%+v: %q %q", c, source, workspace)
		}
	}
}
