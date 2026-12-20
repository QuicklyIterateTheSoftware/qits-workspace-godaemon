package detection

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// Descriptor defines a project-root-relative framework kind.
type Descriptor interface {
	ID() string
	Label() string
	DetectRoots(paths []string) []string
	FrameworkGlobs() []string
	IsTestPath(rel string) bool
	TestCandidates(rel string) []string
	SourceCandidates(relTest string) []string
}

// DetectedProject pairs a workspace-relative root ("" for repo root) with its Descriptor.
type DetectedProject struct {
	Root       string
	Descriptor Descriptor
}

// LinkedFile represents one file in a viewer linked group ("code" or "test").
type LinkedFile struct {
	Role string
	Path string
}

var (
	javaSourceRe = regexp.MustCompile(`^src/main/java/(.*/)?([^/]+)\.java$`)
	javaTestRe   = regexp.MustCompile(`^src/test/java/(.*/)?([^/]+?)(Test|IT)\.java$`)
	viteMarkers  = []string{"vite.config.ts", "vite.config.mts", "vite.config.js", "vite.config.mjs"}
)

type javaQuarkusDescriptor struct{}

func (javaQuarkusDescriptor) ID() string    { return "java-quarkus" }
func (javaQuarkusDescriptor) Label() string { return "Java / Maven" }
func (javaQuarkusDescriptor) DetectRoots(paths []string) []string {
	return markerRoots(paths, "pom.xml")
}
func (javaQuarkusDescriptor) FrameworkGlobs() []string {
	return []string{"pom.xml", "**/*.java", "src/main/resources/**", "src/test/resources/**"}
}
func (javaQuarkusDescriptor) IsTestPath(rel string) bool {
	return javaTestRe.MatchString(rel)
}
func (javaQuarkusDescriptor) TestCandidates(rel string) []string {
	m := javaSourceRe.FindStringSubmatch(rel)
	if m == nil {
		return nil
	}
	pkg := m[1]
	words := camelWords(m[2])
	n := 2
	if len(words) < n {
		n = len(words)
	}
	prefix := strings.Join(words[:n], "")
	return []string{
		"src/test/java/" + pkg + prefix + "*Test.java",
		"src/test/java/" + pkg + prefix + "*IT.java",
	}
}
func (javaQuarkusDescriptor) SourceCandidates(relTest string) []string {
	m := javaTestRe.FindStringSubmatch(relTest)
	if m == nil {
		return nil
	}
	pkg := m[1]
	prefixes := camelPrefixes(m[2])
	candidates := make([]string, 0, len(prefixes)*2)
	for _, cp := range prefixes {
		candidates = append(candidates, "src/main/java/"+pkg+cp.prefix+".java")
		if cp.words >= 2 {
			candidates = append(candidates, "src/main/java/"+pkg+cp.prefix+"[A-Z]*.java")
		}
	}
	return candidates
}

type tsAngularDescriptor struct{}

func (tsAngularDescriptor) ID() string    { return "ts-angular" }
func (tsAngularDescriptor) Label() string { return "TypeScript / Angular" }
func (tsAngularDescriptor) DetectRoots(paths []string) []string {
	return markerRoots(paths, "angular.json")
}
func (tsAngularDescriptor) FrameworkGlobs() []string {
	return []string{"package.json", "angular.json", "tsconfig*.json", "src/**", "public/**"}
}
func (tsAngularDescriptor) IsTestPath(rel string) bool {
	return strings.HasSuffix(rel, ".spec.ts")
}
func (tsAngularDescriptor) TestCandidates(rel string) []string {
	if strings.HasSuffix(rel, ".spec.ts") || !strings.HasSuffix(rel, ".ts") {
		return nil
	}
	return []string{rel[:len(rel)-3] + ".spec.ts"}
}
func (tsAngularDescriptor) SourceCandidates(relTest string) []string {
	if !strings.HasSuffix(relTest, ".spec.ts") {
		return nil
	}
	return []string{relTest[:len(relTest)-len(".spec.ts")] + ".ts"}
}

type tsLitDescriptor struct{}

