package workspacemode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

const (
	// DefaultPitchRasterConcurrency bounds concurrent headless Chromium renders (zero idle RAM).
	DefaultPitchRasterConcurrency = 2
	// DefaultPitchRasterTimeout caps one Chromium HTML -> PNG render.
	DefaultPitchRasterTimeout = 15 * time.Second
	// DefaultPlaywrightBrowsersPath is the baked-in Playwright browsers directory in workspace images.
	DefaultPlaywrightBrowsersPath = "/opt/ms-playwright"

	pitchRasterCSP = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:;">`
)

// PitchRasterRequest describes one scriptless HTML -> PNG rasterization job.
type PitchRasterRequest struct {
	HTML          string
	Width         int
	Height        int
	BackdropColor string
	ColorScheme   string
}

// PitchRasterizer renders validated scriptless HTML into a PNG image.
type PitchRasterizer interface {
	Rasterize(ctx context.Context, req PitchRasterRequest) ([]byte, error)
}

// ChromiumPitchRasterizer launches ephemeral zero-script chrome-headless-shell instances
// driven over loopback CDP WebSocket. No browser process is kept alive between renders.
type ChromiumPitchRasterizer struct {
	binaryPath string
	timeout    time.Duration
	sem        chan struct{}
}

// NewChromiumPitchRasterizer creates a rasterizer using binaryPath (or auto-discovered
// chrome-headless-shell when blank), concurrency cap 2, and 15s timeout.
func NewChromiumPitchRasterizer(binaryPath string) *ChromiumPitchRasterizer {
	return &ChromiumPitchRasterizer{
		binaryPath: binaryPath,
		timeout:    DefaultPitchRasterTimeout,
		sem:        make(chan struct{}, DefaultPitchRasterConcurrency),
	}
}

// FindChromeHeadlessShell locates the baked-in Playwright chrome-headless-shell binary.
func FindChromeHeadlessShell() (string, error) {
	base := strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH"))
	if base == "" {
		base = DefaultPlaywrightBrowsersPath
	}
	pattern := filepath.Join(base, "chromium_headless_shell-*", "chrome-headless-shell-linux*", "chrome-headless-shell")
	matches, _ := filepath.Glob(pattern)
	slices.SortFunc(matches, func(a, b string) int {
		return strings.Compare(b, a)
	})
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return m, nil
		}
	}
	if p, err := exec.LookPath("chrome-headless-shell"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("chrome-headless-shell not found under %s", base)
}

