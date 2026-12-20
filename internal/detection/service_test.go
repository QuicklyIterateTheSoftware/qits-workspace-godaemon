package detection_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
)

func findProject(d detection.Detection, root string) *detection.DetectionProject {
	for i := range d.Projects {
		if d.Projects[i].Root == root {
			return &d.Projects[i]
		}
	}
	return nil
}

func findMembership(d detection.Detection, frameworkID string) detection.FrameworkMembership {
	for _, f := range d.Frameworks {
		if f.FrameworkID == frameworkID {
			return f
		}
	}
	panic("missing membership for " + frameworkID)
}

func findLink(d detection.Detection, path string) detection.FileLink {
	for _, l := range d.Links {
		if l.Path == path {
			return l
		}
	}
	panic("missing link for " + path)
}

func TestDetectionServiceFullScan(t *testing.T) {
	f := newFakeWorkspaceFiles().
		file("pom.xml", "<project><dependency><groupId>io.quarkus</groupId></dependency></project>").
		file("src/main/java/com/App.java", "package com; class App {}").
		file("src/test/java/com/AppTest.java", "package com; class AppTest {}").
		file("web/angular.json", `{ "projects": { "app": { "architect": { "test": { "builder": "@angular/build:unit-test" } } } } }`).
		file("web/src/foo.ts", "export const foo = 1;").
		file("web/src/foo.spec.ts", "describe('foo', () => {});")

	det, err := detection.NewDetectionService(f).Detect("marker-1")
	if err != nil {
		t.Fatal(err)
	}
	if p := findProject(det, ""); p == nil || p.FrameworkID != "java-quarkus" || p.Label != "Java / Quarkus" {
		t.Fatalf("unexpected root project: %+v", p)
	}
	if p := findProject(det, "web"); p == nil || p.FrameworkID != "ts-angular" {
		t.Fatalf("unexpected web project: %+v", p)
	}

	javaMem := findMembership(det, "java-quarkus").MemberPaths
	for _, want := range []string{"pom.xml", "src/main/java/com/App.java", "src/test/java/com/AppTest.java"} {
		if !slices.Contains(javaMem, want) {
			t.Fatalf("java membership missing %q: %v", want, javaMem)
		}
	}

	jl := findLink(det, "src/main/java/com/App.java")
	if jl.ProjectRoot == nil || *jl.ProjectRoot != "" {
		t.Fatalf("java link projectRoot = %v, want \"\"", jl.ProjectRoot)
	}
	if len(jl.Tests) != 1 || jl.Tests[0].Path != "src/test/java/com/AppTest.java" || !slices.Equal(jl.Tests[0].Kinds, []string{"junit"}) {
		t.Fatalf("unexpected java tests: %+v", jl.Tests)
	}

	al := findLink(det, "web/src/foo.ts")
	if al.ProjectRoot == nil || *al.ProjectRoot != "web" {
		t.Fatalf("angular link projectRoot = %v, want web", al.ProjectRoot)
	}
	if len(al.Tests) != 1 || al.Tests[0].Path != "web/src/foo.spec.ts" || !slices.Equal(al.Tests[0].Kinds, []string{"vitest"}) {
		t.Fatalf("unexpected angular tests: %+v", al.Tests)
	}
}

