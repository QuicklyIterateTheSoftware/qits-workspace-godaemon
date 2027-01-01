package workspacemode

import (
	"bytes"
	"context"
	"image/png"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrepareRasterHTMLInjectsStrictCSP(t *testing.T) {
	full := `<!doctype html><html><head><meta charset="utf-8"><style>body{color:red}</style></head><body>Hi</body></html>`
	out := prepareRasterHTML(PitchRasterRequest{HTML: full})
	if !strings.Contains(out, pitchRasterCSP) {
		t.Fatalf("CSP missing from full doc: %s", out)
	}
	if strings.Index(out, "<head>") > strings.Index(out, pitchRasterCSP) {
		t.Errorf("CSP not placed inside <head>: %s", out)
	}

	frag := `<div style="color:blue">Fragment</div>`
	outFrag := prepareRasterHTML(PitchRasterRequest{
		HTML:          frag,
		BackdropColor: "#112233",
		ColorScheme:   "dark",
	})
	if !strings.Contains(outFrag, pitchRasterCSP) ||
		!strings.Contains(outFrag, "color-scheme: dark;") ||
		!strings.Contains(outFrag, "background:#112233;") ||
		!strings.Contains(outFrag, frag) {
		t.Errorf("fragment wrapping unexpected: %s", outFrag)
	}
}

func TestChromiumPitchRasterizerRendersAndBlocksScripts(t *testing.T) {
	bin, err := FindChromeHeadlessShell()
	if err != nil {
		t.Skipf("chrome-headless-shell unavailable: %v", err)
	}
	r := NewChromiumPitchRasterizer(bin)

	t.Run("renders styled HTML to exact 2x PNG", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		doc := `<!doctype html><html><head><meta charset="utf-8"><style>html,body{margin:0;padding:0;width:100%;height:100%;background:#1e40af;}</style></head><body><div style="width:40px;height:40px;background:#ef4444;"></div></body></html>`
		pngBytes, err := r.Rasterize(ctx, PitchRasterRequest{
			HTML:   doc,
			Width:  120,
			Height: 80,
		})
		if err != nil {
			t.Fatalf("Rasterize failed: %v", err)
		}
		if agentImageExtension(pngBytes) != "png" {
			t.Fatalf("output is not PNG")
		}
		img, err := png.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			t.Fatalf("png.Decode: %v", err)
		}
		b := img.Bounds()
		// deviceScaleFactor = 2 => 240 x 160
		if b.Dx() != 240 || b.Dy() != 160 {
			t.Fatalf("dimensions = %dx%d, want 240x160", b.Dx(), b.Dy())
		}
		// Top-left pixel (10, 10) must be red (#ef4444), bottom-right (220, 140) must be blue (#1e40af).
		r1, g1, b1, _ := img.At(10, 10).RGBA()
		if (r1>>8) < 200 || (g1>>8) > 100 || (b1>>8) > 100 {
			t.Errorf("top-left pixel RGB=(%d,%d,%d), want red (~239,68,68)", r1>>8, g1>>8, b1>>8)
		}
		r2, g2, b2, _ := img.At(220, 140).RGBA()
		if (r2>>8) > 80 || (g2>>8) > 120 || (b2>>8) < 140 {
			t.Errorf("bottom-right pixel RGB=(%d,%d,%d), want blue (~30,64,175)", r2>>8, g2>>8, b2>>8)
		}
	})

	t.Run("proves zero script execution even with injected script tag", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		// Bypass ValidateScriptlessHTML intentionally to verify Chromium's own script defenses
		// (--blink-settings=scriptEnabled=false + Emulation.setScriptExecutionDisabled + CSP).
		probe := `<!doctype html><html><head><meta charset="utf-8"><style>html,body{margin:0;padding:0;width:100%;height:100%;background:#00ff00;}</style></head><body><script>document.documentElement.style.background='#ff0000';document.body.style.background='#ff0000';</script></body></html>`
		pngBytes, err := r.Rasterize(ctx, PitchRasterRequest{
			HTML:   probe,
			Width:  64,
			Height: 64,
		})
		if err != nil {
			t.Fatalf("Rasterize probe failed: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			t.Fatalf("png.Decode: %v", err)
		}
		red, green, blue, _ := img.At(32, 32).RGBA()
		if (green>>8) < 220 || (red>>8) > 30 || (blue>>8) > 30 {
			t.Fatalf("script probe executed! center pixel RGB=(%d,%d,%d), want pure green (0,255,0)", red>>8, green>>8, blue>>8)
		}
	})

	t.Run("bounded concurrency handles 3 parallel renders cleanly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()

		var wg sync.WaitGroup
		errs := make([]error, 3)
		for i := range 3 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, errs[idx] = r.Rasterize(ctx, PitchRasterRequest{
					HTML:   `<div style="background:#334155;width:100%;height:100%">hi</div>`,
					Width:  64,
					Height: 48,
				})
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("parallel render %d failed: %v", i, err)
			}
		}
	})
}
