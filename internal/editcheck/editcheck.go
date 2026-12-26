// Package editcheck is qits-edit-check, which Antigravity's hooks run (qits-5372): agy has no language
// server, so the errors in a Go or TypeScript file that the agent edited come from here, as Claude Code
// brings them from its own.
package editcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// Name is the command's: a link to the daemon's binary.
	Name = "qits-edit-check"
	// Note remembers the file of a PostToolUse event, Report answers a PostInvocation with the errors
	// in the files noted since the last one.
	Note   = "note"
	Report = "report"
	// Go and TypeScript are the languages Report takes as arguments.
	Go         = "go"
	TypeScript = "typescript"

	maxLines = 20
	// checkTime is less than what the hook has, so that a slow check ends with an answer.
	checkTime = 20 * time.Second
)

var (
	conversation = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	// gopls: path:line:col-col: text. tsc: path(line,col): error TSn: text.
	place = regexp.MustCompile(`^(.+?)(?::\d+:\d+(?:-[\d:]+)?: |\(\d+,\d+\): error )`)
)

// Command is one call by a hook. It must not fail the agent's step, so it always answers a JSON object.
type Command struct {
	Args []string
	// Dir is where the notes are.
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
}

type event struct {
	ConversationID string `json:"conversationId"`
	Cwd            string `json:"cwd"`
	Error          string `json:"error"`
	ToolCall       struct {
		Args struct {
			Path string `json:"Path"`
		} `json:"args"`
	} `json:"toolCall"`
}

// Run answers the exit code, which is always 0.
func (c Command) Run(ctx context.Context) int {
	answer := []byte("{}")
	defer func() { _, _ = c.Stdout.Write(answer) }()
	var e event
	if len(c.Args) == 0 || json.NewDecoder(c.Stdin).Decode(&e) != nil || !conversation.MatchString(e.ConversationID) {
		return 0
	}
	notes := filepath.Join(c.Dir, "qits-edits-"+e.ConversationID)
	switch c.Args[0] {
	case Note:
		note(notes, e)
	case Report:
		if text := report(ctx, notes, c.Args[1:]); text != "" {
			type message struct {
				SystemMessage string `json:"systemMessage"`
			}
			type step struct {
				SystemMessage message `json:"systemMessage"`
			}
			answer, _ = json.Marshal(map[string][]step{"injectSteps": {{message{text}}}})
		}
	}
	return 0
}

func note(notes string, e event) {
	path := e.ToolCall.Args.Path
	if path == "" || e.Error != "" || strings.ContainsAny(path, "\r\n") {
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(e.Cwd, path)
	}
	if f, err := os.OpenFile(notes, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = f.WriteString(path + "\n")
		_ = f.Close()
	}
}

// check is one run of a checker, in dir.
type check struct {
	dir  string
	argv []string
}

func report(ctx context.Context, notes string, languages []string) string {
	raw, err := os.ReadFile(notes)
	if err != nil {
		return ""
	}
	_ = os.Remove(notes)
	edited := map[string]bool{}
	var files []string
	for path := range strings.Lines(string(raw)) {
		// The checkers name a file by its real path.
		if path, err := filepath.EvalSymlinks(strings.TrimSpace(path)); err == nil && !edited[path] {
			edited[path] = true
			files = append(files, path)
		}
	}
	var checks []check
	if slices.Contains(languages, Go) {
		checks = append(checks, goChecks(files)...)
	}
	if slices.Contains(languages, TypeScript) {
		checks = append(checks, typeScriptChecks(files)...)
	}
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	found := make([][]string, len(checks))
	var wg sync.WaitGroup
	for i, one := range checks {
		wg.Go(func() { found[i] = one.run(ctx, edited) })
	}
	wg.Wait()
	lines := slices.Concat(found...)
	slices.Sort(lines)
	lines = slices.Compact(lines)
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "...")
	}
	return "Errors in files you just edited:\n" + strings.Join(lines, "\n")
}

// run answers the lines on an edited file. What the checker says of another one was there before, or
// is told when that one is edited.
func (c check) run(ctx context.Context, edited map[string]bool) []string {
	cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...)
	cmd.Dir = c.dir
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) || ctx.Err() != nil {
		return nil
	}
	var lines []string
	for line := range bytes.Lines(out) {
		text := strings.TrimSpace(string(line))
		m := place.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		path := m[1]
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.dir, path)
		}
		if edited[path] {
			lines = append(lines, path+strings.TrimPrefix(text, m[1]))
		}
	}
	return lines
}

// goChecks is one gopls for the files of each module.
func goChecks(files []string) []check {
	modules := map[string][]string{}
	for _, file := range files {
		if filepath.Ext(file) != ".go" {
			continue
		}
		if dir := above(filepath.Dir(file), "go.mod"); dir != "" {
			modules[dir] = append(modules[dir], file)
		}
	}
	var checks []check
	for dir, files := range modules {
		checks = append(checks, check{dir, append([]string{"gopls", "check", "-severity=error"}, files...)})
	}
	return checks
}

// typeScriptChecks is one tsc for each tsconfig*.json of a project: an Angular project has one for the
// app and one for its tests. A project without its packages is left out: every import would be an error.
func typeScriptChecks(files []string) []check {
	projects := map[string]bool{}
	for _, file := range files {
		if !slices.Contains([]string{".ts", ".tsx", ".mts", ".cts"}, filepath.Ext(file)) {
			continue
		}
		if dir := above(filepath.Dir(file), "tsconfig.json"); dir != "" && above(dir, "node_modules") != "" {
			projects[dir] = true
		}
	}
	var checks []check
	for dir := range projects {
		configs, _ := filepath.Glob(filepath.Join(dir, "tsconfig*.json"))
		for _, config := range configs {
			checks = append(checks, check{dir, []string{"tsc", "--noEmit", "--incremental", "false", "--pretty", "false", "-p", config}})
		}
	}
	return checks
}

// above is the closest folder from dir up that has name, or "".
func above(dir, name string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