// Rasterize renders req.HTML into a PNG using an ephemeral zero-script chrome-headless-shell process.
func (r *ChromiumPitchRasterizer) Rasterize(ctx context.Context, req PitchRasterRequest) ([]byte, error) {
	timeout := r.timeout
	if timeout <= 0 {
		timeout = DefaultPitchRasterTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-rctx.Done():
		return nil, fmt.Errorf("pitch rasterizer wait cancelled: %w", rctx.Err())
	}

	bin := r.binaryPath
	if bin == "" {
		var err error
		bin, err = FindChromeHeadlessShell()
		if err != nil {
			return nil, err
		}
	}

	width := clampViewportPx(req.Width)
	height := clampViewportPx(req.Height)
	preparedHTML := prepareRasterHTML(req)

	userDataDir, err := os.MkdirTemp("", "qits-pitch-chrome-*")
	if err != nil {
		return nil, fmt.Errorf("create chromium profile dir: %w", err)
	}
	defer os.RemoveAll(userDataDir)

	args := []string{
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-first-run",
		"--disable-background-networking",
		"--disable-extensions",
		"--hide-scrollbars",
		"--proxy-server=http://127.0.0.1:0",
		"--blink-settings=scriptEnabled=false",
		"--remote-debugging-port=0",
		"--user-data-dir=" + userDataDir,
		"about:blank",
	}

	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("chromium stderr pipe: %w", err)
	}
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start chrome-headless-shell: %w", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	}()

	wsURL, err := readDevToolsWSURL(rctx, stderrPipe)
	if err != nil {
		return nil, err
	}

	directHTTP := &http.Client{
		Transport: &http.Transport{Proxy: nil},
	}
	conn, _, err := websocket.Dial(rctx, wsURL, &websocket.DialOptions{
		HTTPClient: directHTTP,
	})
	if err != nil {
		return nil, fmt.Errorf("dial chromium CDP: %w", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(int64(MaxAgentImageBytes) * 2)

	cdp := &cdpClient{conn: conn}

	sessionID, err := attachPageTarget(rctx, cdp)
	if err != nil {
		return nil, err
	}

	if _, err := cdp.call(rctx, sessionID, "Page.enable", nil); err != nil {
		return nil, fmt.Errorf("CDP Page.enable: %w", err)
	}
	if _, err := cdp.call(rctx, sessionID, "Emulation.setScriptExecutionDisabled", map[string]any{
		"value": true,
	}); err != nil {
		return nil, fmt.Errorf("CDP Emulation.setScriptExecutionDisabled: %w", err)
	}
	if _, err := cdp.call(rctx, sessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             width,
		"height":            height,
		"deviceScaleFactor": 2,
		"mobile":            false,
	}); err != nil {
		return nil, fmt.Errorf("CDP Emulation.setDeviceMetricsOverride: %w", err)
	}

	frameTreeRaw, err := cdp.call(rctx, sessionID, "Page.getFrameTree", nil)
	if err != nil {
		return nil, fmt.Errorf("CDP Page.getFrameTree: %w", err)
	}
	var frameTree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := json.Unmarshal(frameTreeRaw, &frameTree); err != nil || frameTree.FrameTree.Frame.ID == "" {
		return nil, errors.New("CDP Page.getFrameTree returned no frame id")
	}

	if _, err := cdp.call(rctx, sessionID, "Page.setDocumentContent", map[string]any{
		"frameId": frameTree.FrameTree.Frame.ID,
		"html":    preparedHTML,
	}); err != nil {
		return nil, fmt.Errorf("CDP Page.setDocumentContent: %w", err)
	}

	shotRaw, err := cdp.call(rctx, sessionID, "Page.captureScreenshot", map[string]any{
		"format": "png",
	})
	if err != nil {
		return nil, fmt.Errorf("CDP Page.captureScreenshot: %w", err)
	}
	var shot struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(shotRaw, &shot); err != nil || shot.Data == "" {
		return nil, errors.New("CDP Page.captureScreenshot returned empty image")
	}

	pngBytes, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return nil, fmt.Errorf("decode screenshot PNG: %w", err)
	}
	if len(pngBytes) == 0 || len(pngBytes) > MaxAgentImageBytes {
		return nil, fmt.Errorf("screenshot PNG size out of bounds (%d bytes)", len(pngBytes))
	}
	if agentImageExtension(pngBytes) != "png" {
		return nil, errors.New("screenshot output is not a valid PNG")
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(pngBytes)); err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errors.New("screenshot PNG header is invalid")
	}
	return pngBytes, nil
}

func readDevToolsWSURL(ctx context.Context, r io.Reader) (string, error) {
	type result struct {
		url string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
		var lastLines []string
		found := false
		for scanner.Scan() {
			line := scanner.Text()
			if !found {
				if idx := strings.Index(line, "DevTools listening on "); idx >= 0 {
					ws := strings.TrimSpace(line[idx+len("DevTools listening on "):])
					if parsed, err := url.Parse(ws); err == nil && parsed.Scheme == "ws" &&
						(parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "localhost" || parsed.Hostname() == "::1") {
						found = true
						ch <- result{url: ws}
						continue
					}
				}
				if len(lastLines) < 8 {
					lastLines = append(lastLines, line)
				}
			}
		}
		if !found {
			detail := strings.Join(lastLines, " | ")
			if detail == "" {
				detail = "process exited before exposing DevTools WebSocket"
			}
			ch <- result{err: fmt.Errorf("chrome-headless-shell failed to start: %s", detail)}
		}
	}()

	select {
	case res := <-ch:
		return res.url, res.err
	case <-ctx.Done():
		return "", fmt.Errorf("timed out waiting for chrome-headless-shell DevTools URL: %w", ctx.Err())
	}
}

