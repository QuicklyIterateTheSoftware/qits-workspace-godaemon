package workspacemode

import "testing"

func TestTheNameOfTheWorkspace(t *testing.T) {
	for url, want := range map[string]string{
		"wss://h/workspaces/daemon/42": "ws-42",
		"wss://h/workspaces/daemon/x":  "",
		"wss://h/workspaces/daemon/":   "",
		"":                             "",
	} {
		if got := workspaceName(url); got != want {
			t.Errorf("%q: %q", url, got)
		}
	}
}
