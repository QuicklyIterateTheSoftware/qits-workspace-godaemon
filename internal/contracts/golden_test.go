package contracts_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

type goldenOp struct {
	OperationID string            `json:"operationId"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Query       map[string]any    `json:"query"`
	Headers     map[string]string `json:"headers"`
	Body        json.RawMessage   `json:"body"`
	BodyBase64  []byte            `json:"bodyBase64"` // a binary body, of ContentType
	ContentType string            `json:"contentType"`
	Status      int               `json:"status"`
	File        *string           `json:"file"`
	Frozen      struct {
		IDs            []string `json:"ids"`
		Instants       []string `json:"instants"`
		Strings        []string `json:"strings"`
		Numbers        []string `json:"numbers"`
		ListFilteredTo *string  `json:"listFilteredTo"`
	} `json:"frozen"`
}

// TestGoldenMasters replays every interaction in golden-masters/index.json
// (13 workspace states + 7 project states = 20 states) against the dual-mode
// HTTP front and verifies status code and frozen JSON body parity.
func TestGoldenMasters(t *testing.T) {
	root := contracts.RepositoryRoot(".")
	decl, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	if decl.GoldenMasters == "" {
		t.Fatal(".config/qits/release.yml declares no contracts.golden-masters")
	}
	dir := filepath.Join(root, decl.GoldenMasters)
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name       string            `json:"name"`
			Slug       string            `json:"slug"`
			Params     map[string]string `json:"params"`
			Operations []goldenOp        `json:"operations"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}

	f := newDualFront(t)
	named := map[string]bool{"index.json": true}
	n := 0
	for _, state := range index.States {
		for _, op := range state.Operations {
			n++
			if op.File != nil {
				named[*op.File] = true
			}
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				params, literals, err := f.setUp(t, state.Name)
				if err != nil {
					t.Fatal(err)
				}
				replayGolden(t, f, dir, state.Name, params, literals, op)
			})
		}
	}
	if n == 0 {
		t.Fatal("the index records no interaction")
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if !named[filepath.ToSlash(rel)] {
			t.Errorf("%s is a golden master no interaction of the index records", rel)
		}
		return nil
	})
	t.Logf("%d recorded interactions replayed across %d states", n, len(index.States))
}

var templateParam = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)

func replayGolden(t *testing.T, f *dualFront, dir, state string, params, literals map[string]string, op goldenOp) {
	t.Helper()
	expand := func(s string) string {
		return templateParam.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := params[m[1:len(m)-1]]
			if !ok {
				t.Fatalf("%s names %s, which state %q does not return", s, m, state)
			}
			return v
		})
	}
	target := f.url + expand(op.Path)
	if len(op.Query) > 0 {
		q := url.Values{}
		keys := make([]string, 0, len(op.Query))
		for k := range op.Query {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, name := range keys {
			v := op.Query[name]
			switch tv := v.(type) {
			case []any:
				for _, e := range tv {
					q.Add(name, expand(fmt.Sprint(e)))
				}
			default:
				q.Add(name, expand(fmt.Sprint(tv)))
			}
		}
		target += "?" + q.Encode()
	}

	var body io.Reader
	if len(op.Body) > 0 && string(op.Body) != "null" {
		body = strings.NewReader(expand(string(op.Body)))
	}
	if op.BodyBase64 != nil {
		body = bytes.NewReader(op.BodyBase64)
	}
	req, err := http.NewRequestWithContext(t.Context(), op.Method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if op.ContentType != "" {
		req.Header.Set("Content-Type", op.ContentType)
	}
	if isProjectState(state) {
		req.Header.Set("Authorization", "Bearer "+pjAPIToken)
	} else {
		req.Header.Set("Authorization", "Bearer "+wsToken)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(res.Body)
	res.Body.Close()

	if res.StatusCode != op.Status {
		t.Fatalf("%s %s in state %q answered %d, golden master records %d: %s",
			op.Method, op.Path, state, res.StatusCode, op.Status, answer)
	}
	if op.File == nil {
		if len(bytes.TrimSpace(answer)) != 0 {
			t.Fatalf("%s answered a body the golden master records none of: %s", op.OperationID, answer)
		}
		return
	}
	committed, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(*op.File)))
	if err != nil {
		t.Fatal(err)
	}

	got := decodeOrdered(t, answer)
	want := decodeOrdered(t, committed)

	if op.Frozen.ListFilteredTo != nil {
		got = filterTo(t, got, *op.Frozen.ListFilteredTo, params)
	}

	if isProjectState(state) {
		// Project golden masters only freeze interactions that have non-empty frozen lists.
		if len(op.Frozen.IDs) > 0 || len(op.Frozen.Instants) > 0 || len(op.Frozen.Strings) > 0 {
			pf := newProjectFreezer()
			pf.seed(params)
			got = pf.freeze(got)
		}
	} else {
		// Workspace golden masters run through workspace Freezer seeded with state params
		// so param IDs (commandId) take 0100 before response-only IDs (sessionId -> 0101).
		wf := newWorkspaceFreezer(literals)
		wf.freezeParams(params)
		got = wf.freeze(got)
	}

	for _, p := range op.Frozen.Numbers {
		got, want = markAt(got, segments(p), "<frozen-number>"), markAt(want, segments(p), "<frozen-number>")
	}

	if g, w := renderOrdered(got), renderOrdered(want); g != w {
		t.Fatalf("%s in state %q answered:\n%s\ngolden master %s records:\n%s",
			op.OperationID, state, g, *op.File, w)
	}
}

