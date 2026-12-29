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

// agyConfigOf runs the launch script on home up to agy, and answers the config.json of its own home.
func agyConfigOf(t *testing.T, spec LaunchSpec, home string) string {
	t.Helper()
	lines := strings.Split(spec.Script, "\n")
	lines[len(lines)-1] = `cd "$HOME/.gemini/config"; cat config.json`
	cmd := exec.Command("bash", "-c", strings.Join(lines, "\n"))
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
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

func TestAgySwitchesTheDisabledPluginsOff(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".gemini", "config")
	put(t, filepath.Join(config, "config.json"), `{"other":1,"plugins":{"swarm":{"enabled":true},"off":{"enabled":true}}}`)
	a := NewAgyCodeAgent().DisabledPlugins([]string{"off@antigravity-plugins-official", "it's"})
	spec, err := a.Start()
	if err != nil {
		t.Fatal(err)
	}
	sameJSON(t, agyConfigOf(t, spec, home), `{"other":1,"plugins":{"swarm":{"enabled":true},"it's":{"enabled":false},"off":{"enabled":false}}}`)
	if raw, _ := os.ReadFile(filepath.Join(config, "config.json")); !strings.Contains(string(raw), `"off":{"enabled":true}`) {
		t.Errorf("the volume's file changed: %s", raw)
	}
	// Nothing, an empty file or a broken one on the volume: the states alone.
	for _, volume := range []string{"", "-", "{"} {
		home := t.TempDir()
		if volume != "" {
			put(t, filepath.Join(home, ".gemini", "config", "config.json"), strings.Trim(volume, "-"))
		}
		sameJSON(t, agyConfigOf(t, spec, home), `{"plugins":{"it's":{"enabled":false},"off":{"enabled":false}}}`)
	}
	if spec, _ := NewAgyCodeAgent().SessionReporting("http://x").Start(); strings.Contains(spec.Script, "jq") {
		t.Errorf("config without any: %s", spec.Script)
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
	if got, err := svc.Install("gdocs"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v %v", got, err)
	}
	if ran[1] != "agy plugin install gdocs@antigravity-plugins-official" {
		t.Errorf("%q", ran)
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
