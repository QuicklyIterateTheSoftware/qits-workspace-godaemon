package daemonlog

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// message is where a logger method takes its message.
var message = map[string]int{
	"Debug": 0, "Info": 0, "Warn": 0, "Error": 0,
	"DebugContext": 1, "InfoContext": 1, "WarnContext": 1, "ErrorContext": 1,
}

// codes are the names of the Reason constants.
var codes = func() map[string]bool {
	file, err := parser.ParseFile(token.NewFileSet(), "vocabulary.go", nil, 0)
	if err != nil {
		panic(err)
	}
	return constants(file)
}()

// writers may use the process's own output: the logger's, and that of the programs it starts.
var writers = []string{"cmd/qits-workspace-daemon/main.go", "internal/commands/registry.go"}

func TestEveryLogCallKeepsTheRules(t *testing.T) {
	const root = "../.."
	packages := map[string]map[string]*ast.File{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(root, path)
		dir := filepath.Dir(name)
		if packages[dir] == nil {
			packages[dir] = map[string]*ast.File{}
		}
		packages[dir][filepath.ToSlash(name)] = file
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	calls, used := 0, map[string]bool{}
	for _, files := range packages {
		c := checkPackage(fset, files)
		calls += c.calls
		for key := range c.keys {
			used[key] = true
		}
		for _, problem := range c.problems {
			t.Error(problem)
		}
	}
	if calls < 100 {
		t.Fatalf("found only %d log calls: the test does not see them", calls)
	}
	for _, key := range slices.Concat(ExportedKeys, LocalKeys) {
		if !used[key] {
			t.Errorf("no log call uses the listed key %q", key)
		}
	}
	for _, key := range ExportedKeys {
		if slices.Contains(LocalKeys, key) {
			t.Errorf("%q is on both lists", key)
		}
	}
}

func TestTheRulesFindABreach(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"right":             {`logger.Warn(text+" b", "reason", daemonlog.GitFailed, "branch", v)`, ""},
		"right by variable": {`reason := daemonlog.GitFailed; logger.Warn("a", "reason", reason)`, ""},
		"right by function": {`logger.Warn("a", "reason", daemonlog.Because(nil, daemonlog.GitFailed))`, ""},
		"built message":     {`logger.Info("a " + v)`, "constant"},
		"helper":            {`func(msg string) { logger.Info(msg) }(v)`, "constant"},
		"method value":      {`f := logger.Warn; f(v)`, "passed on"},
		"level method":      {`logger.Log(nil, 0, v)`, "Debug, Info, Warn or Error"},
		"no reason":         {`logger.Error("a", "err", v)`, "no reason"},
		"free reason":       {`logger.Warn("a", "reason", v)`, "a code of daemonlog"},
		"no code":           {`logger.Warn("a", "reason", daemonlog.Panic(v))`, "a code of daemonlog"},
		"free variable":     {`reason := daemonlog.GitFailed; reason = v; logger.Warn("a", "reason", reason)`, "a code of daemonlog"},
		"unlisted key":      {`logger.Info("a", "prompt", v)`, "neither"},
		"built key":         {`logger.Info("a", v, v)`, "literal key"},
		"odd":               {`logger.Info("a", "branch")`, "pairs"},
		"spread":            {`logger.Info("a", rest...)`, "pairs"},
		"stdout":            {`fmt.Println(v)`, "past the log"},
		"stderr":            {`_ = os.Stderr`, "past the log"},
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "x.go", "package x\nconst text = \"a\"\nfunc f(v string, rest []any) {"+c.body+"}", 0)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(checkPackage(fset, map[string]*ast.File{"x.go": file}).problems, "\n")
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

type checker struct {
	fset     *token.FileSet
	consts   map[string]bool
	keys     map[string]bool
	calls    int
	problems []string
}

func checkPackage(fset *token.FileSet, files map[string]*ast.File) *checker {
	c := &checker{fset: fset, consts: map[string]bool{}, keys: map[string]bool{}}
	for _, file := range files {
		maps.Copy(c.consts, constants(file))
	}
	for name, file := range files {
		for _, decl := range file.Decls {
			c.checkDecl(decl, slices.Contains(writers, name))
		}
	}
	return c
}

// constants are the names of the package-level constants of file.
func constants(file *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, decl := range file.Decls {
		if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.CONST {
			for _, spec := range gen.Specs {
				for _, name := range spec.(*ast.ValueSpec).Names {
					names[name.Name] = true
				}
			}
		}
	}
	return names
}

func (c *checker) say(node ast.Node, format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf("%s: %s", c.fset.Position(node.Pos()), fmt.Sprintf(format, args...)))
}

