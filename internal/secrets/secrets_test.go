package secrets

import (
	"slices"
	"strings"
	"testing"
)

func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestScrubEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"QITS_TOKEN=tok-1",
		"QITS_TOKEN_SUBJECT=subj-1",
		"QITS_DELIVERY_TOKEN=del-1",
		"QITS_DELIVERY_TOKEN_SUBJECT=del-subj-1",
		"QITS_PROJECTS_DAEMON_API_TOKEN=proj-api",
		"QITS_WORKSPACE_DAEMON_API_TOKEN=ws-api",
		"EXTRA_SECRET=boom",
		"KEEP=a=b",
	}
	inCopy := slices.Clone(in)

	got := ScrubEnv(in, "EXTRA_SECRET")
	if !slices.Equal(in, inCopy) {
		t.Fatalf("ScrubEnv mutated input slice")
	}

	want := []string{"PATH=/usr/bin", "KEEP=a=b"}
	if !slices.Equal(got, want) {
		t.Fatalf("ScrubEnv = %v, want %v", got, want)
	}
}

func TestScrubEnvNil(t *testing.T) {
	if got := ScrubEnv(nil); got != nil {
		t.Fatalf("ScrubEnv(nil) = %v, want nil", got)
	}
}

func TestScrubMap(t *testing.T) {
	m := map[string]string{
		"HOME":                            "/root",
		"QITS_TOKEN":                      "tok-1",
		"QITS_TOKEN_SUBJECT":              "subj-1",
		"QITS_DELIVERY_TOKEN":             "del-1",
		"QITS_DELIVERY_TOKEN_SUBJECT":     "del-subj-1",
		"QITS_PROJECTS_DAEMON_API_TOKEN":  "proj-api",
		"QITS_WORKSPACE_DAEMON_API_TOKEN": "ws-api",
		"CUSTOM":                          "drop-me",
	}
	ScrubMap(m, "CUSTOM")
	if len(m) != 1 || m["HOME"] != "/root" {
		t.Fatalf("ScrubMap left %v, want only HOME=/root", m)
	}
	ScrubMap(nil, "CUSTOM")
}

func TestChildEnvScrubAndOverride(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"QITS_TOKEN=container-tok",
		"QITS_DELIVERY_TOKEN=del-tok",
		"QITS_PROJECTS_DAEMON_API_TOKEN=api-tok",
		"QITS_WORKSPACE_DAEMON_API_TOKEN=ws-api-tok",
		"FOO=old",
	}
	overrides := map[string]string{
		"QITS_TOKEN": "session-tok",
		"FOO":        "new",
		"BAR":        "val",
	}
	got := ChildEnv(base, overrides, true)
	m := envToMap(got)

	if m["PATH"] != "/usr/bin" {
		t.Fatalf("PATH = %q, want /usr/bin", m["PATH"])
	}
	if m["QITS_TOKEN"] != "session-tok" {
		t.Fatalf("QITS_TOKEN = %q, want session-tok", m["QITS_TOKEN"])
	}
	if m["FOO"] != "new" {
		t.Fatalf("FOO = %q, want new", m["FOO"])
	}
	if m["BAR"] != "val" {
		t.Fatalf("BAR = %q, want val", m["BAR"])
	}
	for _, absent := range []string{
		DeliveryToken,
		ProjectsDaemonAPIToken,
		WorkspaceDaemonAPIToken,
	} {
		if _, exists := m[absent]; exists {
			t.Fatalf("expected %s to be scrubbed", absent)
		}
	}
}

func TestChildEnvNoScrub(t *testing.T) {
	base := []string{"QITS_TOKEN=container-tok", "FOO=old"}
	got := ChildEnv(base, map[string]string{"FOO": "new"}, false)
	m := envToMap(got)
	if m["QITS_TOKEN"] != "container-tok" || m["FOO"] != "new" {
		t.Fatalf("ChildEnv(scrub=false) = %v", m)
	}
}

func TestDefaultKeysReturnsCopy(t *testing.T) {
	k1 := DefaultKeys()
	if len(k1) != 6 {
		t.Fatalf("len(DefaultKeys()) = %d, want 6", len(k1))
	}
	k1[0] = "MUTATED"
	k2 := DefaultKeys()
	if k2[0] != Token {
		t.Fatalf("DefaultKeys did not return a copy: %q", k2[0])
	}
}
