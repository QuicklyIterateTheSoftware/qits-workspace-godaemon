package workspacemode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/httpapi"
)

type fakePitchRasterizer struct {
	mu    sync.Mutex
	calls []PitchRasterRequest
	png   []byte
	err   error
}

func (f *fakePitchRasterizer) Rasterize(_ context.Context, req PitchRasterRequest) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	pngBytes := f.png
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), pngBytes...), nil
}

func (f *fakePitchRasterizer) lastCall() (PitchRasterRequest, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return PitchRasterRequest{}, 0
	}
	return f.calls[len(f.calls)-1], len(f.calls)
}

func newPitchDaemon(t *testing.T) (*imageDaemon, *fakePitchRasterizer) {
	t.Helper()
	d := newImageDaemon(t)
	fake := &fakePitchRasterizer{png: makeRealPNG(t, 24, 16)}
	d.rt.pitchRasterizer = fake
	return d, fake
}

func TestValidateScriptlessHTMLRejectsUnsafeVectors(t *testing.T) {
	validPNGData := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeRealPNG(t, 2, 2))
	validFontData := "data:font/woff2;base64,d09GMgABAAAA"

	validCases := map[string]string{
		"simple fragment": `<div style="padding:12px;background:#112233;color:white">Hello</div>`,
		"full document with style and safe data URIs": `<!doctype html>
<html style="color-scheme: dark;">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <style>
    html, body { margin: 0; padding: 0; background: #0f172a; }
    .hero { background-image: url("` + validPNGData + `"); clip-path: url(#clip); }
    @font-face { font-family: Custom; src: url('` + validFontData + `'); }
  </style>
</head>
<body>
  <a href="#top">Top</a>
  <img src="` + validPNGData + `" srcset="` + validPNGData + ` 1x, ` + validPNGData + ` 2x" alt="ok">
  <svg width="16" height="16"><defs><path id="p" d="M0 0h10v10z"/></defs><use xlink:href="#p" href="#p"/></svg>
</body>
</html>`,
		"empty href":    `<a href="">Link</a>`,
		"safe noscript": `<noscript><div style="color:#fff">Static fallback</div></noscript>`,
	}
	for name, doc := range validCases {
		if err := ValidateScriptlessHTML(doc); err != nil {
			t.Errorf("valid case %q unexpectedly rejected: %v", name, err)
		}
	}

	rejectedCases := map[string]string{
		"empty":                    "",
		"blank":                    "   \n\t  ",
		"invalid utf8":             "<div>\xff\xfe</div>",
		"nul byte":                 "<div>hello\x00world</div>",
		"oversized > 4MiB":         "<div>" + strings.Repeat("a", MaxPitchHTMLBytes) + "</div>",
		"script tag":               `<div><script>alert(1)</script></div>`,
		"uppercase script":         `<SCRIPT>alert(1)</SCRIPT>`,
		"script inside template":   `<template><script>alert(1)</script></template>`,
		"script inside noscript":   `<noscript><script>alert(1)</script></noscript>`,
		"ext img inside noscript":  `<noscript><img src="https://evil.example/leak.png"></noscript>`,
		"iframe tag":               `<iframe src="about:blank"></iframe>`,
		"frame tag":                `<frameset><frame></frameset>`,
		"object tag":               `<object data="data:image/png;base64,AA=="></object>`,
		"embed tag":                `<embed src="data:image/png;base64,AA==">`,
		"applet tag":               `<applet code="Evil.class"></applet>`,
		"base tag":                 `<base href="https://evil.example/">`,
		"meta refresh":             `<meta http-equiv="refresh" content="0;url=https://evil.example">`,
		"meta refresh uppercase":   `<meta HTTP-EQUIV="  Refresh " content="1">`,
		"meta csp":                 `<meta http-equiv="Content-Security-Policy" content="script-src *">`,
		"external link https":      `<link rel="stylesheet" href="https://evil.example/a.css">`,
		"external link proto-rel":  `<link rel="stylesheet" href="//evil.example/a.css">`,
		"onclick handler":          `<button onclick="alert(1)">Click</button>`,
		"mixed-case onerror":       `<img OnErRoR="alert(1)" src="` + validPNGData + `">`,
		"svg onload":               `<svg onload="alert(1)"><rect width="10" height="10"/></svg>`,
		"srcdoc attribute":         `<div srcdoc="<script>alert(1)</script>"></div>`,
		"javascript href":          `<a href="javascript:alert(1)">x</a>`,
		"entity-encoded js href":   `<a href="&#106;avascript:alert(1)">x</a>`,
		"tab-obfuscated js href":   "<a href=\"java\tscript:alert(1)\">x</a>",
		"vbscript href":            `<a href="vbscript:msgbox(1)">x</a>`,
		"file src":                 `<img src="file:///etc/passwd">`,
		"blob src":                 `<img src="blob:https://example.com/123">`,
		"http img src":             `<img src="http://evil.example/p.png">`,
		"https img src":            `<img src="https://evil.example/p.png">`,
		"proto-rel img src":        `<img src="//evil.example/p.png">`,
		"relative img src":         `<img src="/assets/logo.png">`,
		"data text/html":           `<a href="data:text/html,<script>alert(1)</script>">x</a>`,
		"data image/svg+xml":       `<img src="data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=">`,
		"xlink external":           `<svg><use xlink:href="https://evil.example/a.svg#i"/></svg>`,
		"form action":              `<form action="https://evil.example/steal"></form>`,
		"formaction":               `<button formaction="javascript:alert(1)">Go</button>`,
		"video poster":             `<video poster="https://evil.example/p.jpg"></video>`,
		"srcset external":          `<img srcset="` + validPNGData + ` 1x, https://evil.example/2x.png 2x">`,
		"css @import":              `<style>@import "https://evil.example/a.css";</style>`,
		"css escaped @import":      `<style>@\69 mport "https://evil.example/a.css";</style>`,
		"css expression":           `<div style="width: expression(alert(1))"></div>`,
		"css comment expression":   `<div style="width: /*x*/expression(alert(1))"></div>`,
		"css -moz-binding":         `<style>div { -moz-binding: url("https://evil.example/xbl"); }</style>`,
		"css external url https":   `<style>body { background: url(https://evil.example/bg.png); }</style>`,
		"css external url http":    `<div style="background-image: url('http://evil.example/bg.png')"></div>`,
		"css external url file":    `<style>body { background: url(file:///etc/hosts); }</style>`,
		"css external url protrel": `<style>body { background: url(//evil.example/bg.png); }</style>`,
		"css escaped url https":    `<style>body { background: url(\68 ttps://evil.example/bg.png); }</style>`,
		"css unsafe data svg":      `<style>body { background: url(data:image/svg+xml,<svg/>); }</style>`,
		"css image-set external":   `<style>body { background-image: image-set("https://evil.example/a.png" 1x); }</style>`,
	}
	for name, doc := range rejectedCases {
		err := ValidateScriptlessHTML(doc)
		if !errors.Is(err, ErrInvalidPitchHTML) {
			t.Errorf("unsafe case %q was NOT rejected with ErrInvalidPitchHTML (got %v)", name, err)
		}
	}
}