func (tsLitDescriptor) ID() string    { return "ts-lit" }
func (tsLitDescriptor) Label() string { return "TypeScript / Lit" }
func (tsLitDescriptor) DetectRoots(paths []string) []string {
	angular := make(map[string]struct{})
	for _, r := range markerRoots(paths, "angular.json") {
		angular[r] = struct{}{}
	}
	rootSet := make(map[string]struct{})
	for _, marker := range viteMarkers {
		for _, r := range markerRoots(paths, marker) {
			if _, isAng := angular[r]; !isAng {
				rootSet[r] = struct{}{}
			}
		}
	}
	roots := make([]string, 0, len(rootSet))
	for r := range rootSet {
		roots = append(roots, r)
	}
	slices.Sort(roots)
	return roots
}
func (tsLitDescriptor) FrameworkGlobs() []string {
	return []string{
		"package.json",
		"vite.config.*",
		"vitest.config.*",
		"tsconfig*.json",
		"index.html",
		"src/**",
		"public/**",
	}
}
func (tsLitDescriptor) IsTestPath(rel string) bool {
	return strings.HasSuffix(rel, ".test.ts")
}
func (tsLitDescriptor) TestCandidates(rel string) []string {
	if strings.HasSuffix(rel, ".test.ts") || strings.HasSuffix(rel, ".spec.ts") || !strings.HasSuffix(rel, ".ts") {
		return nil
	}
	return []string{rel[:len(rel)-3] + ".test.ts"}
}
func (tsLitDescriptor) SourceCandidates(relTest string) []string {
	if !strings.HasSuffix(relTest, ".test.ts") {
		return nil
	}
	return []string{relTest[:len(relTest)-len(".test.ts")] + ".ts"}
}

type docsDescriptor struct{}

func (docsDescriptor) ID() string                            { return "docs" }
func (docsDescriptor) Label() string                         { return "Docs" }
func (docsDescriptor) DetectRoots(paths []string) []string   { return docsRoots(paths) }
func (docsDescriptor) FrameworkGlobs() []string              { return []string{"**"} }
func (docsDescriptor) IsTestPath(string) bool                { return false }
func (docsDescriptor) TestCandidates(string) []string        { return nil }
func (docsDescriptor) SourceCandidates(string) []string      { return nil }

var descriptors = []Descriptor{
	javaQuarkusDescriptor{},
	tsAngularDescriptor{},
	tsLitDescriptor{},
	docsDescriptor{},
}

// Descriptors returns the shipped framework descriptors in registry order.
func Descriptors() []Descriptor {
	out := make([]Descriptor, len(descriptors))
	copy(out, descriptors)
	return out
}

// DescriptorByID returns the descriptor matching id, or nil if unknown.
func DescriptorByID(id string) Descriptor {
	for _, d := range descriptors {
		if d.ID() == id {
			return d
		}
	}
	return nil
}

// Detect detects every project of every registered framework kind from paths alone.
func Detect(paths []string) []DetectedProject {
	projects := make([]DetectedProject, 0)
	for _, d := range descriptors {
		for _, root := range d.DetectRoots(paths) {
			projects = append(projects, DetectedProject{Root: root, Descriptor: d})
		}
	}
	return projects
}

// OwningProject returns the project with the deepest root prefixing path, or nil if none matches.
func OwningProject(path string, projects []DetectedProject) *DetectedProject {
	var best *DetectedProject
	for i := range projects {
		proj := &projects[i]
		if rootPrefixes(proj.Root, path) && (best == nil || len(proj.Root) > len(best.Root)) {
			best = proj
		}
	}
	return best
}

// MemberPaths returns the subset of allPaths matching project's framework globs scoped to project.Root.
func MemberPaths(project DetectedProject, allPaths []string) []string {
	globs := project.Descriptor.FrameworkGlobs()
	res := make([]*regexp.Regexp, 0, len(globs))
	for _, g := range globs {
		res = append(res, gitignoreGlobToRegExp(scoped(project.Root, g), true))
	}
	members := make([]string, 0)
	for _, p := range allPaths {
		for _, re := range res {
			if re.MatchString(p) {
				members = append(members, p)
				break
			}
		}
	}
	return members
}