// --- Ordered JSON helpers (preserving key order) ---

type orderedObj struct {
	keys []string
	vals map[string]any
}

func decodeOrdered(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeOrderedVal(dec)
	if err != nil {
		t.Fatalf("invalid JSON (%v): %s", err, raw)
	}
	return v
}

func decodeOrderedVal(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); ok {
		if d == '[' {
			list := []any{}
			for dec.More() {
				v, err := decodeOrderedVal(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			_, err := dec.Token()
			return list, err
		}
		o := &orderedObj{vals: map[string]any{}}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := decodeOrderedVal(dec)
			if err != nil {
				return nil, err
			}
			ks := k.(string)
			o.keys = append(o.keys, ks)
			o.vals[ks] = v
		}
		_, err := dec.Token()
		return o, err
	}
	return tok, nil
}

func renderOrdered(v any) string {
	var b strings.Builder
	var walk func(v any, indent string)
	walk = func(v any, indent string) {
		switch t := v.(type) {
		case *orderedObj:
			if len(t.keys) == 0 {
				b.WriteString("{}")
				return
			}
			b.WriteString("{\n")
			for i, k := range t.keys {
				kb, _ := json.Marshal(k)
				b.WriteString(indent + "  " + string(kb) + ": ")
				walk(t.vals[k], indent+"  ")
				if i < len(t.keys)-1 {
					b.WriteString(",")
				}
				b.WriteString("\n")
			}
			b.WriteString(indent + "}")
		case []any:
			if len(t) == 0 {
				b.WriteString("[]")
				return
			}
			b.WriteString("[\n")
			for i, e := range t {
				b.WriteString(indent + "  ")
				walk(e, indent+"  ")
				if i < len(t)-1 {
					b.WriteString(",")
				}
				b.WriteString("\n")
			}
			b.WriteString(indent + "]")
		default:
			raw, _ := json.Marshal(t)
			b.Write(raw)
		}
	}
	walk(v, "")
	return b.String()
}

// --- Freezers matching Java's two Freezer implementations ---

var (
	uuidRe       = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	fullUUIDRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	frozenUUIDRe = regexp.MustCompile(`^00000000-0000-4000-8000-[0-9a-f]{12}$`)
	instantRe    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)
	commitHashRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// workspaceFreezer mirrors qits-workspace-daemon's Freezer.java.
type workspaceFreezer struct {
	literals map[string]string
	ids      map[string]string
	hashes   map[string]string
}

func newWorkspaceFreezer(literals map[string]string) *workspaceFreezer {
	return &workspaceFreezer{
		literals: literals,
		ids:      map[string]string{},
		hashes:   map[string]string{},
	}
}

func (f *workspaceFreezer) freeze(v any) any {
	switch t := v.(type) {
	case string:
		if instantRe.MatchString(t) {
			return "2026-01-01T00:00:00Z"
		}
		if fullUUIDRe.MatchString(t) {
			return f.freezeIDs(t)
		}
		if commitHashRe.MatchString(t) {
			if lit, ok := f.literals[t]; ok {
				return lit
			}
			if h, ok := f.hashes[t]; ok {
				return h
			}
			h := fmt.Sprintf("%040x", 0x100+len(f.hashes))
			f.hashes[t] = h
			return h
		}
		out := f.freezeIDs(t)
		keys := make([]string, 0, len(f.literals))
		for k := range f.literals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = strings.ReplaceAll(out, k, f.literals[k])
		}
		return out
	case []any:
		for i := range t {
			t[i] = f.freeze(t[i])
		}
	case *orderedObj:
		for _, k := range t.keys {
			t.vals[k] = f.freeze(t.vals[k])
		}
	}
	return v
}

