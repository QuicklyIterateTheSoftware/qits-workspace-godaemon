package codingagents

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// put writes a file of a test's home, and its folder.
func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// agyConfigOf runs the launch script on home up to agy, and answers the config files of its own home.
func agyConfigOf(t *testing.T, spec LaunchSpec, home string) (config, skills, shared string) {
	t.Helper()
	lines := strings.Split(spec.Script, "\n")
	lines[len(lines)-1] = `cd "$HOME/.gemini/config"; cat config.json; echo ==; cat skills.json; echo ==; cat shared-skills.json`
	cmd := exec.Command("bash", "-c", strings.Join(lines, "\n"))
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	parts := strings.Split(string(out), "==\n")
	return parts[0], parts[1], parts[2]
}

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%v: %q", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestAgyLoadsTheAgentsSkillsAndPluginStates(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".gemini", "config")
	put(t, filepath.Join(config, "config.json"), `{"other":1,"plugins":{"swarm":{"enabled":true},"off":{"enabled":true}}}`)
	put(t, filepath.Join(config, "skills.json"), `{"entries":[{"path":"/shared"}]}`)
	a := NewAgyCodeAgent().
		AgentConfig("/agents/it's", map[string]bool{"mine": true, "off": true}).
		DisabledPlugins([]string{"off@antigravity-plugins-official"})
	spec, err := a.Start()
	if err != nil {
		t.Fatal(err)
	}
	got, skills, shared := agyConfigOf(t, spec, home)
	sameJSON(t, got, `{"other":1,"plugins":{"swarm":{"enabled":true},"mine":{"enabled":true},"off":{"enabled":false}}}`)
	sameJSON(t, skills, `{"inherits":[{"path":"~/.gemini/config/shared-skills.json"}],"entries":[{"path":"/agents/it's/skills"}]}`)
	sameJSON(t, shared, `{"entries":[{"path":"/shared"}]}`)
	if !strings.Contains(spec.Script, "they are reviewed before they are shared") {
		t.Error("the agent is not told where its skills go")
	}
	if raw, _ := os.ReadFile(filepath.Join(config, "config.json")); !strings.Contains(string(raw), `"off":{"enabled":true}`) {
		t.Errorf("the volume's file changed: %s", raw)
	}
	if notes := a.RenderNotes(); len(notes) != 1 || !strings.Contains(notes[0], "memory") {
		t.Errorf("%q", notes)
	}
	// Nothing, an empty file or a broken one on the volume: the states alone.
	for _, volume := range []string{"", "-", "{"} {
		home := t.TempDir()
		if volume != "" {
			put(t, filepath.Join(home, ".gemini", "config", "config.json"), strings.Trim(volume, "-"))
		}
		got, _, shared := agyConfigOf(t, spec, home)
		sameJSON(t, got, `{"plugins":{"mine":{"enabled":true},"off":{"enabled":false}}}`)
		sameJSON(t, shared, `{}`)
	}
	if spec, _ := NewAgyCodeAgent().SessionReporting("http://x").Start(); strings.Contains(spec.Script, "skills.json") || strings.Contains(spec.Script, "jq") {
		t.Errorf("config without any: %s", spec.Script)
	}
}

func TestLaunchEnabledPluginsAreTheHarnesssOwn(t *testing.T) {
	mount, dir := t.TempDir(), t.TempDir()
	put(t, filepath.Join(mount, ".gemini", "config", "plugins", "shared", "plugin.json"), "{}")
	put(t, filepath.Join(mount, ".gemini", "config", "plugins", "gdocs", "plugin.json"), "{}")
	put(t, filepath.Join(mount, ".claude", "settings.json"), `{"enabledPlugins":{"s@claude-plugins-official":true}}`)
	put(t, filepath.Join(dir, "settings.json"),
		`{"enabledPlugins":{"a@claude-plugins-official":true,"gdocs@antigravity-plugins-official":true,"p@antigravity-plugins-partners":false}}`)
	if got := LaunchEnabledPlugins(apigen.AgentTypeAgy, mount, dir); !reflect.DeepEqual(got, map[string]bool{"shared": false, "gdocs": true, "p": false}) {
		t.Errorf("Antigravity: %v", got)
	}
	if got := LaunchEnabledPlugins(apigen.AgentTypeClaude, mount, dir); !reflect.DeepEqual(got,
		map[string]bool{"a@claude-plugins-official": true, "s@claude-plugins-official": false}) {
		t.Errorf("Claude: %v", got)
	}
}

func TestThePluginServiceOfAntigravity(t *testing.T) {
	mount, dir := t.TempDir(), t.TempDir()
	list := `[{"name":"Google Docs","enabled":true,"path":"/h/.gemini/config/plugins/gdocs"},{"name":"b","enabled":false,"path":"/h/b"}]`
	code := 0
	var ran []string
	runner := &fakeRunner{fn: func(argv []string, _ string, env map[string]string) ProcessResult {
		ran = append(ran, strings.Join(argv, " "))
		if env["HOME"] != mount {
			t.Errorf("HOME is %q", env["HOME"])
		}
		return ProcessResult{Stdout: list, ExitCode: code}
	}}
	svc := NewAgentPluginService(runner, mount, dir, fakeDefaults{agentType: apigen.AgentTypeAgy})
	want := []InstalledPluginDTO{{PluginID: "gdocs", Enabled: true}, {PluginID: "b"}}
	if got, err := svc.ListInstalled(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v %v", got, err)
	}
	put(t, filepath.Join(dir, "settings.json"), `{"k":1,"enabledPlugins":{"a@claude-plugins-official":true}}`)
	got, err := svc.EnableFor(dir, "gdocs")
	if err != nil || !reflect.DeepEqual(got, []InstalledPluginDTO{{PluginID: "gdocs@antigravity-plugins-official", Enabled: true}}) {
		t.Errorf("%v %v", got, err)
	}
	if ran[1] != "agy plugin install gdocs@antigravity-plugins-official" {
		t.Errorf("%q", ran)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	sameJSON(t, string(raw), `{"k":1,"enabledPlugins":{"a@claude-plugins-official":true,"gdocs@antigravity-plugins-official":true}}`)
	// Claude Code's half of the service works beside it, and keeps to its own.
	if _, err := svc.InstallOf(apigen.AgentTypeClaude, "x"); err != nil || ran[len(ran)-1] != "claude plugin install x@claude-plugins-official" {
		t.Errorf("%q %v", ran, err)
	}
	claude := NewAgentPluginService(runner, mount, dir, fakeDefaults{agentType: apigen.AgentTypeClaude})
	if got, err := claude.ListFor(dir); err != nil || len(got) != 1 || got[0].PluginID != "a@claude-plugins-official" {
		t.Errorf("%v %v", got, err)
	}
	for _, answer := range []string{"no json", ""} {
		list = answer
		if _, err := svc.ListInstalled(); err == nil {
			t.Errorf("%q was read", answer)
		}
	}
	list, code = "[]", 1
	if _, err := svc.ListInstalled(); err == nil {
		t.Error("a failed list was read")
	}
	if _, err := NewAgentPluginService(&errorRunner{err: os.ErrNotExist}, mount, dir, fakeDefaults{agentType: apigen.AgentTypeAgy}).ListInstalled(); err == nil {
		t.Error("no agy, no error")
	}
}
