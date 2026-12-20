package detection_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
)

func shape(projects []detection.DetectedProject) []string {
	out := make([]string, len(projects))
	for i, p := range projects {
		out[i] = p.Descriptor.ID() + "@" + p.Root
	}
	slices.Sort(out)
	return out
}

func sortedCopy(vals []string) []string {
	cp := make([]string, len(vals))
	copy(cp, vals)
	slices.Sort(cp)
	return cp
}

func TestDetectsNestedJavaAndAngular(t *testing.T) {
	paths := []string{
		"pom.xml",
		"domain/pom.xml",
		"service/pom.xml",
		"service/src/main/webui/angular.json",
		"service/src/main/webui/package.json",
		"service/src/main/webui/src/app/x.ts",
		"README.md",
	}
	got := shape(detection.Detect(paths))
	want := []string{
		"java-quarkus@",
		"java-quarkus@domain",
		"java-quarkus@service",
		"ts-angular@service/src/main/webui",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDoesNotDetectAngularFromPackageJsonAlone(t *testing.T) {
	if got := detection.Detect([]string{"pkg/package.json", "pkg/src/index.ts"}); len(got) != 0 {
		t.Fatalf("expected empty detection, got %v", got)
	}
}

func TestDetectsDocsDirsWithMarkdown(t *testing.T) {
	if got := shape(detection.Detect([]string{"docs/notes.txt"})); len(got) != 0 {
		t.Fatalf("expected no docs root without markdown, got %v", got)
	}
	got := shape(detection.Detect([]string{"docs/plan.md", "service/docs/guide.md"}))
	want := []string{"docs@docs", "docs@service/docs"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestOwningProjectDeepestRootWins(t *testing.T) {
	projects := detection.Detect([]string{
		"pom.xml",
		"service/pom.xml",
		"service/src/main/webui/angular.json",
		"docs/plan.md",
	})
	if o := detection.OwningProject("service/src/main/webui/src/app/x.ts", projects); o == nil || o.Descriptor.ID() != "ts-angular" {
		t.Fatalf("unexpected angular owner: %+v", o)
	}
	if o := detection.OwningProject("service/src/main/java/Foo.java", projects); o == nil || o.Root != "service" || o.Descriptor.ID() != "java-quarkus" {
		t.Fatalf("unexpected java owner: %+v", o)
	}
	if o := detection.OwningProject("pom.xml", projects); o == nil || o.Root != "" {
		t.Fatalf("unexpected root owner: %+v", o)
	}
	if o := detection.OwningProject("docs/plan.md", projects); o == nil || o.Descriptor.ID() != "docs" {
		t.Fatalf("unexpected docs owner: %+v", o)
	}
	if o := detection.OwningProject("x.ts", nil); o != nil {
		t.Fatalf("expected nil owner, got %+v", o)
	}
}

func TestMemberPathsAngularAndJava(t *testing.T) {
	root := "service/src/main/webui"
	paths := []string{
		root + "/package.json",
		root + "/angular.json",
		root + "/tsconfig.json",
		root + "/tsconfig.app.json",
		root + "/src/app/x.ts",
		root + "/public/favicon.ico",
		root + "/README.md",
		"pom.xml",
	}
	var angular detection.DetectedProject
	for _, p := range detection.Detect(paths) {
		if p.Descriptor.ID() == "ts-angular" {
			angular = p
		}
	}
	got := sortedCopy(detection.MemberPaths(angular, paths))
	want := []string{
		root + "/angular.json",
		root + "/package.json",
		root + "/public/favicon.ico",
		root + "/src/app/x.ts",
		root + "/tsconfig.app.json",
		root + "/tsconfig.json",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("angular members = %v, want %v", got, want)
	}

	jPaths := []string{
		"pom.xml",
		"src/main/java/com/App.java",
		"src/test/java/com/AppTest.java",
		"src/main/resources/application.properties",
		"src/test/resources/fixture.txt",
		"README.md",
	}
	java := detection.Detect(jPaths)[0]
	gotJ := sortedCopy(detection.MemberPaths(java, jPaths))
	wantJ := []string{
		"pom.xml",
		"src/main/java/com/App.java",
		"src/main/resources/application.properties",
		"src/test/java/com/AppTest.java",
		"src/test/resources/fixture.txt",
	}
	if !slices.Equal(gotJ, wantJ) {
		t.Fatalf("java members = %v, want %v", gotJ, wantJ)
	}
}

func TestLinkedTestsAndSourcesBasicsAndQualifiedNames(t *testing.T) {
	paths := []string{
		"pom.xml",
		"src/main/java/com/App.java",
		"src/test/java/com/AppTest.java",
		"src/test/java/com/OrphanTest.java",
		"w/angular.json",
		"w/src/foo.ts",
		"w/src/foo.spec.ts",
	}
	proj := detection.Detect(paths)

	if got := detection.LinkedTestsOf("src/main/java/com/App.java", proj, paths); !slices.Equal(got, []string{"src/test/java/com/AppTest.java"}) {
		t.Fatalf("java tests = %v", got)
	}
	if got := detection.LinkedTestsOf("w/src/foo.ts", proj, paths); !slices.Equal(got, []string{"w/src/foo.spec.ts"}) {
		t.Fatalf("angular tests = %v", got)
	}
	if got := detection.LinkedTestsOf("src/test/java/com/AppTest.java", proj, paths); len(got) != 0 {
		t.Fatalf("test should not link tests: %v", got)
	}
	if got := detection.LinkedSourcesOf("w/src/foo.spec.ts", proj, paths); !slices.Equal(got, []string{"w/src/foo.ts"}) {
		t.Fatalf("angular sources = %v", got)
	}
	if got := detection.LinkedSourcesOf("src/test/java/com/AppTest.java", proj, paths); !slices.Equal(got, []string{"src/main/java/com/App.java"}) {
		t.Fatalf("java sources = %v", got)
	}
	if got := detection.LinkedSourcesOf("src/test/java/com/OrphanTest.java", proj, paths); len(got) != 0 {
		t.Fatalf("orphan should have no source: %v", got)
	}

	// Qualified test names and most-specific ownership.
	qp := []string{
		"pom.xml",
		"src/main/java/com/TheFile.java",
		"src/main/java/com/TheFileSpecialCase.java",
		"src/test/java/com/TheFileTest.java",
		"src/test/java/com/TheFileSpecialCaseTest.java",
		"src/test/java/com/TheFileRecordingIT.java",
	}
	qproj := detection.Detect(qp)
	if got := detection.LinkedSourcesOf("src/test/java/com/TheFileSpecialCaseTest.java", qproj, qp); !slices.Equal(got, []string{"src/main/java/com/TheFileSpecialCase.java"}) {
		t.Fatalf("special case owner = %v", got)
	}
	if got := sortedCopy(detection.LinkedTestsOf("src/main/java/com/TheFile.java", qproj, qp)); !slices.Equal(got, []string{"src/test/java/com/TheFileRecordingIT.java", "src/test/java/com/TheFileTest.java"}) {
		t.Fatalf("TheFile tests = %v", got)
	}
}

func TestFuzzyJavaTestFolding(t *testing.T) {
	const src = "src/main/java/com"
	const tst = "src/test/java/com"

	// Unambiguous single-source extension match.
	p1 := []string{"pom.xml", src + "/OtelProxyResource.java", tst + "/OtelProxyResourceTest.java", tst + "/OtelProxyUnreachableTest.java"}
	proj1 := detection.Detect(p1)
	if got := detection.LinkedSourcesOf(tst+"/OtelProxyUnreachableTest.java", proj1, p1); !slices.Equal(got, []string{src + "/OtelProxyResource.java"}) {
		t.Fatalf("fuzzy owner = %v", got)
	}
	gSrc := detection.ResolveLinkedGroup(src+"/OtelProxyResource.java", proj1, p1)
	gTst := detection.ResolveLinkedGroup(tst+"/OtelProxyUnreachableTest.java", proj1, p1)
	if !slices.Equal(gSrc, gTst) || len(gSrc) != 3 || gSrc[0].Role != "code" {
		t.Fatalf("linked groups mismatch: %+v vs %+v", gSrc, gTst)
	}

	// Ambiguous prefix claims neither source.
	p2 := []string{"pom.xml", src + "/OtelProxyResource.java", src + "/OtelProxyClient.java", tst + "/OtelProxyUnreachableTest.java"}
	proj2 := detection.Detect(p2)
	if got := detection.LinkedSourcesOf(tst+"/OtelProxyUnreachableTest.java", proj2, p2); len(got) != 0 {
		t.Fatalf("ambiguous prefix must claim nothing, got %v", got)
	}

	// 1-word prefix never fuzzy-folds.
	p3 := []string{"pom.xml", src + "/FooBaz.java", tst + "/FooBarTest.java"}
	proj3 := detection.Detect(p3)
	if got := detection.LinkedSourcesOf(tst+"/FooBarTest.java", proj3, p3); len(got) != 0 {
		t.Fatalf("1-word prefix must not fuzzy-fold, got %v", got)
	}

	// QuarkusTest suffix folds cleanly.
	p4 := []string{"pom.xml", src + "/GreetingResource.java", tst + "/GreetingResourceQuarkusTest.java"}
	proj4 := detection.Detect(p4)
	if got := detection.LinkedSourcesOf(tst+"/GreetingResourceQuarkusTest.java", proj4, p4); !slices.Equal(got, []string{src + "/GreetingResource.java"}) {
		t.Fatalf("QuarkusTest owner = %v", got)
	}
}

func TestTsLitCandidateAndSuffixIsolation(t *testing.T) {
	paths := []string{
		"pom.xml",
		"src/main/webui/vite.config.ts",
		"src/main/webui/package.json",
		"src/main/webui/src/components/greeting-form/greeting-form.ts",
	}
	if got := shape(detection.Detect(paths)); !slices.Equal(got, []string{"java-quarkus@", "ts-lit@src/main/webui"}) {
		t.Fatalf("got %v", got)
	}

	if got := shape(detection.Detect([]string{"w/angular.json", "w/vite.config.ts", "w/package.json"})); !slices.Equal(got, []string{"ts-angular@w"}) {
		t.Fatalf("angular+vite must stay angular only, got %v", got)
	}

	litPaths := []string{"lit/vite.config.ts", "lit/src/foo.ts", "lit/src/foo.spec.ts", "lit/src/bar.ts", "lit/src/bar.test.ts"}
	litProj := detection.Detect(litPaths)
	if got := detection.LinkedTestsOf("lit/src/foo.ts", litProj, litPaths); len(got) != 0 {
		t.Fatalf(".spec.ts must be inert in lit root: %v", got)
	}
	if got := detection.LinkedTestsOf("lit/src/bar.ts", litProj, litPaths); !slices.Equal(got, []string{"lit/src/bar.test.ts"}) {
		t.Fatalf(".test.ts should link in lit root: %v", got)
	}

	ngPaths := []string{"ng/angular.json", "ng/src/foo.ts", "ng/src/foo.test.ts"}
	ngProj := detection.Detect(ngPaths)
	if got := detection.LinkedSourcesOf("ng/src/foo.test.ts", ngProj, ngPaths); len(got) != 0 {
		t.Fatalf(".test.ts must be inert in angular root: %v", got)
	}
}

func TestDescriptorByID(t *testing.T) {
	for _, id := range []string{"java-quarkus", "ts-angular", "ts-lit", "docs"} {
		if d := detection.DescriptorByID(id); d == nil || d.ID() != id {
			t.Fatalf("DescriptorByID(%q) = %v", id, d)
		}
	}
	if d := detection.DescriptorByID("rust-cargo"); d != nil {
		t.Fatalf("expected nil for unknown id, got %v", d)
	}
	if got := len(detection.Descriptors()); got != 4 {
		t.Fatalf("len(Descriptors()) = %d, want 4", got)
	}
}