func TestCaptureHTMLPutGetAndListMetadata(t *testing.T) {
	d, _ := newPitchDaemon(t)
	imgPath := d.add(makeRealPNG(t, 40, 20))
	imageID := filepath.Base(imgPath)

	// Before PUT, GET /html returns 404.
	req := httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+imageID+"/html", nil)
	rec := httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing capture HTML = %d %s, want 404", rec.Code, rec.Body)
	}

	// PUT invalid HTML -> 400.
	badBody := `{"html":"<div><script>alert(1)</script></div>"}`
	req = httptest.NewRequest(http.MethodPut, "/agent-worktrees/one/images/"+imageID+"/html", strings.NewReader(badBody))
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT unsafe HTML = %d %s, want 400", rec.Code, rec.Body)
	}

	// PUT valid capture HTML + viewport/theme metadata -> 200.
	captureHTML := `<!doctype html><html style="color-scheme: dark;"><head><meta charset="utf-8"></head><body><button style="background:#2563eb;color:#fff">Save</button></body></html>`
	putPayload, _ := json.Marshal(map[string]any{
		"html":          captureHTML,
		"width":         120,
		"height":        44,
		"backdropColor": "#0f172a",
		"colorScheme":   "dark",
	})
	req = httptest.NewRequest(http.MethodPut, "/agent-worktrees/one/images/"+imageID+"/html", bytes.NewReader(putPayload))
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT capture HTML = %d %s, want 200", rec.Code, rec.Body)
	}
	var stored struct {
		ID        string `json:"id"`
		HTMLPath  string `json:"htmlPath"`
		HTMLBytes int64  `json:"htmlBytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stored); err != nil {
		t.Fatal(err)
	}
	wantHTMLPath := filepath.Join(d.dir, "one", imageStem(imageID)+".html")
	if stored.ID != imageID || stored.HTMLPath != wantHTMLPath || stored.HTMLBytes != int64(len(captureHTML)) {
		t.Errorf("PUT response mismatch: %+v", stored)
	}
	if mode(t, wantHTMLPath) != 0o600 {
		t.Errorf("capture HTML mode = %v, want 0600", mode(t, wantHTMLPath))
	}

	// GET /html streams exact bytes with sandbox CSP and no-store headers.
	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+imageID+"/html", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET capture HTML = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Errorf("CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", rec.Header().Get("X-Content-Type-Options"))
	}
	if rec.Body.String() != captureHTML {
		t.Errorf("capture HTML mismatch: got %q", rec.Body.String())
	}

	// GET /images lists additive capture HTML & metadata fields.
	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("listAgentImages = %d %s", rec.Code, rec.Body)
	}
	var listed struct {
		Images []map[string]any `json:"images"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Images) != 1 {
		t.Fatalf("got %d images, want 1", len(listed.Images))
	}
	entry := listed.Images[0]
	if entry["hasHtml"] != true ||
		entry["htmlPath"] != wantHTMLPath ||
		int(entry["cssWidth"].(float64)) != 120 ||
		int(entry["cssHeight"].(float64)) != 44 ||
		entry["backdropColor"] != "#0f172a" ||
		entry["colorScheme"] != "dark" {
		t.Errorf("unexpected list entry: %#v", entry)
	}
	if _, hasPitches := entry["pitches"]; hasPitches {
		t.Errorf("expected pitches to be omitted when empty: %#v", entry)
	}
}

