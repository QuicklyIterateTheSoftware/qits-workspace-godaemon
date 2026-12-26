package editcheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// say runs one hook call and answers the message it injects, "" for {}.
func say(t *testing.T, dir string, event map[string]any, args ...string) string {
	t.Helper()
	in, _ := json.Marshal(event)
	var out strings.Builder
	if code := (Command{Args: args, Dir: dir, Stdin: strings.NewReader(string(in)), Stdout: &out}).Run(t.Context()); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var answer struct {
		InjectSteps []struct {
			SystemMessage struct{ SystemMessage string }
		}
	}
	if err := json.Unmarshal([]byte(out.String()), &answer); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if len(answer.InjectSteps) == 0 {
		return ""
	}
	return answer.InjectSteps[0].SystemMessage.SystemMessage
}

func edit(path string) map[string]any {
	return map[string]any{"conversationId": "c1", "cwd": filepath.Dir(path),
		"toolCall": map[string]any{"name": "edit_file", "args": map[string]any{"Path": path}}}
}

func write(t *testing.T, content string, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// tools puts a gopls and a tsc on the PATH that print out and log how they were called.
func tools(t *testing.T, gopls, tsc string) (log string) {
	t.Helper()
	bin := t.TempDir()
	log = filepath.Join(bin, "log")
	for name, out := range map[string]string{"gopls": gopls, "tsc": tsc} {
		write(t, "#!/bin/sh\necho \"$PWD "+name+" $*\" >> '"+log+"'\ncat <<'END'\n"+out+"\nEND\nexit 1\n", bin, name)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}

func TestErrorsInEditedFilesAreReportedOnce(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, "module m\n", root, "svc", "go.mod")
	goFile := write(t, "package a\n", root, "svc", "a", "a.go")
	write(t, "{}", root, "web", "tsconfig.json")
	write(t, "{}", root, "web", "tsconfig.spec.json")
	write(t, "", root, "web", "node_modules", "x")
	tsFile := write(t, "", root, "web", "src", "a (1).ts")
	log := tools(t,
		goFile+":3:1-9: undefined: x\n"+filepath.Join(root, "svc", "other.go")+":1:1: not edited\nnoise",
		"src/a (1).ts(1,7): error TS2322: no number\nsrc/b.ts(1,1): error TS1: not edited\nerror TS6379: noise")
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{goFile, goFile, filepath.Join(link, "web", "src", "a (1).ts")} {
		if got := say(t, dir, edit(path), Note); got != "" {
			t.Fatal(got)
		}
	}
	other := edit(goFile)
	other["conversationId"] = "c2"
	if got := say(t, dir, other, Report, Go, TypeScript); got != "" {
		t.Errorf("another conversation: %s", got)
	}
	want := "Errors in files you just edited:\n" + goFile + ":3:1-9: undefined: x\n" + tsFile + "(1,7): error TS2322: no number"
	if got := say(t, dir, edit(""), Report, Go, TypeScript); got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}
	if got := say(t, dir, edit(""), Report, Go, TypeScript); got != "" {
		t.Errorf("again: %s", got)
	}
	calls, _ := os.ReadFile(log)
	if n := strings.Count(string(calls), "\n"); n != 3 || !strings.Contains(string(calls), filepath.Join(root, "svc")+" gopls check -severity=error "+goFile+"\n") {
		t.Errorf("%s", calls)
	}
}

func TestWhatIsNotChecked(t *testing.T) {
	root := t.TempDir()
	write(t, "{}", root, "bare", "tsconfig.json")
	noPackages := write(t, "", root, "bare", "a.ts")
	noModule := write(t, "", root, "loose", "a.go")
	write(t, "module m\n", root, "svc", "go.mod")
	goFile := write(t, "", root, "svc", "a.go")
	failed := edit(goFile)
	failed["error"] = "no such text"
	outside := edit(goFile)
	outside["conversationId"] = "../c1"
	log := tools(t, "", "")
	for name, c := range map[string]struct {
		event     map[string]any
		languages []string
	}{
		"a project without packages": {edit(noPackages), []string{Go, TypeScript}},
		"a file outside a module":    {edit(noModule), []string{Go, TypeScript}},
		"another language":           {edit(write(t, "", root, "svc", "a.md")), []string{Go, TypeScript}},
		"a file that is gone":        {edit(filepath.Join(root, "svc", "gone.go")), []string{Go, TypeScript}},
		"a failed edit":              {failed, []string{Go, TypeScript}},
		"a strange conversation":     {outside, []string{Go, TypeScript}},
		"a language that is off":     {edit(goFile), []string{TypeScript}},
	} {
		dir := t.TempDir()
		say(t, dir, c.event, Note)
		if got := say(t, dir, c.event, append([]string{Report}, c.languages...)...); got != "" {
			t.Errorf("%s: %s", name, got)
		}
		if calls, err := os.ReadFile(log); err == nil {
			t.Errorf("%s: %s", name, calls)
			_ = os.Remove(log)
		}
	}
	var out strings.Builder
	if (Command{Args: []string{Report}, Stdin: strings.NewReader("no json"), Stdout: &out}).Run(t.Context()) != 0 || out.String() != "{}" {
		t.Errorf("%s", out.String())
	}
}

func TestManyErrorsAreCut(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, "module m\n", root, "go.mod")
	file := write(t, "", root, "a.go")
	var lines []string
	for i := range 30 {
		lines = append(lines, file+":"+string(rune('1'+i%9))+":"+strings.Repeat("1", i/9+1)+": bad")
	}
	tools(t, strings.Join(lines, "\n"), "")
	dir := t.TempDir()
	say(t, dir, edit(file), Note)
	if got := say(t, dir, edit(file), Report, Go); strings.Count(got, "\n") != maxLines+1 || !strings.HasSuffix(got, "\n...") {
		t.Errorf("%s", got)
	}
}
