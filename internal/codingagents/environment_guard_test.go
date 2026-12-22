package codingagents

import (
	"bytes"
	"encoding/json"
	"errors"
	"os/exec"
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

func TestEnvironmentGuardHookRefusesEnvironmentListings(t *testing.T) {
	refused := []string{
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
	for _, command := range refused {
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
	allowed := []string{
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
	for _, command := range allowed {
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
				strings.TrimSpace(guard.String()) + `,"timeout":5}]}]`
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