type cdpClient struct {
	conn   *websocket.Conn
	nextID int64
}

func (c *cdpClient) call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	c.nextID++
	id := c.nextID
	req := map[string]any{
		"id":     id,
		"method": method,
	}
	if sessionID != "" {
		req["sessionId"] = sessionID
	}
	if params != nil {
		req["params"] = params
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := c.conn.Write(ctx, websocket.MessageText, encoded); err != nil {
		return nil, err
	}

	for {
		_, msg, err := c.conn.Read(ctx)
		if err != nil {
			return nil, err
		}
		var resp struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(msg, &resp); err != nil {
			continue
		}
		if resp.ID != id {
			// Skip asynchronous CDP events.
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("CDP %s error %d: %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

func attachPageTarget(ctx context.Context, cdp *cdpClient) (string, error) {
	targetsRaw, err := cdp.call(ctx, "", "Target.getTargets", nil)
	if err != nil {
		return "", fmt.Errorf("CDP Target.getTargets: %w", err)
	}
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(targetsRaw, &targets); err != nil {
		return "", fmt.Errorf("parse Target.getTargets: %w", err)
	}
	var targetID string
	for _, info := range targets.TargetInfos {
		if info.Type == "page" && info.TargetID != "" {
			targetID = info.TargetID
			break
		}
	}
	if targetID == "" {
		createdRaw, err := cdp.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"})
		if err != nil {
			return "", fmt.Errorf("CDP Target.createTarget: %w", err)
		}
		var created struct {
			TargetID string `json:"targetId"`
		}
		if err := json.Unmarshal(createdRaw, &created); err != nil || created.TargetID == "" {
			return "", errors.New("CDP Target.createTarget returned no targetId")
		}
		targetID = created.TargetID
	}

	attachRaw, err := cdp.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return "", fmt.Errorf("CDP Target.attachToTarget: %w", err)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(attachRaw, &attached); err != nil || attached.SessionID == "" {
		return "", errors.New("CDP Target.attachToTarget returned no sessionId")
	}
	return attached.SessionID, nil
}

var (
	headOpenTagRe = regexp.MustCompile(`(?i)<head\b[^>]*>`)
	htmlOpenTagRe = regexp.MustCompile(`(?i)<html\b[^>]*>`)
)

// prepareRasterHTML injects the strict CSP meta tag into an HTML document (or wraps a fragment
// in a minimal HTML5 document with optional backdropColor and colorScheme).
func prepareRasterHTML(req PitchRasterRequest) string {
	raw := req.HTML
	if loc := headOpenTagRe.FindStringIndex(raw); loc != nil {
		return raw[:loc[1]] + pitchRasterCSP + raw[loc[1]:]
	}
	if loc := htmlOpenTagRe.FindStringIndex(raw); loc != nil {
		return raw[:loc[1]] + "<head>" + pitchRasterCSP + "</head>" + raw[loc[1]:]
	}
	var htmlAttr string
	if req.ColorScheme == "light" || req.ColorScheme == "dark" {
		htmlAttr = ` style="color-scheme: ` + req.ColorScheme + `;"`
	}
	bgRule := ""
	if req.BackdropColor != "" {
		bgRule = "background:" + req.BackdropColor + ";"
	}
	return `<!doctype html><html` + htmlAttr + `><head><meta charset="utf-8">` + pitchRasterCSP +
		`<style>html,body{margin:0;padding:0;` + bgRule + `}</style></head><body>` + raw + `</body></html>`
}
