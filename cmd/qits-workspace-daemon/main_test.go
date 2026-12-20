package main

import "testing"

func TestSelectMode(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"empty idle", map[string]string{}, ""},
		{"explicit project", map[string]string{"QITS_AGENT_DAEMON_MODE": "project", "QITS_WORKSPACE_DAEMON_URL": "wss://w"}, "project"},
		{"explicit workspace", map[string]string{"QITS_AGENT_DAEMON_MODE": "WORKSPACE", "QITS_PROJECTS_DAEMON_URL": "wss://p"}, "workspace"},
		{"auto project", map[string]string{"QITS_PROJECTS_DAEMON_URL": "wss://projects.qits.wohlben.eu/projects/daemon/p1"}, "project"},
		{"auto workspace", map[string]string{"QITS_WORKSPACE_DAEMON_URL": "wss://workspaces.qits.wohlben.eu/workspaces/daemon/1"}, "workspace"},
		{"project wins when both urls", map[string]string{"QITS_PROJECTS_DAEMON_URL": "wss://p", "QITS_WORKSPACE_DAEMON_URL": "wss://w"}, "project"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectMode(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("selectMode() = %q, want %q", got, tc.want)
			}
		})
	}
}