// LinkedTestsOf returns existing test files owned by the source path, sorted closest first.
func LinkedTestsOf(path string, projects []DetectedProject, allPaths []string) []string {
	proj := OwningProject(path, projects)
	if proj == nil {
		return []string{}
	}
	rel := relOf(proj.Root, path)
	if proj.Descriptor.IsTestPath(rel) {
		return []string{}
	}
	globs := proj.Descriptor.TestCandidates(rel)
	if len(globs) == 0 {
		return []string{}
	}
	res := make([]*regexp.Regexp, 0, len(globs))
	for _, g := range globs {
		res = append(res, gitignoreGlobToRegExp(scoped(proj.Root, g), true))
	}
	existing := make(map[string]struct{}, len(allPaths))
	for _, p := range allPaths {
		existing[p] = struct{}{}
	}
	tests := make([]string, 0)
	for _, p := range allPaths {
		if p == path {
			continue
		}
		matched := false
		for _, re := range res {
			if re.MatchString(p) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if owner, ok := ownerSource(p, proj.Descriptor, proj.Root, allPaths, existing); ok && owner == path {
			tests = append(tests, p)
		}
	}
	slices.SortFunc(tests, compareByClosest)
	return tests
}

// LinkedSourcesOf returns the owning source file of a test path (as a 1-element slice), or empty.
func LinkedSourcesOf(path string, projects []DetectedProject, allPaths []string) []string {
	proj := OwningProject(path, projects)
	if proj == nil {
		return []string{}
	}
	existing := make(map[string]struct{}, len(allPaths))
	for _, p := range allPaths {
		existing[p] = struct{}{}
	}
	owner, ok := ownerSource(path, proj.Descriptor, proj.Root, allPaths, existing)
	if !ok {
		return []string{}
	}
	return []string{owner}
}

// ResolveLinkedGroup returns the viewer linked group for an opened file, or empty if unlinked.
func ResolveLinkedGroup(path string, projects []DetectedProject, allPaths []string) []LinkedFile {
	tests := LinkedTestsOf(path, projects, allPaths)
	if len(tests) > 0 {
		group := make([]LinkedFile, 0, 1+len(tests))
		group = append(group, LinkedFile{Role: "code", Path: path})
		for _, t := range tests {
			group = append(group, LinkedFile{Role: "test", Path: t})
		}
		return group
	}
	sources := LinkedSourcesOf(path, projects, allPaths)
	if len(sources) > 0 {
		source := sources[0]
		srcTests := LinkedTestsOf(source, projects, allPaths)
		group := make([]LinkedFile, 0, 1+len(srcTests))
		group = append(group, LinkedFile{Role: "code", Path: source})
		for _, t := range srcTests {
			group = append(group, LinkedFile{Role: "test", Path: t})
		}
		return group
	}
	return []LinkedFile{}
}

func markerRoots(paths []string, marker string) []string {
	rootSet := make(map[string]struct{})
	for _, p := range paths {
		if basename(p) == marker {
			slash := strings.LastIndexByte(p, '/')
			if slash == -1 {
				rootSet[""] = struct{}{}
			} else {
				rootSet[p[:slash]] = struct{}{}
			}
		}
	}
	roots := make([]string, 0, len(rootSet))
	for r := range rootSet {
		roots = append(roots, r)
	}
	slices.Sort(roots)
	return roots
}

func docsRoots(paths []string) []string {
	candSet := make(map[string]struct{})
	for _, p := range paths {
		parts := strings.Split(p, "/")
		for i := 0; i < len(parts)-1; i++ {
			if parts[i] == "docs" {
				candSet[strings.Join(parts[:i+1], "/")] = struct{}{}
			}
		}
	}
	candidates := make([]string, 0, len(candSet))
	for c := range candSet {
		candidates = append(candidates, c)
	}
	slices.Sort(candidates)

	roots := make([]string, 0)
	for _, root := range candidates {
		prefix := root + "/"
		hasMD := false
		for _, p := range paths {
			if strings.HasPrefix(p, prefix) && strings.HasSuffix(strings.ToLower(basename(p)), ".md") {
				hasMD = true
				break
			}
		}
		if hasMD {
			roots = append(roots, root)
		}
	}
	return roots
}

func rootPrefixes(root, path string) bool {
	return root == "" || path == root || strings.HasPrefix(path, root+"/")
}

func relOf(root, path string) string {
	if root == "" {
		return path
	}
	return path[len(root)+1:]
}

func scoped(root, glob string) string {
	if root == "" {
		return glob
	}
	return root + "/" + glob
}

func compareByClosest(a, b string) int {
	if c := cmp.Compare(len(basename(a)), len(basename(b))); c != 0 {
		return c
	}
	return cmp.Compare(a, b)
}

func ownerSource(path string, descriptor Descriptor, root string, allPaths []string, existing map[string]struct{}) (string, bool) {
	rel := relOf(root, path)
	if !descriptor.IsTestPath(rel) {
		return "", false
	}
	for _, candidate := range descriptor.SourceCandidates(rel) {
		full := scoped(root, candidate)
		if strings.ContainsRune(full, '*') {
			re := gitignoreGlobToRegExp(full, true)
			var matches []string
			seen := make(map[string]struct{})
			for _, p := range allPaths {
				if p == path {
					continue
				}
				if _, dup := seen[p]; dup {
					continue
				}
				seen[p] = struct{}{}
				if re.MatchString(p) {
					matches = append(matches, p)
				}
			}
			if len(matches) == 1 {
				return matches[0], true
			}
		} else if full != path {
			if _, ok := existing[full]; ok {
				return full, true
			}
		}
	}
	return "", false
}

type camelPrefix struct {
	prefix string
	words  int
}

// camelWords matches Java's Pattern("[A-Z][a-z0-9]*|[A-Z]+(?![a-z])").
// Because alternation in Java is ordered and eager, the first branch always succeeds
// at any uppercase ASCII letter, so the two expressions are identical in behavior.
func camelWords(base string) []string {
	var words []string
	for i := 0; i < len(base); {
		c := base[i]
		if c >= 'A' && c <= 'Z' {
			start := i
			i++
			for i < len(base) && ((base[i] >= 'a' && base[i] <= 'z') || (base[i] >= '0' && base[i] <= '9')) {
				i++
			}
			words = append(words, base[start:i])
		} else {
			i++
		}
	}
	if len(words) == 0 {
		return []string{base}
	}
	return words
}

func camelPrefixes(base string) []camelPrefix {
	words := camelWords(base)
	prefixes := make([]camelPrefix, len(words))
	var acc strings.Builder
	for i, w := range words {
		acc.WriteString(w)
		prefixes[len(words)-1-i] = camelPrefix{prefix: acc.String(), words: i + 1}
	}
	return prefixes
}

func basename(path string) string {
	slash := strings.LastIndexByte(path, '/')
	if slash == -1 {
		return path
	}
	return path[slash+1:]
}

func charAt(s string, i int) byte {
	if i >= 0 && i < len(s) {
		return s[i]
	}
	return 0
}

func isRegexMeta(c byte) bool {
	switch c {
	case '.', '+', '^', '$', '{', '}', '(', ')', '|', '[', ']', '\\':
		return true
	default:
		return false
	}
}

// gitignoreGlobToRegExp is a char-by-char port of FrameworkDetection.gitignoreGlobToRegExp.
func gitignoreGlobToRegExp(glob string, sensitive bool) *regexp.Regexp {
	var re strings.Builder
	if !sensitive {
		re.WriteString("(?i)")
	}
	re.WriteByte('^')
	for i := 0; i < len(glob); i++ {
		c := glob[i]
		switch c {
		case '*':
			if charAt(glob, i+1) == '*' {
				i++
				if charAt(glob, i+1) == '/' {
					i++
					re.WriteString("(?:.*/)?")
				} else {
					re.WriteString(".*")
				}
			} else {
				re.WriteString("[^/]*")
			}
		case '?':
			re.WriteString("[^/]")
		case '[':
			j := i + 1
			var cls strings.Builder
			cls.WriteByte('[')
			if charAt(glob, j) == '!' {
				cls.WriteByte('^')
				j++
			}
			if charAt(glob, j) == ']' {
				cls.WriteString(`\]`)
				j++
			}
			for j < len(glob) && glob[j] != ']' {
				cc := glob[j]
				if cc == '\\' || cc == '^' {
					cls.WriteByte('\\')
				}
				cls.WriteByte(cc)
				j++
			}
			if j >= len(glob) {
				re.WriteString(`\[`)
			} else {
				cls.WriteByte(']')
				re.WriteString(cls.String())
				i = j
			}
		default:
			if isRegexMeta(c) {
				re.WriteByte('\\')
			}
			re.WriteByte(c)
		}
	}
	re.WriteByte('$')
	return regexp.MustCompile(re.String())
}