func TestAgentImagePitchesCreateReadListAndLimit(t *testing.T) {
	d, fake := newPitchDaemon(t)
	imgPath := d.add(makeRealPNG(t, 40, 20))
	imageID := filepath.Base(imgPath)

	// Attach capture metadata so default raster viewport comes from .meta.json (160x80).
	putBody, _ := json.Marshal(map[string]any{
		"html":          "<div>Original</div>",
		"width":         160,
		"height":        80,
		"backdropColor": "#111827",
		"colorScheme":   "dark",
	})
	req := httptest.NewRequest(http.MethodPut, "/agent-worktrees/one/images/"+imageID+"/html", bytes.NewReader(putBody))
	rec := httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT html = %d %s", rec.Code, rec.Body)
	}

	// Pitch v1: HTML-only (invokes fake rasterizer), long note trimmed & capped at 500 chars.
	longNote := "   " + strings.Repeat("x", 550) + "   "
	v1HTML := `<div style="background:#22c55e;color:#fff;padding:8px">Pitch 1</div>`
	body1, _ := json.Marshal(map[string]any{"html": v1HTML, "note": longNote})
	req = httptest.NewRequest(http.MethodPost, "/agent-worktrees/one/images/"+imageID+"/pitches", bytes.NewReader(body1))
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST pitch v1 = %d %s", rec.Code, rec.Body)
	}
	var p1 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p1); err != nil {
		t.Fatal(err)
	}
	if int(p1["version"].(float64)) != 1 || p1["hasHtml"] != true ||
		len([]rune(p1["note"].(string))) != MaxPitchNoteLen ||
		int(p1["width"].(float64)) != 24 || int(p1["height"].(float64)) != 16 ||
		int(p1["imageSize"].(float64)) != len(fake.png) ||
		int(p1["htmlBytes"].(float64)) != len(v1HTML) {
		t.Errorf("pitch v1 mismatch: %#v", p1)
	}
	lastReq, callCount := fake.lastCall()
	if callCount != 1 || lastReq.Width != 160 || lastReq.Height != 80 || lastReq.BackdropColor != "#111827" || lastReq.ColorScheme != "dark" {
		t.Errorf("rasterizer call mismatch: count=%d req=%+v", callCount, lastReq)
	}

	// Pitch v2: direct PNG-only upload (does NOT invoke rasterizer).
	directPNG := makeRealPNG(t, 30, 12)
	body2, _ := json.Marshal(map[string]any{
		"imageBase64": base64.StdEncoding.EncodeToString(directPNG),
		"note":        "Direct PNG pitch",
	})
	req = httptest.NewRequest(http.MethodPost, "/agent-worktrees/one/images/"+imageID+"/pitches", bytes.NewReader(body2))
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST pitch v2 = %d %s", rec.Code, rec.Body)
	}
	var p2 map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p2); err != nil {
		t.Fatal(err)
	}
	if int(p2["version"].(float64)) != 2 || p2["hasHtml"] != false || p2["note"] != "Direct PNG pitch" ||
		int(p2["width"].(float64)) != 30 || int(p2["height"].(float64)) != 12 {
		t.Errorf("pitch v2 mismatch: %#v", p2)
	}
	if _, hasHTMLPath := p2["htmlPath"]; hasHTMLPath {
		t.Errorf("PNG-only pitch should omit htmlPath: %#v", p2)
	}
	if _, count := fake.lastCall(); count != 1 {
		t.Errorf("PNG-only pitch unexpectedly called rasterizer (count=%d)", count)
	}

	// Verify GET /pitches/1/image, /pitches/1/html, /pitches/latest/image, and 404 on /pitches/2/html.
	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+imageID+"/pitches/1/image", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), fake.png) {
		t.Errorf("GET pitch 1 image: code=%d ct=%q len=%d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+imageID+"/pitches/1/html", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK ||
		rec.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		rec.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" ||
		rec.Body.String() != v1HTML {
		t.Errorf("GET pitch 1 html: code=%d ct=%q csp=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Security-Policy"), rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+imageID+"/pitches/latest/image", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), directPNG) {
		t.Errorf("GET pitch latest image: code=%d len=%d want %d", rec.Code, rec.Body.Len(), len(directPNG))
	}

	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images/"+imageID+"/pitches/2/html", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET PNG-only pitch 2 html = %d %s, want 404", rec.Code, rec.Body)
	}

	// listAgentImages returns pitches ordered v1..v2 + latestPitchVersion + latestPitchAt.
	req = httptest.NewRequest(http.MethodGet, "/agent-worktrees/one/images", nil)
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("listAgentImages = %d %s", rec.Code, rec.Body)
	}
	var listed struct {
		Images []struct {
			LatestPitchVersion int              `json:"latestPitchVersion"`
			LatestPitchAt      string           `json:"latestPitchAt"`
			Pitches            []map[string]any `json:"pitches"`
		} `json:"images"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Images) != 1 || listed.Images[0].LatestPitchVersion != 2 || listed.Images[0].LatestPitchAt == "" || len(listed.Images[0].Pitches) != 2 {
		t.Fatalf("unexpected listed pitches: %+v", listed.Images)
	}
	if int(listed.Images[0].Pitches[0]["version"].(float64)) != 1 || int(listed.Images[0].Pitches[1]["version"].(float64)) != 2 {
		t.Errorf("pitches not ordered v1..v2: %+v", listed.Images[0].Pitches)
	}

	// Fill up to MaxPitchesPerImage (50) and verify the 51st returns 409 Conflict.
	for v := 3; v <= MaxPitchesPerImage; v++ {
		if _, err := d.rt.CreateImagePitch(t.Context(), "one", imageID, AgentImagePitchInput{
			PNGData: directPNG,
			Note:    fmt.Sprintf("v%d", v),
		}); err != nil {
			t.Fatalf("pitch v%d failed: %v", v, err)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/agent-worktrees/one/images/"+imageID+"/pitches", bytes.NewReader(body1))
	rec = httptest.NewRecorder()
	d.api.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("51st pitch = %d %s, want 409 Conflict", rec.Code, rec.Body)
	}
	// Rasterizer should NOT have been called when cap was already reached.
	if _, count := fake.lastCall(); count != 1 {
		t.Errorf("rasterizer called despite 409 cap (count=%d)", count)
	}
}

func TestAgentImageEvictionRemovesHTMLMetaAndPitches(t *testing.T) {
	d, _ := newPitchDaemon(t)
	firstPath := d.add(makeRealPNG(t, 10, 10))
	firstID := filepath.Base(firstPath)
	firstStem := imageStem(firstID)

	if _, err := d.rt.PutImageHTML("one", firstID, AgentImageHTMLInput{
		HTML:   "<div>first</div>",
		Width:  100,
		Height: 50,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.rt.CreateImagePitch(t.Context(), "one", firstID, AgentImagePitchInput{
		HTML: "<div>pitch 1</div>",
		Note: "first pitch",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify sidecars exist before eviction.
	agentDir := filepath.Join(d.dir, "one")
	for _, rel := range []string{firstID, firstStem + ".html", firstStem + ".meta.json", firstStem + ".pitches"} {
		if _, err := os.Lstat(filepath.Join(agentDir, rel)); err != nil {
			t.Fatalf("expected %s before eviction: %v", rel, err)
		}
	}

	// Upload MaxAgentImages more images to evict the oldest image.
	for range MaxAgentImages {
		d.add(makeRealPNG(t, 8, 8))
	}

	// Original image and ALL sidecars must be gone.
	for _, rel := range []string{firstID, firstStem + ".html", firstStem + ".meta.json", firstStem + ".pitches"} {
		if _, err := os.Lstat(filepath.Join(agentDir, rel)); !os.IsNotExist(err) {
			t.Errorf("sidecar %s survived eviction: err=%v", rel, err)
		}
	}
}

func TestAgentImagePitchRoutesErrorsAndAuth(t *testing.T) {
	d, _ := newPitchDaemon(t)
	imageID := filepath.Base(d.add(makeRealPNG(t, 10, 10)))

	// Refusals: missing fields, invalid base64, non-PNG base64, bad version, traversal, 405, unknown agent.
	for name, tc := range map[string]struct {
		method, path, body string
		status             int
	}{
		"put html missing body":     {http.MethodPut, "/agent-worktrees/one/images/" + imageID + "/html", `{}`, 400},
		"put html bad colorScheme":  {http.MethodPut, "/agent-worktrees/one/images/" + imageID + "/html", `{"html":"<div>a</div>","colorScheme":"neon"}`, 400},
		"put html bad backdrop":     {http.MethodPut, "/agent-worktrees/one/images/" + imageID + "/html", `{"html":"<div>a</div>","backdropColor":"red;background:url(http://x)"}`, 400},
		"put html bad width":        {http.MethodPut, "/agent-worktrees/one/images/" + imageID + "/html", `{"html":"<div>a</div>","width":-5}`, 400},
		"put html missing image":    {http.MethodPut, "/agent-worktrees/one/images/00000000-0000-7000-8000-000000000001.png/html", `{"html":"<div>a</div>"}`, 404},
		"put html unknown agent":    {http.MethodPut, "/agent-worktrees/two/images/" + imageID + "/html", `{"html":"<div>a</div>"}`, 404},
		"post on html":              {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/html", `{}`, 405},
		"delete on pitches":         {http.MethodDelete, "/agent-worktrees/one/images/" + imageID + "/pitches", ``, 405},
		"get on pitches":            {http.MethodGet, "/agent-worktrees/one/images/" + imageID + "/pitches", ``, 405},
		"post pitch empty":          {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/pitches", `{}`, 400},
		"post pitch bad html":       {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/pitches", `{"html":"<script>x</script>"}`, 400},
		"post pitch bad base64":     {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/pitches", `{"imageBase64":"!!!"}`, 400},
		"post pitch jpeg base64":    {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/pitches", `{"imageBase64":"` + base64.StdEncoding.EncodeToString(jpegImage) + `"}`, 400},
		"post pitch missing image":  {http.MethodPost, "/agent-worktrees/one/images/00000000-0000-7000-8000-000000000001.png/pitches", `{"html":"<div>a</div>"}`, 404},
		"get pitch bad version 0":   {http.MethodGet, "/agent-worktrees/one/images/" + imageID + "/pitches/0/image", ``, 404},
		"get pitch traversal ver":   {http.MethodGet, "/agent-worktrees/one/images/" + imageID + "/pitches/../image", ``, 404},
		"get pitch latest none":     {http.MethodGet, "/agent-worktrees/one/images/" + imageID + "/pitches/latest/image", ``, 404},
		"get pitch latest html 404": {http.MethodGet, "/agent-worktrees/one/images/" + imageID + "/pitches/latest/html", ``, 404},
		"post on pitch image":       {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/pitches/1/image", ``, 405},
		"post on pitch html":        {http.MethodPost, "/agent-worktrees/one/images/" + imageID + "/pitches/1/html", ``, 405},
		"unknown pitch subroute":    {http.MethodGet, "/agent-worktrees/one/images/" + imageID + "/pitches/1/other", ``, 404},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		d.api.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s: got %d %s, want %d", name, rec.Code, rec.Body, tc.status)
		}
	}

	// Verify bearer token requirement over the real APIServer wrapper.
	server, err := httpapi.NewAPIServer(httpapi.APIConfig{APIToken: "tok", BasePath: "/workspaces/container/1"}, d.api)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.Handler())
	defer srv.Close()

	for _, ep := range []struct{ method, path string }{
		{http.MethodPut, "/workspaces/container/1/agent-worktrees/one/images/" + imageID + "/html"},
		{http.MethodGet, "/workspaces/container/1/agent-worktrees/one/images/" + imageID + "/html"},
		{http.MethodPost, "/workspaces/container/1/agent-worktrees/one/images/" + imageID + "/pitches"},
		{http.MethodGet, "/workspaces/container/1/agent-worktrees/one/images/" + imageID + "/pitches/latest/image"},
		{http.MethodGet, "/workspaces/container/1/agent-worktrees/one/images/" + imageID + "/pitches/latest/html"},
	} {
		req, _ := http.NewRequest(ep.method, srv.URL+ep.path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauth %s %s = %d, want 401", ep.method, ep.path, res.StatusCode)
		}
	}
}

func TestAgentImagePitchRefusesSymlinks(t *testing.T) {
	d, _ := newPitchDaemon(t)
	imageID := filepath.Base(d.add(makeRealPNG(t, 8, 8)))
	stem := imageStem(imageID)

	secret := filepath.Join(d.fx.tmp, "secret.html")
	if err := os.WriteFile(secret, []byte("<div>secret</div>"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Plant symlink at <stem>.html -> OpenHTML must refuse with 404.
	if err := os.Symlink(secret, filepath.Join(d.dir, "one", stem+".html")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.rt.OpenImageHTML("one", imageID); !errors.Is(err, ErrAgentImageHTMLNotFound) {
		t.Errorf("OpenImageHTML followed symlink: %v", err)
	}
	// PutImageHTML atomically replaces the symlink without touching the target.
	if _, err := d.rt.PutImageHTML("one", imageID, AgentImageHTMLInput{HTML: "<div>safe</div>"}); err != nil {
		t.Fatalf("PutImageHTML over symlink: %v", err)
	}
	if got, _ := os.ReadFile(secret); string(got) != "<div>secret</div>" {
		t.Errorf("PutImageHTML clobbered symlink target: %q", got)
	}
}
