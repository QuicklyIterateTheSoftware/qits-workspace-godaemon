package detection_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/detection"
)

func strPtr(s string) *string { return &s }

func TestParseAngularInlineTemplate(t *testing.T) {
	source := "import { Component } from '@angular/core';\n" +
		"@Component({\n" +
		"  selector: 'app-greeting',\n" +
		"  template: `\n" +
		"    @if (greeting(); as g) {\n" +
		"      <h1>Hello, {{ g.name }}!</h1>\n" +
		"    } @else {\n" +
		"      <p>Greeting…</p>\n" +
		"    }\n" +
		"  `,\n" +
		"})\n" +
		"export class Greeting {}\n"

	comps := detection.ParseAngularComponents("src/main/webui/src/app/greeting.ts", source)
	if len(comps) != 1 {
		t.Fatalf("len = %d, want 1", len(comps))
	}
	c := comps[0]
	if c.ClassName != "Greeting" || c.ComponentFile != "src/main/webui/src/app/greeting.ts" || c.TemplateFile != nil || len(c.StyleFiles) != 0 {
		t.Fatalf("unexpected component: %+v", c)
	}
	if len(c.Selectors) != 1 || c.Selectors[0].Element == nil || *c.Selectors[0].Element != "app-greeting" || c.Selectors[0].Attribute != nil {
		t.Fatalf("unexpected selectors: %+v", c.Selectors)
	}
}

func TestParseAngularExternalTemplateAndStyles(t *testing.T) {
	source := `
@Component({
  selector: 'app-detail',
  templateUrl: './detail.component.html',
  styleUrls: ['./detail.component.scss', '../shared/common.css'],
})
export class DetailComponent {}
`
	c := detection.ParseAngularComponents("src/app/detail/detail.component.ts", source)[0]
	if c.TemplateFile == nil || *c.TemplateFile != "src/app/detail/detail.component.html" {
		t.Fatalf("templateFile = %v", c.TemplateFile)
	}
	if !slices.Equal(c.StyleFiles, []string{"src/app/detail/detail.component.scss", "src/app/shared/common.css"}) {
		t.Fatalf("styleFiles = %v", c.StyleFiles)
	}
}

func TestParseAngularSingularStyleUrlAndEscapes(t *testing.T) {
	single := `
@Component({
  selector: 'app-single',
  templateUrl: 'single.html',
  styleUrl: 'single.css',
})
export class Single {}
`
	c := detection.ParseAngularComponents("src/app/single.ts", single)[0]
	if c.TemplateFile == nil || *c.TemplateFile != "src/app/single.html" || !slices.Equal(c.StyleFiles, []string{"src/app/single.css"}) {
		t.Fatalf("unexpected single: %+v", c)
	}

	escape := `
@Component({
  selector: 'app-escape',
  templateUrl: '../../../../etc/passwd',
  styleUrls: ['/absolute.css', 'ok.css'],
})
export class Escape {}
`
	ce := detection.ParseAngularComponents("app/escape.ts", escape)[0]
	if ce.TemplateFile != nil || !slices.Equal(ce.StyleFiles, []string{"app/ok.css"}) {
		t.Fatalf("unexpected escape result: %+v", ce)
	}
}

func TestParseAngularSelectorsAndEdgeCases(t *testing.T) {
	multi := `
@Component({
  selector: 'app-a, [appB], button[appC], .styled, :not(form)',
  template: '',
})
export class Multi {}
`
	cm := detection.ParseAngularComponents("multi.ts", multi)[0]
	if len(cm.Selectors) != 3 {
		t.Fatalf("selectors = %+v, want 3", cm.Selectors)
	}
	if *cm.Selectors[0].Element != "app-a" || cm.Selectors[0].Attribute != nil {
		t.Fatalf("sel[0] = %+v", cm.Selectors[0])
	}
	if cm.Selectors[1].Element != nil || *cm.Selectors[1].Attribute != "appB" {
		t.Fatalf("sel[1] = %+v", cm.Selectors[1])
	}
	if *cm.Selectors[2].Element != "button" || *cm.Selectors[2].Attribute != "appC" {
		t.Fatalf("sel[2] = %+v", cm.Selectors[2])
	}

	valued := detection.ParseAngularComponents("v.ts", `@Component({ selector: '[appFoo=bar]', template: '' }) export class V {}`)[0]
	if len(valued.Selectors) != 1 || *valued.Selectors[0].Attribute != "appFoo" {
		t.Fatalf("valued selector = %+v", valued.Selectors)
	}

	routed := detection.ParseAngularComponents("r.ts", `@Component({ template: '<p>routed</p>' }) export class RoutedOnly {}`)[0]
	if routed.ClassName != "RoutedOnly" || len(routed.Selectors) != 0 {
		t.Fatalf("routed = %+v", routed)
	}

	commented := detection.ParseAngularComponents("n.ts", "// @Component({ selector: 'app-x', template: '' })\nconst a = 1;")
	if len(commented) != 0 {
		t.Fatalf("commented decorator should be skipped: %+v", commented)
	}

	pair := `
@Component({ selector: 'app-first', templateUrl: './first.html' })
export class First {}
@Component({ selector: 'app-second', template: '<span>inline</span>' })
export class Second {}
`
	pcs := detection.ParseAngularComponents("src/pair.ts", pair)
	if len(pcs) != 2 || pcs[0].ClassName != "First" || *pcs[0].TemplateFile != "src/first.html" || pcs[1].ClassName != "Second" || pcs[1].TemplateFile != nil {
		t.Fatalf("pair = %+v", pcs)
	}

	shout := detection.ParseAngularComponents("s.ts", `@Component({ selector: 'APP-SHOUT', template: '' }) export class Shout {}`)[0]
	if *shout.Selectors[0].Element != "app-shout" {
		t.Fatalf("element should be lowercased: %+v", shout.Selectors[0])
	}
	_ = strPtr("")
}