func (c *checker) checkDecl(decl ast.Decl, writer bool) {
	called := map[ast.Expr]bool{}
	ast.Inspect(decl, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			called[n.Fun] = true
			if name, ok := n.Fun.(*ast.Ident); ok && (name.Name == "print" || name.Name == "println") {
				c.say(n, "writes past the log")
			}
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				c.checkCall(decl, n, sel)
			}
		case *ast.SelectorExpr:
			from, method := lastName(n.X), n.Sel.Name
			pkg, _ := n.X.(*ast.Ident)
			_, logs := message[method]
			switch {
			case logs && !called[n] && (method != "Error" || isLogger(from)):
				c.say(n, "a logger's method is passed on")
			case !writer && (from == "os" && (method == "Stdout" || method == "Stderr") ||
				from == "fmt" && strings.HasPrefix(method, "Print") || pkg != nil && pkg.Name == "log"):
				c.say(n, "writes past the log")
			}
		}
		return true
	})
}

func (c *checker) checkCall(decl ast.Decl, call *ast.CallExpr, sel *ast.SelectorExpr) {
	from, method := lastName(sel.X), sel.Sel.Name
	at, logs := message[method]
	if !logs {
		if isLogger(from) && slices.Contains([]string{"Log", "LogAttrs", "With", "WithGroup"}, method) {
			c.say(call, "log with Debug, Info, Warn or Error")
		}
		return
	}
	if from == "http" || len(call.Args) <= at { // http.Error, and err.Error()
		return
	}
	c.calls++
	if !c.constant(call.Args[at]) {
		c.say(call, "the message is no constant text")
	}
	pairs := call.Args[at+1:]
	if len(pairs)%2 != 0 || call.Ellipsis.IsValid() {
		c.say(call, "attributes must be written as pairs of key and value")
		return
	}
	reason := false
	for i := 0; i < len(pairs); i += 2 {
		lit, ok := pairs[i].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			c.say(call, "an attribute needs a literal key")
			continue
		}
		key, _ := strconv.Unquote(lit.Value)
		c.keys[key] = true
		if !slices.Contains(ExportedKeys, key) && !slices.Contains(LocalKeys, key) {
			c.say(call, "the key %q is neither in ExportedKeys nor in LocalKeys", key)
		}
		if key == "reason" {
			reason = true
			if !isReason(decl, pairs[i+1]) {
				c.say(call, "the reason must be a code of daemonlog")
			}
		}
	}
	if !reason && (strings.HasPrefix(method, "Warn") || strings.HasPrefix(method, "Error")) {
		c.say(call, "a warning or an error has no reason")
	}
}

func (c *checker) constant(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.BasicLit:
		return e.Kind == token.STRING
	case *ast.BinaryExpr:
		return c.constant(e.X) && c.constant(e.Y)
	case *ast.Ident:
		return c.consts[e.Name]
	}
	return false
}

// isReason: a code of daemonlog, a function that answers one, or a variable that only ever holds one.
func isReason(decl ast.Decl, expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		return lastName(e.X) == "daemonlog" && (e.Sel.Name == "Because" || codes[e.Sel.Name])
	case *ast.CallExpr:
		if name, ok := e.Fun.(*ast.Ident); ok {
			return name.Name == "gitReason"
		}
		return isReason(decl, e.Fun)
	case *ast.Ident:
		if codes[e.Name] { // in daemonlog itself
			return true
		}
		assigned, right := false, true
		ast.Inspect(decl, func(node ast.Node) bool {
			if a, ok := node.(*ast.AssignStmt); ok {
				for i, left := range a.Lhs {
					if name, ok := left.(*ast.Ident); ok && name.Name == e.Name {
						assigned = true
						right = right && len(a.Lhs) == len(a.Rhs) && isReason(decl, a.Rhs[i])
					}
				}
			}
			return true
		})
		return assigned && right
	}
	return false
}

func isLogger(name string) bool {
	return name == "slog" || strings.HasSuffix(strings.ToLower(name), "logger")
}

func lastName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.CallExpr:
		return lastName(e.Fun)
	}
	return ""
}
