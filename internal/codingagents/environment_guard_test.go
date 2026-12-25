package codingagents

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runEnvironmentGuard(t *testing.T, command string) (int, string) {
	t.Helper()
	payload := map[string]any{
		"session_id":      "00000000-0000-4000-8000-000000000001",
		"hook_event_name": "PreToolUse",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": command, "description": "env"},
	}
	// Claude Code writes & < > literally; Go's default escapes them as \u00XX.
	// The verdict must not depend on which.
	escaped, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var literal bytes.Buffer
	enc := json.NewEncoder(&literal)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		t.Fatal(err)
	}
	code, stderr := runEnvironmentGuardWith(t, command, literal.Bytes())
	if code2, stderr2 := runEnvironmentGuardWith(t, command, escaped); code2 != code || stderr2 != stderr {
		t.Fatalf("%q: escaped JSON gave exit %d, literal JSON exit %d", command, code2, code)
	}
	return code, stderr
}

func runEnvironmentGuardWith(t *testing.T, command string, input []byte) (int, string) {
	t.Helper()
	var err error
	code, out := -1, ""
	// sh is the contract; bash and dash, when present, must agree with it.
	for _, shell := range []string{"sh", "bash", "dash"} {
		if _, lookErr := exec.LookPath(shell); lookErr != nil {
			if shell == "sh" {
				t.Fatalf("sh not found: %v", lookErr)
			}
			continue
		}
		cmd := exec.Command(shell, "-c", EnvironmentGuardHookCommand)
		cmd.Stdin = bytes.NewReader(input)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err = cmd.Run()
		if stdout.Len() != 0 {
			t.Fatalf("%s: hook wrote to stdout for %q: %q", shell, command, stdout.String())
		}
		got := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			got = exit.ExitCode()
		} else if err != nil {
			t.Fatalf("%s: running hook: %v", shell, err)
		}
		if shell == "sh" {
			code, out = got, stderr.String()
		} else if got != code || stderr.String() != out {
			t.Fatalf("%s disagrees with sh on %q: exit %d vs %d", shell, command, got, code)
		}
	}
	return code, out
}

// environmentListings are refused and ordinaryCommands pass, under every harness.
var environmentListings = []string{
	"env",
	"env | grep X",
	"ls; printenv",
	"cat /proc/self/environ",
	"export -p",
	"set",
	"printenv -0",
	"/usr/bin/env",
	"git status && env",
	"false || printenv",
	"echo $(env)",
	"ls\nenv",
	"declare -x",
	"declare -p",
	"typeset -x",
	"export",
	"env > /tmp/x",
	"tr '\\0' '\\n' < /proc/1/environ",
	// Substitutions inside double quotes execute, so they are code.
	`echo "$(env)"`,
	"echo \"x `printenv` y\"",
	// Code after a heredoc's terminator line counts again.
	"cat <<EOF\nx\nEOF\nenv",
	"bash -c 'true'; env",
	// An apostrophe in a comment opens no quote.
	"ls # don't\nenv",
}

var ordinaryCommands = []string{
	"env FOO=1 go test",
	"printenv HOME",
	"echo set",
	"git status",
	"settings",
	`[ -n "$QITS_TOKEN" ] && echo set`,
	"set -euo pipefail; go build ./...",
	"declare -x FOO=bar",
	`grep -rn "env" .`,
	"go test ./internal/environment/...",
	`echo "say \"hi\""`,
	// Quoted text and heredoc bodies are not code (qits-4720).
	"echo '{\"body\":\"the command `env` is refused; see `printenv` too\"}' | qits work comment create qits-4720 --body-file -",
	"echo 'env'",
	`git commit -m "explain why; env is refused"`,
	"cat > /tmp/f <<'EOF'\nenv\nprintenv\nEOF",
	"cat > /tmp/f <<EOF\nenv\nprintenv\nEOF",
	"cat > /tmp/f <<-EOF\n\tenv\n\tEOF\necho done",
	"grep -n 'set' file",
	"echo 'see /proc/self/environ'",
	"ls # what does env print?\necho ok",
}

func TestEnvironmentGuardHookRefusesEnvironmentListings(t *testing.T) {
	for _, command := range environmentListings {
		code, stderr := runEnvironmentGuard(t, command)
		if code != 2 {
			t.Errorf("%q: exit %d, want 2", command, code)
			continue
		}
		if strings.TrimSpace(stderr) != EnvironmentGuardRefusal {
			t.Errorf("%q: stderr %q", command, stderr)
		}
	}
}

func TestEnvironmentGuardHookAllowsOrdinaryCommands(t *testing.T) {
	for _, command := range ordinaryCommands {
		if code, stderr := runEnvironmentGuard(t, command); code != 0 || stderr != "" {
			t.Errorf("%q: exit %d stderr %q, want 0 and silence", command, code, stderr)
		}
	}
}