func TestDetectionServiceLitPeekAndRunners(t *testing.T) {
	f := newFakeWorkspaceFiles().
		file("lit/vite.config.ts", "export default {};").
		file("lit/vitest.config.ts", "export default {};").
		file("lit/package.json", `{ "dependencies": { "lit": "^3.0.0" } }`).
		file("lit/src/foo.ts", "export const foo = 1;").
		file("lit/src/foo.test.ts", "test('foo', () => {});").
		file("other/vite.config.ts", "export default {};").
		file("other/package.json", `{ "dependencies": { "react": "^19.0.0" } }`).
		file("other/src/app.ts", "export const app = 1;")

	det, err := detection.NewDetectionService(f).Detect("m")
	if err != nil {
		t.Fatal(err)
	}
	if p := findProject(det, "lit"); p == nil || p.FrameworkID != "ts-lit" || p.Label != "TypeScript / Lit" {
		t.Fatalf("unexpected lit project: %+v", p)
	}
	if p := findProject(det, "other"); p != nil {
		t.Fatalf("react vite app must not be detected as lit: %+v", p)
	}
	ll := findLink(det, "lit/src/foo.ts")
	if len(ll.Tests) != 1 || !slices.Equal(ll.Tests[0].Kinds, []string{"vitest"}) {
		t.Fatalf("unexpected lit tests: %+v", ll.Tests)
	}

	// Karma / Playwright / Cypress / unspecified.
	for _, tc := range []struct {
		name string
		f    *fakeWorkspaceFiles
		want string
	}{
		{"karma", newFakeWorkspaceFiles().file("angular.json", `{"builder":"@angular-devkit/build-angular:karma"}`).emptyFile("src/a.ts").emptyFile("src/a.spec.ts"), "karma-jasmine"},
		{"playwright", newFakeWorkspaceFiles().file("angular.json", `{}`).file("playwright.config.mts", "").emptyFile("src/a.ts").emptyFile("src/a.spec.ts"), "playwright"},
		{"cypress", newFakeWorkspaceFiles().file("angular.json", `{}`).file("cypress.config.js", "").emptyFile("src/a.ts").emptyFile("src/a.spec.ts"), "cypress"},
		{"unspecified", newFakeWorkspaceFiles().file("angular.json", `{}`).emptyFile("src/a.ts").emptyFile("src/a.spec.ts"), "unspecified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := detection.NewDetectionService(tc.f).Detect("m")
			if err != nil {
				t.Fatal(err)
			}
			got := findLink(d, "src/a.ts").Tests[0].Kinds
			if !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("kinds = %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestDetectionServiceDeclaredFrameworksAndFallbacks(t *testing.T) {
	f := newFakeWorkspaceFiles().
		file("web/angular.json", "{}").
		file("other/vite.config.ts", "export default {};").
		file("other/package.json", `{ "dependencies": { "react": "^19.0.0" } }`)

	det, err := detection.NewDetectionServiceWithDeclared(f, func() []detection.DeclaredFramework {
		return []detection.DeclaredFramework{
			{Kind: "ts-lit", Root: "other"},
			{Kind: "ts-angular", Root: "web"},
			{Kind: "java-quarkus", Root: "/"},
			{Kind: "rust-cargo", Root: "rs"},
		}
	}).Detect("m")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(det.Projects))
	for i, p := range det.Projects {
		got[i] = p.FrameworkID + "@" + p.Root
	}
	want := []string{"ts-lit@other", "ts-angular@web", "java-quarkus@"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Panicking supplier falls back to marker detection.
	det2, err := detection.NewDetectionServiceWithDeclared(
		newFakeWorkspaceFiles().file("web/angular.json", "{}"),
		func() []detection.DeclaredFramework { panic("unparseable") },
	).Detect("m")
	if err != nil {
		t.Fatal(err)
	}
	if len(det2.Projects) != 1 || det2.Projects[0].FrameworkID != "ts-angular" {
		t.Fatalf("unexpected fallback projects: %+v", det2.Projects)
	}
}

func TestDetectionServiceCacheAndInvalidateAndEscapingPeek(t *testing.T) {
	f := newFakeWorkspaceFiles().file("web/angular.json", "{}")
	svc := detection.NewDetectionService(f)

	d1, err := svc.Detect("marker-1")
	if err != nil {
		t.Fatal(err)
	}
	f.file("pom.xml", "<project/>")
	d2, err := svc.Detect("marker-1")
	if err != nil || len(d2.Projects) != len(d1.Projects) {
		t.Fatalf("expected cached hit, got %+v, %v", d2, err)
	}
	d3, err := svc.Detect("marker-2")
	if err != nil || findProject(d3, "") == nil {
		t.Fatalf("expected rescan on new marker, got %+v, %v", d3, err)
	}

	svc2 := detection.NewDetectionService(newFakeWorkspaceFiles().file("web/angular.json", "{}"))
	if _, err := svc2.Detect("m"); err != nil {
		t.Fatal(err)
	}
	svc2.Invalidate()

	// Escaping symlinked pom must not be peeked for Quarkus label.
	esc := newFakeWorkspaceFiles().
		file("escaped/pom.xml", "<project><groupId>io.quarkus</groupId></project>").
		escaping("escaped")
	detEsc, err := detection.NewDetectionService(esc).Detect("m")
	if err != nil {
		t.Fatal(err)
	}
	if p := findProject(detEsc, "escaped"); p == nil || p.Label != "Java / Maven" {
		t.Fatalf("escaping pom must fall back to Java / Maven, got %+v", p)
	}

	// Generation token matches normalized duplicate-free list.
	dup := newFakeWorkspaceFiles().
		file("web/angular.json", "{}").
		file("pom.xml", "<project/>").
		duplicateInListing("pom.xml")
	detDup, err := detection.NewDetectionService(dup).Detect("m")
	if err != nil {
		t.Fatal(err)
	}
	if want := detection.TreeGenerationOf([]string{"pom.xml", "web/angular.json"}); detDup.Generation != want {
		t.Fatalf("generation = %s, want %s", detDup.Generation, want)
	}
}

func TestGoldenMasterDetectJSON(t *testing.T) {
	const goldenPath = "/home/wohlben/code/qits-qits/components/qits-workspaces/qits-workspace-daemon/golden-masters/a-workspace-daemon-with-an-agent-whose-worktree-holds-files/detect.json"
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Skipf("golden master unavailable: %v", err)
	}

	f := newFakeWorkspaceFiles().
		file(".gitignore", "node_modules/\n").
		file(".gitmodules", "").
		file("README.md", "").
		file("libs/child/lib.txt", "").
		file("pom.xml", "<project><groupId>io.quarkus</groupId></project>").
		file("src/main/java/app/Login.java", "").
		file("src/test/java/app/LoginTest.java", "")

	det, err := detection.NewDetectionService(f).Detect("m")
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(det, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != strings.TrimSpace(string(want)) {
		t.Fatalf("detect.json mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	_ = filepath.Base(goldenPath)
}