func (f *workspaceFreezer) freezeParams(params map[string]string) {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		f.freezeIDs(params[k])
	}
}

func (f *workspaceFreezer) freezeIDs(s string) string {
	return uuidRe.ReplaceAllStringFunc(s, func(orig string) string {
		orig = strings.ToLower(orig)
		if frozenUUIDRe.MatchString(orig) {
			return orig
		}
		if got, ok := f.ids[orig]; ok {
			return got
		}
		got := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x100+len(f.ids))
		f.ids[orig] = got
		return got
	})
}

// projectFreezer mirrors qits-projects-daemon's Freezer.java.
type projectFreezer struct {
	ids     map[string]string
	highest int
}

func newProjectFreezer() *projectFreezer {
	return &projectFreezer{ids: map[string]string{}}
}

func (f *projectFreezer) seed(params map[string]string) {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// First pin frozen-shaped UUIDs (matching Java Freezer.seed(params, params)).
	for _, k := range keys {
		for _, m := range uuidRe.FindAllString(params[k], -1) {
			orig := strings.ToLower(m)
			if frozenUUIDRe.MatchString(orig) {
				n, err := strconv.ParseInt(orig[len(orig)-12:], 16, 64)
				if err == nil && n > 0 {
					f.ids[orig] = orig
					if int(n) > f.highest {
						f.highest = int(n)
					}
				}
			}
		}
	}
	for _, k := range keys {
		f.freezeIDs(params[k])
	}
}

func (f *projectFreezer) freeze(v any) any {
	switch t := v.(type) {
	case string:
		if instantRe.MatchString(t) {
			return "2026-01-01T00:00:00Z"
		}
		return f.freezeIDs(t)
	case []any:
		for i := range t {
			t[i] = f.freeze(t[i])
		}
	case *orderedObj:
		for _, k := range t.keys {
			t.vals[k] = f.freeze(t.vals[k])
		}
	}
	return v
}

func (f *projectFreezer) freezeIDs(s string) string {
	return uuidRe.ReplaceAllStringFunc(s, func(orig string) string {
		orig = strings.ToLower(orig)
		if got, ok := f.ids[orig]; ok {
			return got
		}
		f.highest++
		got := fmt.Sprintf("00000000-0000-4000-8000-%012x", f.highest)
		f.ids[orig] = got
		return got
	})
}

func segments(path string) []string {
	var out []string
	for _, part := range strings.Split(strings.TrimPrefix(path, "$."), ".") {
		name, rest, _ := strings.Cut(part, "[")
		if name != "" {
			out = append(out, name)
		}
		for rest != "" {
			out = append(out, "*")
			_, rest, _ = strings.Cut(rest, "[")
		}
	}
	return out
}

func markAt(v any, path []string, marker string) any {
	if len(path) == 0 {
		if v == nil {
			return nil
		}
		return marker
	}
	if path[0] == "*" {
		if list, ok := v.([]any); ok {
			for i := range list {
				list[i] = markAt(list[i], path[1:], marker)
			}
		}
		return v
	}
	if o, ok := v.(*orderedObj); ok {
		if child, ok := o.vals[path[0]]; ok {
			o.vals[path[0]] = markAt(child, path[1:], marker)
		}
	}
	return v
}

func filterTo(t *testing.T, v any, path string, params map[string]string) any {
	t.Helper()
	keys := segments(path)
	node := v
	for _, k := range keys[:len(keys)-1] {
		o, ok := node.(*orderedObj)
		if !ok {
			t.Fatalf("listFilteredTo %s leads to no array", path)
		}
		node = o.vals[k]
	}
	o, ok := node.(*orderedObj)
	if !ok {
		t.Fatalf("listFilteredTo %s leads to no array", path)
	}
	list, _ := o.vals[keys[len(keys)-1]].([]any)
	values := make([]string, 0, len(params))
	for _, p := range params {
		if p != "" {
			values = append(values, p)
		}
	}
	sort.Strings(values)
	kept := []any{}
	for _, e := range list {
		raw := renderOrdered(e)
		for _, p := range values {
			if strings.Contains(raw, p) {
				kept = append(kept, e)
				break
			}
		}
	}
	o.vals[keys[len(keys)-1]] = kept
	return v
}
