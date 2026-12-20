package workspacemode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

const fullTestConfig = `version: 1
repository:
  main-branch: main
  archetype: service
frameworks:
  - kind: quarkus
    root: .
actions:
  - name: build
    description: Build it
    execute: mvn -B verify
    environment:
      CI: "true"
bootstrap:
  - name: install
    execute: mvn -o -B -DskipTests install
agent:
  default-type: kimi
  activity-tracking: false
  refinement-model: haiku
`

func decodeJSONMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return m
}

func TestParseConfigFullAndJSONShape(t *testing.T) {
	cfg, err := ParseConfig(fullTestConfig)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Agent == nil || V(cfg.Agent.DefaultType) != "kimi" || cfg.Agent.ActivityTracking == nil || *cfg.Agent.ActivityTracking || V(cfg.Agent.RefinementModel) != "haiku" {
		t.Fatalf("unexpected Agent section: %+v", cfg.Agent)
	}
	if cfg.Actions[0].ID != "build" || cfg.Bootstrap[0].ID != "install" {
		t.Errorf("id should default to name: action=%q bootstrap=%q", cfg.Actions[0].ID, cfg.Bootstrap[0].ID)
	}

	root := decodeJSONMap(t, ConfigToJSON(cfg))
	if _, hasAgent := root["agent"]; hasAgent {
		t.Error("agent section must not be emitted into ConfigView JSON")
	}
	repo := root["repository"].(map[string]any)
	if repo["mainBranch"] != "main" || repo["archetype"] != "SERVICE" {
		t.Errorf("unexpected repository JSON: %v", repo)
	}
	action := root["actions"].([]any)[0].(map[string]any)
	if action["name"] != "build" || action["execute"] != "mvn -B verify" || action["interactive"] != false {
		t.Errorf("unexpected action JSON: %v", action)
	}
	if action["environment"].(map[string]any)["CI"] != "true" {
		t.Errorf("unexpected environment JSON: %v", action["environment"])
	}
	boot := root["bootstrap"].([]any)[0].(map[string]any)
	if boot["name"] != "install" || len(boot["environment"].(map[string]any)) != 0 {
		t.Errorf("unexpected bootstrap JSON: %v", boot)
	}
}

func TestParseConfigIgnoresLegacyBlocks(t *testing.T) {
	for _, legacy := range []string{
		"services:\n  - name: dev\n    start: run\n    web-view:\n      port: 8080\n",
		"daemons:\n  - name: dev\n    start: run\n",
		"services: notalist\n",
		"daemons:\n  - start: no-name\n",
	} {
		yamlStr := "version: 1\n" + legacy +
			"actions:\n  - name: build\n    execute: mvn -B verify\n" +
			"bootstrap:\n  - name: install\n    execute: ./install.sh\n"
		cfg, err := ParseConfig(yamlStr)
		if err != nil {
			t.Fatalf("legacy %q failed: %v", legacy, err)
		}
		if cfg.Actions[0].Name != "build" || cfg.Bootstrap[0].Name != "install" {
			t.Errorf("legacy %q lost entries: %+v", legacy, cfg)
		}
		root := decodeJSONMap(t, ConfigToJSON(cfg))
		if _, ok := root["services"]; ok {
			t.Errorf("services leaked for %q", legacy)
		}
		if _, ok := root["daemons"]; ok {
			t.Errorf("daemons leaked for %q", legacy)
		}
	}
}

func TestParseConfigEmptyAndInvalid(t *testing.T) {
	for _, empty := range []string{"", "   \n\t", "null\n", "---\n"} {
		cfg, err := ParseConfig(empty)
		if err != nil {
			t.Fatalf("ParseConfig(%q): %v", empty, err)
		}
		if len(cfg.Actions) != 0 || len(cfg.Bootstrap) != 0 || len(cfg.Frameworks) != 0 || cfg.Repository != nil {
			t.Errorf("expected empty config for %q, got %+v", empty, cfg)
		}
	}
	for _, bad := range []string{"version: 2", "actions: notalist", "version: 1\nactions:\n  - {}", ":\n  - [unclosed"} {
		if _, err := ParseConfig(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestReadConfigFilesPreferenceAndDegradation(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.yml")
	st := ReadConfigFile(missing)
	if st.Warning != nil || st.ConfigJSON != EmptyConfigJSON() {
		t.Errorf("missing file: %+v", st)
	}

	preferred := filepath.Join(dir, ".config/qits/repository.yml")
	legacy := filepath.Join(dir, ".qits-config.yml")
	if err := os.WriteFile(legacy, []byte(fullTestConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	st = ReadConfigFiles(preferred, legacy)
	if st.Warning != nil || st.Config.Actions[0].Name != "build" {
		t.Fatalf("legacy fallback failed: %+v", st)
	}

	if err := os.MkdirAll(filepath.Dir(preferred), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preferred, []byte("version: 1\nactions:\n  - name: preferred\n    execute: ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = ReadConfigFiles(preferred, legacy)
	if st.Warning != nil || st.Config.Actions[0].Name != "preferred" {
		t.Fatalf("preferred failed: %+v", st)
	}

	if err := os.WriteFile(preferred, []byte("version: 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = ReadConfigFiles(preferred, legacy)
	if st.Warning == nil || st.ConfigJSON != EmptyConfigJSON() {
		t.Fatalf("invalid file should warn and return empty: %+v", st)
	}
}

func TestConfigHolderReloadPreservesLastGoodAndSIGHUP(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "repository.yml")
	if err := os.WriteFile(file, []byte(fullTestConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	holder := NewConfigHolder(func() ConfigState { return ReadConfigFile(file) })
	st := holder.Reload()
	if st.Warning != nil || len(st.Config.Actions) != 1 || st.Config.Actions[0].Name != "build" {
		t.Fatalf("initial reload failed: %+v", st)
	}

	// Corrupt file: last good config stays, warning updates.
	if err := os.WriteFile(file, []byte("version: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st = holder.Reload()
	if st.Warning == nil {
		t.Fatal("expected warning on broken reload")
	}
	if len(st.Config.Actions) != 1 || st.Config.Actions[0].Name != "build" {
		t.Fatalf("expected last good config kept, got %+v", st.Config)
	}

	// Recover via SIGHUP.
	updated := "version: 1\nactions:\n  - id: test-id\n    name: test\n    execute: go test ./...\n"
	if err := os.WriteFile(file, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	holder.WatchSIGHUP(ctx)
	time.Sleep(20 * time.Millisecond)
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur := holder.State()
		if cur.Warning == nil && len(cur.Config.Actions) == 1 && cur.Config.Actions[0].ID == "test-id" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("SIGHUP did not reload config; final state: %+v", holder.State())
}
