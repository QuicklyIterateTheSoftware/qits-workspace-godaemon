package detection

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/files"
)

func TestDetectionServiceExtraCoverage(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Set up angular app with vitest, karma, playwright, cypress configs and quarkus pom.xml.
	mustWrite("app-vitest/package.json", `{}`)
	mustWrite("app-vitest/angular.json", `{"projects":{"a":{"architect":{"test":{"builder":"@angular/build:unit-test"}}}}}`)
	mustWrite("app-vitest/src/app.component.ts", "export class AppComponent {}")
	mustWrite("app-vitest/src/app.component.spec.ts", "")

	mustWrite("app-karma/package.json", `{}`)
	mustWrite("app-karma/angular.json", `{"projects":{"a":{"architect":{"test":{"builder":"@angular-devkit/build-angular:karma"}}}}}`)
	mustWrite("app-karma/src/k.ts", "export class K {}")
	mustWrite("app-karma/src/k.spec.ts", "")

	mustWrite("app-pw/package.json", `{"dependencies":{"lit":"^3.0.0"}}`)
	mustWrite("app-pw/playwright.config.ts", "")
	mustWrite("app-cy/package.json", `{"dependencies":{"lit":"^3.0.0"}}`)
	mustWrite("app-cy/cypress.config.js", "")
	mustWrite("app-kc/package.json", `{"dependencies":{"lit":"^3.0.0"}}`)
	mustWrite("app-kc/karma.conf.js", "")
	mustWrite("app-vc/package.json", `{"dependencies":{"lit":"^3.0.0"}}`)
	mustWrite("app-vc/vitest.config.mts", "")
	mustWrite("app-none/package.json", `{"dependencies":{"lit":"^3.0.0"}}`)
	mustWrite("svc/pom.xml", `<project><dependencies><dependency><groupId>io.quarkus</groupId></dependency></dependencies></project>`)
	mustWrite("svc/src/main/java/A.java", "class A {}")
	mustWrite("svc/src/test/java/ATest.java", "class ATest {}")

	// NormalizeTreePaths delegates to files.NormalizeLSFilesOutput.
	norm := NormalizeTreePaths("b.ts\n\na.ts\nb.ts\n")
	if len(norm) != 2 || norm[0] != "a.ts" || norm[1] != "b.ts" {
		t.Fatalf("unexpected NormalizeTreePaths: %v", norm)
	}

	ws := files.NewLocalWorkspaceFiles(dir)
	svc := NewDetectionServiceWithDeclared(ws, func() []DeclaredFramework {
		return []DeclaredFramework{
			{Kind: "does-not-exist", Root: "x"},
			{Kind: "ts-angular", Root: "app-vitest"},
			{Kind: "ts-angular", Root: "app-vitest"}, // duplicate
			{Kind: "java-quarkus", Root: "svc"},
		}
	})

	det1, err := svc.Detect("m1")
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	// Cache hit with same marker.
	det2, err := svc.Detect("m1")
	if err != nil || det2.Generation != det1.Generation {
		t.Fatalf("cached Detect failed: %v", err)
	}
	svc.Invalidate()
	if _, err := svc.Detect("m2"); err != nil {
		t.Fatalf("Detect after Invalidate: %v", err)
	}

	// Verify detectRunner branches directly.
	if got := svc.detectRunner("app-vitest"); got != "vitest" {
		t.Errorf("app-vitest runner = %q", got)
	}
	if got := svc.detectRunner("app-karma"); got != "karma-jasmine" {
		t.Errorf("app-karma runner = %q", got)
	}
	if got := svc.detectRunner("app-pw"); got != "playwright" {
		t.Errorf("app-pw runner = %q", got)
	}
	if got := svc.detectRunner("app-cy"); got != "cypress" {
		t.Errorf("app-cy runner = %q", got)
	}
	if got := svc.detectRunner("app-kc"); got != "karma-jasmine" {
		t.Errorf("app-kc runner = %q", got)
	}
	if got := svc.detectRunner("app-vc"); got != "vitest" {
		t.Errorf("app-vc runner = %q", got)
	}
	if got := svc.detectRunner("app-none"); got != "unspecified" {
		t.Errorf("app-none runner = %q", got)
	}

	// Check label caching for quarkus and testKinds for unspecified / junit / runner cache hit.
	memo := map[string]string{}
	qProj := DetectedProject{Root: "svc", Descriptor: DescriptorByID("java-quarkus")}
	if l := svc.label(qProj, memo); l != "Java / Quarkus" {
		t.Errorf("label = %q, want Java / Quarkus", l)
	}
	if l := svc.label(qProj, memo); l != "Java / Quarkus" {
		t.Errorf("cached label = %q, want Java / Quarkus", l)
	}
	if _, ok := svc.readIfPresent("does/not/exist.txt"); ok {
		t.Error("expected missing file to return false")
	}

	runnerMemo := map[string]string{}
	projects := []DetectedProject{
		{Root: "app-vitest", Descriptor: DescriptorByID("ts-angular")},
		{Root: "svc", Descriptor: DescriptorByID("java-quarkus")},
	}
	if k := svc.testKinds("app-vitest/src/app.component.spec.ts", projects, runnerMemo); k[0] != "vitest" {
		t.Errorf("testKinds vitest = %v", k)
	}
	if k := svc.testKinds("app-vitest/src/other.spec.ts", projects, runnerMemo); k[0] != "vitest" {
		t.Errorf("testKinds cached vitest = %v", k)
	}
	if k := svc.testKinds("svc/src/test/java/ATest.java", projects, runnerMemo); k[0] != "junit" {
		t.Errorf("testKinds junit = %v", k)
	}
	if k := svc.testKinds("orphan.spec.ts", projects, runnerMemo); k[0] != "unspecified" {
		t.Errorf("testKinds unspecified = %v", k)
	}

	// safeDeclared recovers from panic.
	panicSvc := NewDetectionServiceWithDeclared(ws, func() []DeclaredFramework {
		panic("boom")
	})
	if res := panicSvc.safeDeclared(); res != nil {
		t.Errorf("expected nil after panic, got %v", res)
	}

	// ComponentMapService Invalidate and non-git workspace.
	cm := NewComponentMapService(ws)
	cm.Invalidate()
	got := cm.ComponentMap("m1")
	if got.Framework != "angular" {
		t.Errorf("unexpected framework: %q", got.Framework)
	}
}
