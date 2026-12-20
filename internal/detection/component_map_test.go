package detection_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
)

const inlineComponent = `import { Component } from '@angular/core';

@Component({
  selector: 'app-greeting',
  template: ` + "`<h1>Hello, {{ name() }}!</h1>`" + `,
})
export class Greeting {}
`

func findComp(cm detection.ComponentMap, className string) detection.ComponentMapEntry {
	for _, c := range cm.Components {
		if c.ClassName == className {
			return c
		}
	}
	panic("missing component " + className)
}

func TestComponentMapScansAndExcludesSpecsAndEscapes(t *testing.T) {
	f := newFakeWorkspaceFiles().
		file("src/app/greeting.ts", inlineComponent).
		file("src/app/detail/detail.ts", `
@Component({
  selector: 'app-detail, [appDetail]',
  templateUrl: './detail.html',
  styleUrls: ['./detail.scss'],
})
export class Detail {}
`).
		file("src/app/greeting.spec.ts", strings.ReplaceAll(inlineComponent, "Greeting", "TestHost")).
		file("linked/greeting.ts", strings.ReplaceAll(inlineComponent, "Greeting", "Escaped")).
		escaping("linked")

	cm := detection.NewComponentMapService(f).ComponentMap("m")
	if cm.Framework != "angular" || len(cm.Components) != 2 {
		t.Fatalf("unexpected map: %+v", cm)
	}
	g := findComp(cm, "Greeting")
	if g.TemplateFile != nil || len(g.StyleFiles) != 0 || *g.Selectors[0].Element != "app-greeting" {
		t.Fatalf("unexpected Greeting: %+v", g)
	}
	d := findComp(cm, "Detail")
	if d.TemplateFile == nil || *d.TemplateFile != "src/app/detail/detail.html" || len(d.StyleFiles) != 1 || len(d.Selectors) != 2 {
		t.Fatalf("unexpected Detail: %+v", d)
	}
}

func TestComponentMapEmptyAndCaching(t *testing.T) {
	empty := detection.NewComponentMapService(newFakeWorkspaceFiles().file("README.md", "hi")).ComponentMap("m")
	if empty.Framework != "angular" || len(empty.Components) != 0 {
		t.Fatalf("unexpected empty map: %+v", empty)
	}
	rawEmpty, _ := json.Marshal(empty)
	if string(rawEmpty) != `{"framework":"angular","components":[]}` {
		t.Fatalf("empty componentMap JSON = %s", rawEmpty)
	}

	f := newFakeWorkspaceFiles().file("a.ts", inlineComponent)
	svc := detection.NewComponentMapService(f)
	if len(svc.ComponentMap("m1").Components) != 1 {
		t.Fatal("expected 1 component")
	}
	f.file("b.ts", strings.ReplaceAll(inlineComponent, "Greeting", "Second"))
	if len(svc.ComponentMap("m1").Components) != 1 {
		t.Fatal("expected cached result under m1")
	}
	if len(svc.ComponentMap("m2").Components) != 2 {
		t.Fatal("expected rescan under m2")
	}
	f.file("c.ts", strings.ReplaceAll(inlineComponent, "Greeting", "Third"))
	svc.Invalidate()
	if len(svc.ComponentMap("m2").Components) != 3 {
		t.Fatal("expected rescan after Invalidate")
	}
}

func TestGoldenMasterComponentMapJSON(t *testing.T) {
	const goldenPath = "/home/wohlben/code/qits-qits/components/qits-workspaces/qits-workspace-daemon/golden-masters/a-workspace-daemon-with-an-agent-whose-worktree-holds-an-angular-component/componentMap.json"
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Skipf("golden master unavailable: %v", err)
	}

	f := newFakeWorkspaceFiles().file("src/app/login/login.component.ts", `
@Component({
  selector: 'app-login',
  template: '<p>login</p>',
})
export class LoginComponent {}
`)
	cm := detection.NewComponentMapService(f).ComponentMap("m")
	got, err := json.MarshalIndent(cm, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != strings.TrimSpace(string(want)) {
		t.Fatalf("componentMap.json mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