func TestEnvironmentGuardHookInstalledInEverySession(t *testing.T) {
	for name, agent := range map[string]CodingAgent{
		"plain":     NewClaudeCodeAgent(),
		"reporting": NewClaudeCodeAgent().SessionReporting("http://127.0.0.1:9/hooks/claude-code?commandId=c").ActivityTracking(false),
		"tracking":  NewClaudeCodeAgent().SessionReporting("http://127.0.0.1:9/hooks/claude-code?commandId=c").ActivityTracking(true),
		"worklinks": NewClaudeCodeAgent().WorkLinks(true, []string{"qits"}, "example.eu"),
	} {
		for kind, render := range map[string]func() (LaunchSpec, error){
			"start": agent.Start,
			"run":   func() (LaunchSpec, error) { return agent.Run("hi") },
			"chat":  agent.Chat,
		} {
			spec, err := render()
			if err != nil {
				t.Fatalf("%s/%s: %v", name, kind, err)
			}
			var guard bytes.Buffer
			enc := json.NewEncoder(&guard)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(EnvironmentGuardHookCommand)
			want := `"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":` +
				strings.TrimSpace(guard.String()) + `,"timeout":5}]}`
			if !strings.Contains(spec.Script, shellQuoteInner(want)) {
				t.Fatalf("%s/%s: PreToolUse guard missing from %s", name, kind, spec.Script)
			}
		}
	}
}

// shellQuoteInner is how text appears inside a shellQuote'd argument.
func shellQuoteInner(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

// inAgyHome runs command in the folder of hooks.json, in place of the script's last line, the agy
// call. bash reads the script from a file: one argument holds 128 KiB.
func inAgyHome(t *testing.T, script, command, stdin string) []byte {
	t.Helper()
	file := filepath.Join(t.TempDir(), "launch.sh")
	script = strings.TrimSuffix(script, lastLine(script)) + "cd \"$HOME/.gemini/config\"\n" + command
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", file)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("staging: %v", err)
	}
	return out
}

// agyHooks is the hooks.json that the script stages.
func agyHooks(t *testing.T, script string) map[string]map[string][]map[string]any {
	t.Helper()
	out := inAgyHome(t, script, "cat hooks.json", "")
	var doc map[string]map[string][]map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("hooks.json: %v\n%s", err, out)
	}
	return doc
}

// The guard is run as Antigravity runs it: the command from the staged file, by sh -c, with the
// payload of its hooks documentation (agy 1.6.4).
func TestTheAgyEnvironmentGuardDeniesListingsAndPassesTheRest(t *testing.T) {
	spec, err := NewAgyCodeAgent().Start()
	if err != nil {
		t.Fatal(err)
	}
	group := agyHooks(t, spec.Script)["qits-environment-guard"]["PreToolUse"][0]
	if group["matcher"] != "run_command" {
		t.Fatalf("matcher %v", group["matcher"])
	}
	guard := group["hooks"].([]any)[0].(map[string]any)["command"].(string)
	verdict := func(command string) map[string]string {
		payload, err := json.Marshal(map[string]any{
			"toolCall":       map[string]any{"id": "toolu_01", "name": "run_command", "args": map[string]any{"CommandLine": command, "Cwd": "/env"}},
			"stepIdx":        19,
			"conversationId": "c", "lastUserInput": `run "CommandLine": "env"`, "hookEventName": "PreToolUse", "cwd": "/workspace",
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", guard)
		cmd.Stdin = bytes.NewReader(payload)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%q: %v", command, err)
		}
		var v map[string]string
		if err := json.Unmarshal(out, &v); err != nil {
			t.Fatalf("%q answered %q", command, out)
		}
		return v
	}
	for _, command := range environmentListings {
		if v := verdict(command); v["decision"] != "deny" || v["reason"] != EnvironmentGuardRefusal {
			t.Errorf("%q: %v", command, v)
		}
	}
	for _, command := range ordinaryCommands {
		if v := verdict(command); len(v) != 0 {
			t.Errorf("%q: %v", command, v)
		}
	}
}

func TestTheAgyEnvironmentGuardIsInEveryLaunch(t *testing.T) {
	for name, agent := range map[string]CodingAgent{
		"plain":     NewAgyCodeAgent(),
		"reporting": NewAgyCodeAgent().SessionReporting("http://127.0.0.1:9/hooks/claude-code?commandId=c").ActivityTracking(true),
		"mcp":       NewAgyCodeAgent().McpServer("browser", StdioMcp("qits-browser-mcp")),
	} {
		for kind, render := range map[string]func() (LaunchSpec, error){
			"start": agent.Start,
			"run":   func() (LaunchSpec, error) { return agent.Run("hi") },
			"chat":  agent.Chat,
		} {
			spec, err := render()
			if err != nil {
				t.Fatalf("%s/%s: %v", name, kind, err)
			}
			hooks := agyHooks(t, spec.Script)
			if len(hooks["qits-environment-guard"]["PreToolUse"]) != 1 {
				t.Errorf("%s/%s: no guard in %v", name, kind, hooks)
			}
			if _, reports := hooks["qits-session-reporting"]; reports != (name == "reporting") {
				t.Errorf("%s/%s: reporting %v", name, kind, reports)
			}
		}
	}
}
