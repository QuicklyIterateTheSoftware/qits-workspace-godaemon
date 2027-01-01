package workspacemode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/net/html"
)

const (
	// MaxPitchHTMLBytes caps capture HTML and pitch HTML (4 MiB, matching qits pitches MaxHTML).
	MaxPitchHTMLBytes = 4 << 20
	// MaxPitchesPerImage caps versioned pitches per capture image.
	MaxPitchesPerImage = 50
	// MaxPitchNoteLen caps a pitch note in Unicode code points after trimming.
	MaxPitchNoteLen = 500
	// MinPitchViewportPx and MaxPitchViewportPx bound rasterization CSS viewport dimensions.
	MinPitchViewportPx = 16
	MaxPitchViewportPx = 2048
	// DefaultPitchViewportWidth and DefaultPitchViewportHeight are used when neither capture metadata
	// nor original image pixel dimensions are available.
	DefaultPitchViewportWidth  = 640
	DefaultPitchViewportHeight = 360

	maxCaptureMetaBytes = 16 << 10
	maxPitchMetaBytes   = 16 << 10
	maxBackdropColorLen = 64

	// maxPitchHTMLBodyBytes bounds the PUT .../html JSON payload (with room for JSON escaping).
	maxPitchHTMLBodyBytes int64 = 6*MaxPitchHTMLBytes + (64 << 10)
	// maxPitchCreateBodyBytes bounds the POST .../pitches JSON payload (up to 20 MiB PNG in base64 + 4 MiB HTML).
	maxPitchCreateBodyBytes int64 = 32 << 20
)

var (
	// ErrAgentImageHTMLNotFound is returned when no capture HTML is stored for an image.
	ErrAgentImageHTMLNotFound = errors.New("No such capture HTML")
	// ErrAgentImagePitchNotFound is returned when a pitch version or its HTML does not exist.
	ErrAgentImagePitchNotFound = errors.New("No such pitch")
	// ErrAgentImagePitchLimitReached is returned when a capture already has MaxPitchesPerImage pitches.
	ErrAgentImagePitchLimitReached = fmt.Errorf("This image already has %d pitches", MaxPitchesPerImage)
	// ErrInvalidPitchHTML wraps scriptless HTML validation failures (HTTP 400).
	ErrInvalidPitchHTML = errors.New("Invalid HTML")
)

// AgentImageHTMLInput carries capture HTML and optional viewport/theme metadata.
type AgentImageHTMLInput struct {
	HTML          string
	Width         int
	Height        int
	BackdropColor string
	ColorScheme   string
}

// AgentImageHTMLStored is the result of storing capture HTML for an image.
type AgentImageHTMLStored struct {
	ID        string
	HTMLPath  string
	HTMLBytes int64
}

// AgentImagePitchInput carries a pitch submission request.
type AgentImagePitchInput struct {
	HTML          string
	PNGData       []byte
	Note          string
	Width         int
	Height        int
	BackdropColor string
	ColorScheme   string
}

// AgentImagePitchMeta describes one stored pitch version for an image.
type AgentImagePitchMeta struct {
	Version   int
	Note      string
	HasHTML   bool
	Width     int
	Height    int
	ImageSize int64
	HTMLBytes int64
	CreatedAt time.Time
	ImagePath string
	HTMLPath  string
}

// OpenedAgentImageFile holds a validated, open regular file ready to stream.
type OpenedAgentImageFile struct {
	File        *os.File
	ContentType string
	Size        int64
}

// PitchRasterTarget holds the resolved rasterization parameters for an existing image.
type PitchRasterTarget struct {
	Width         int
	Height        int
	BackdropColor string
	ColorScheme   string
}

type captureMetaFile struct {
	CSSWidth      int    `json:"cssWidth,omitempty"`
	CSSHeight     int    `json:"cssHeight,omitempty"`
	BackdropColor string `json:"backdropColor,omitempty"`
	ColorScheme   string `json:"colorScheme,omitempty"`
}

type pitchMetaFile struct {
	Version   int       `json:"version"`
	Note      string    `json:"note,omitempty"`
	HasHTML   bool      `json:"hasHtml"`
	Width     int       `json:"width,omitempty"`
	Height    int       `json:"height,omitempty"`
	ImageSize int64     `json:"imageSize"`
	HTMLBytes int64     `json:"htmlBytes,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

var (
	pitchMetaFileRe  = regexp.MustCompile(`^v([1-9][0-9]*)\.meta\.json$`)
	pitchVersionRe   = regexp.MustCompile(`^[1-9][0-9]*$`)
	safeFontDataRe   = regexp.MustCompile(`^data:font/[a-z0-9.+-]+;`)
	uriSchemeRe      = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:`)
	cssCommentRe     = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssEscapeRe      = regexp.MustCompile(`\\([0-9a-fA-F]{1,6}[ \t\r\n\f]?|[^\r\n\f])`)
	cssURLCallRe     = regexp.MustCompile(`(?i)\burl\s*\(([^)]*)\)`)
	cssImageSetRe    = regexp.MustCompile(`(?i)\b(?:-webkit-)?image-set\s*\(([^)]*)\)`)
	cssQuotedStrRe   = regexp.MustCompile(`'([^']*)'|"([^"]*)"`)
	cssExprRe        = regexp.MustCompile(`(?i)\bexpression\s*\(`)
	cssMozBindingRe  = regexp.MustCompile(`(?i)-moz-binding\b`)
	cssBehaviorRe    = regexp.MustCompile(`(?i)\bbehavior\s*:`)
	cssImportRe      = regexp.MustCompile(`(?i)@import\b`)
	backdropUnsafeRe = regexp.MustCompile(`[<>;{}'"\\\x00-\x1f\x7f]`)
)

// forbiddenHTMLTags are active, embedding, or navigation-altering tags disallowed in scriptless HTML.
var forbiddenHTMLTags = map[string]bool{
	"script":   true,
	"iframe":   true,
	"frame":    true,
	"frameset": true,
	"object":   true,
	"embed":    true,
	"applet":   true,
	"base":     true,
	"portal":   true,
	"noembed":  true,
	"noframes": true,
}

// uriAttributes carry navigable or loadable resource references that must pass validateSafeURI.
var uriAttributes = map[string]bool{
	"href":       true,
	"src":        true,
	"xlink:href": true,
	"action":     true,
	"formaction": true,
	"poster":     true,
	"data":       true,
	"background": true,
	"cite":       true,
	"longdesc":   true,
	"usemap":     true,
}

// ValidateScriptlessHTML validates that raw is non-blank UTF-8 HTML <= 4 MiB containing
// no scripts, active/embedding elements, inline event handlers, external/dangerous URIs, or unsafe CSS.
func ValidateScriptlessHTML(raw string) error {
	if len(raw) == 0 || strings.TrimSpace(raw) == "" {
		return invalidHTML("HTML must not be empty")
	}
	if len(raw) > MaxPitchHTMLBytes {
		return invalidHTML(fmt.Sprintf("HTML exceeds the %d byte limit", MaxPitchHTMLBytes))
	}
	if !utf8.ValidString(raw) {
		return invalidHTML("HTML must be valid UTF-8")
	}
	if strings.ContainsRune(raw, 0) {
		return invalidHTML("HTML must not contain NUL bytes")
	}

	return validateHTMLTokens(raw, 0)
}

func validateHTMLTokens(raw string, depth int) error {
	if depth > 8 {
		return invalidHTML("HTML nesting depth exceeded")
	}
	z := html.NewTokenizer(strings.NewReader(raw))
	inStyle := false
	inNoscript := false
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return nil
			}
			return invalidHTML("HTML could not be parsed")

		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			tag := strings.ToLower(strings.TrimSpace(tok.Data))
			if forbiddenHTMLTags[tag] {
				return invalidHTML(fmt.Sprintf("disallowed <%s> element", tag))
			}

			var metaHTTPEquiv string
			for _, attr := range tok.Attr {
				key := strings.ToLower(strings.TrimSpace(attr.Key))
				val := attr.Val
				if attr.Namespace != "" {
					ns := strings.ToLower(strings.TrimSpace(attr.Namespace))
					if ns == "xlink" && key == "href" {
						key = "xlink:href"
					}
				}
				if strings.HasPrefix(key, "on") && len(key) > 2 {
					return invalidHTML(fmt.Sprintf("disallowed event handler attribute %q", key))
				}
				if key == "srcdoc" {
					return invalidHTML("disallowed srcdoc attribute")
				}
				if tag == "meta" && key == "http-equiv" {
					metaHTTPEquiv = strings.ToLower(strings.TrimSpace(val))
				}
				if key == "style" {
					if err := validateSafeCSS(val); err != nil {
						return err
					}
				}
				if key == "srcset" || key == "imagesrcset" {
					if err := validateSafeSrcset(key, val); err != nil {
						return err
					}
					continue
				}
				if uriAttributes[key] {
					if err := validateSafeURI(key, val); err != nil {
						return err
					}
				}
			}

			if tag == "meta" && (metaHTTPEquiv == "refresh" || metaHTTPEquiv == "content-security-policy") {
				return invalidHTML(fmt.Sprintf("disallowed <meta http-equiv=%q> element", metaHTTPEquiv))
			}
			if tag == "style" && tt == html.StartTagToken {
				inStyle = true
			}
			if tag == "noscript" && tt == html.StartTagToken {
				inNoscript = true
			}

		case html.EndTagToken:
			tok := z.Token()
			tag := strings.ToLower(strings.TrimSpace(tok.Data))
			if tag == "style" {
				inStyle = false
			}
			if tag == "noscript" {
				inNoscript = false
			}

		case html.TextToken:
			if inStyle {
				if err := validateSafeCSS(string(z.Text())); err != nil {
					return err
				}
			} else if inNoscript {
				// In scriptless contexts (Chromium scriptEnabled=false, <iframe sandbox="">),
				// <noscript> children are parsed as live HTML rather than rawtext.
				if err := validateHTMLTokens(string(z.Text()), depth+1); err != nil {
					return err
				}
			}
		}
	}
}

func invalidHTML(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidPitchHTML, reason)
}

func stripControlAndSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func validateSafeURI(attr, rawVal string) error {
	trimmed := strings.TrimSpace(rawVal)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "#") {
		return nil
	}
	norm := strings.ToLower(stripControlAndSpace(trimmed))
	if norm == "" {
		return nil
	}
	if strings.HasPrefix(norm, "#") {
		return nil
	}
	if strings.HasPrefix(norm, "data:") {
		if isAllowedDataURI(norm) {
			return nil
		}
		return invalidHTML(fmt.Sprintf("disallowed data URI in %s", attr))
	}
	if strings.HasPrefix(norm, "//") {
		return invalidHTML(fmt.Sprintf("disallowed external URI in %s", attr))
	}
	if uriSchemeRe.MatchString(norm) {
		return invalidHTML(fmt.Sprintf("disallowed URI scheme in %s", attr))
	}
	return invalidHTML(fmt.Sprintf("disallowed non-data URI in %s", attr))
}

func isAllowedDataURI(lowerNoSpace string) bool {
	for _, prefix := range []string{
		"data:image/png;",
		"data:image/jpeg;",
		"data:image/webp;",
		"data:image/gif;",
	} {
		if strings.HasPrefix(lowerNoSpace, prefix) {
			return true
		}
	}
	return safeFontDataRe.MatchString(lowerNoSpace)
}

func validateSafeSrcset(attr, rawVal string) error {
	s := strings.TrimSpace(rawVal)
	for len(s) > 0 {
		// Skip leading whitespace and commas.
		s = strings.TrimLeft(s, " \t\r\n\f,")
		if s == "" {
			break
		}
		// Read candidate URL up to ASCII whitespace.
		end := strings.IndexAny(s, " \t\r\n\f")
		var candidate string
		if end == -1 {
			candidate = s
			s = ""
		} else {
			candidate = s[:end]
			s = s[end:]
		}
		// If candidate does not start with data:, commas inside it delimit entries.
		lower := strings.ToLower(candidate)
		if !strings.HasPrefix(lower, "data:") {
			if comma := strings.IndexByte(candidate, ','); comma >= 0 {
				rest := candidate[comma+1:]
				candidate = candidate[:comma]
				s = rest + s
			}
		} else if strings.Count(candidate, ",") >= 2 && strings.HasSuffix(candidate, ",") {
			// Trailing comma after data:type;base64,payload,
			candidate = strings.TrimRight(candidate, ",")
		}
		if err := validateSafeURI(attr, candidate); err != nil {
			return err
		}
		// Advance past any width/density descriptor until next unparenthesized comma.
		s = strings.TrimLeft(s, " \t\r\n\f")
		if s == "" {
			break
		}
		depth := 0
		idx := -1
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
				}
			case ',':
				if depth == 0 {
					idx = i
				}
			}
			if idx >= 0 {
				break
			}
		}
		if idx < 0 {
			break
		}
		s = s[idx+1:]
	}
	return nil
}

func normalizeCSSForScan(css string) string {
	// Strip CSS comments first, then decode CSS backslash escapes so obfuscated
	// keywords (\69 mport, /*x*/expression() are caught reliably.
	noComments := cssCommentRe.ReplaceAllString(css, " ")
	return cssEscapeRe.ReplaceAllStringFunc(noComments, func(m string) string {
		esc := m[1:]
		if len(esc) == 0 {
			return ""
		}
		trimmed := strings.TrimRight(esc, " \t\r\n\f")
		if len(trimmed) > 0 && isAllHex(trimmed) {
			if cp, err := strconv.ParseInt(trimmed, 16, 32); err == nil && cp > 0 && cp <= unicode.MaxRune {
				return string(rune(cp))
			}
		}
		return esc[:1]
	})
}

func isAllHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func validateSafeCSS(css string) error {
	if strings.TrimSpace(css) == "" {
		return nil
	}
	norm := normalizeCSSForScan(css)
	if cssImportRe.MatchString(norm) {
		return invalidHTML("disallowed CSS @import")
	}
	if cssExprRe.MatchString(norm) {
		return invalidHTML("disallowed CSS expression()")
	}
	if cssMozBindingRe.MatchString(norm) {
		return invalidHTML("disallowed CSS -moz-binding")
	}
	if cssBehaviorRe.MatchString(norm) {
		return invalidHTML("disallowed CSS behavior")
	}
	for _, match := range cssURLCallRe.FindAllStringSubmatch(norm, -1) {
		arg := strings.TrimSpace(match[1])
		if len(arg) >= 2 && ((arg[0] == '\'' && arg[len(arg)-1] == '\'') || (arg[0] == '"' && arg[len(arg)-1] == '"')) {
			arg = arg[1 : len(arg)-1]
		}
		if err := validateSafeURI("CSS url()", arg); err != nil {
			return err
		}
	}
	for _, match := range cssImageSetRe.FindAllStringSubmatch(norm, -1) {
		for _, q := range cssQuotedStrRe.FindAllStringSubmatch(match[1], -1) {
			arg := q[1]
			if arg == "" {
				arg = q[2]
			}
			if err := validateSafeURI("CSS image-set()", arg); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateBackdropColor(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxBackdropColorLen || backdropUnsafeRe.MatchString(trimmed) {
		return "", newAgentWorktreeError(400, "backdropColor must be a simple CSS color value")
	}
	return trimmed, nil
}

func validateColorScheme(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", nil
	}
	if trimmed != "light" && trimmed != "dark" {
		return "", newAgentWorktreeError(400, "colorScheme must be light or dark")
	}
	return trimmed, nil
}

func trimAndCapNote(note string) string {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) > MaxPitchNoteLen {
		return string(runes[:MaxPitchNoteLen])
	}
	return trimmed
}

func clampViewportPx(v int) int {
	if v < MinPitchViewportPx {
		return MinPitchViewportPx
	}
	if v > MaxPitchViewportPx {
		return MaxPitchViewportPx
	}
	return v
}

// PutHTML validates and stores capture HTML and optional metadata sidecar for an existing image.
func (s *AgentImages) PutHTML(agentID, imageID string, in AgentImageHTMLInput) (AgentImageHTMLStored, error) {
	if !agentImageName.MatchString(imageID) {
		return AgentImageHTMLStored{}, ErrAgentImageNotFound
	}
	if err := ValidateScriptlessHTML(in.HTML); err != nil {
		return AgentImageHTMLStored{}, err
	}
	backdrop, err := validateBackdropColor(in.BackdropColor)
	if err != nil {
		return AgentImageHTMLStored{}, err
	}
	scheme, err := validateColorScheme(in.ColorScheme)
	if err != nil {
		return AgentImageHTMLStored{}, err
	}

	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return AgentImageHTMLStored{}, ErrAgentImageNotFound
	}
	if err != nil {
		return AgentImageHTMLStored{}, err
	}
	defer folder.Close()

	if _, _, err := verifyExistingImage(folder, imageID); err != nil {
		return AgentImageHTMLStored{}, err
	}

	stem := imageStem(imageID)
	htmlName := stem + ".html"
	htmlBytes := []byte(in.HTML)
	if err := writeFileAtomic(folder, htmlName, htmlBytes); err != nil {
		return AgentImageHTMLStored{}, err
	}

	if in.Width > 0 || in.Height > 0 || backdrop != "" || scheme != "" {
		meta := captureMetaFile{
			CSSWidth:      in.Width,
			CSSHeight:     in.Height,
			BackdropColor: backdrop,
			ColorScheme:   scheme,
		}
		encoded, err := json.Marshal(meta)
		if err != nil {
			return AgentImageHTMLStored{}, err
		}
		if err := writeFileAtomic(folder, stem+".meta.json", encoded); err != nil {
			return AgentImageHTMLStored{}, err
		}
	}

	return AgentImageHTMLStored{
		ID:        imageID,
		HTMLPath:  filepath.Join(s.dir, agentID, htmlName),
		HTMLBytes: int64(len(htmlBytes)),
	}, nil
}

// OpenHTML opens the stored capture HTML for imageID. Caller must close File.
func (s *AgentImages) OpenHTML(agentID, imageID string) (*OpenedAgentImageFile, error) {
	if !agentImageName.MatchString(imageID) {
		return nil, ErrAgentImageNotFound
	}
	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageNotFound
	}
	if err != nil {
		return nil, err
	}
	defer folder.Close()

	if _, _, err := verifyExistingImage(folder, imageID); err != nil {
		return nil, err
	}

	f, size, err := openRegularFile(folder, imageStem(imageID)+".html", MaxPitchHTMLBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageHTMLNotFound
	}
	if err != nil {
		return nil, err
	}
	return &OpenedAgentImageFile{
		File:        f,
		ContentType: "text/html; charset=utf-8",
		Size:        size,
	}, nil
}

// PreparePitchRaster verifies the capture image exists, checks the 50-pitch cap, and
// resolves viewport dimensions and theme defaults for rasterization.
func (s *AgentImages) PreparePitchRaster(agentID, imageID string, widthOverride, heightOverride int, backdropOverride, schemeOverride string) (PitchRasterTarget, error) {
	if !agentImageName.MatchString(imageID) {
		return PitchRasterTarget{}, ErrAgentImageNotFound
	}
	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return PitchRasterTarget{}, ErrAgentImageNotFound
	}
	if err != nil {
		return PitchRasterTarget{}, err
	}
	defer folder.Close()

	imgW, imgH, err := verifyExistingImage(folder, imageID)
	if err != nil {
		return PitchRasterTarget{}, err
	}

	stem := imageStem(imageID)
	pitches := s.listPitches(folder, agentID, stem)
	if len(pitches) >= MaxPitchesPerImage {
		return PitchRasterTarget{}, ErrAgentImagePitchLimitReached
	}

	cm, _ := readCaptureMeta(folder, stem)
	w := cm.CSSWidth
	if w <= 0 {
		w = imgW
	}
	if w <= 0 {
		w = DefaultPitchViewportWidth
	}
	h := cm.CSSHeight
	if h <= 0 {
		h = imgH
	}
	if h <= 0 {
		h = DefaultPitchViewportHeight
	}
	if widthOverride > 0 {
		w = widthOverride
	}
	if heightOverride > 0 {
		h = heightOverride
	}

	backdrop := cm.BackdropColor
	if backdropOverride != "" {
		backdrop = backdropOverride
	}
	scheme := cm.ColorScheme
	if schemeOverride != "" {
		scheme = schemeOverride
	}

	return PitchRasterTarget{
		Width:         clampViewportPx(w),
		Height:        clampViewportPx(h),
		BackdropColor: backdrop,
		ColorScheme:   scheme,
	}, nil
}

// AddPitch persists a new versioned pitch under <stem>.pitches/ (v1..v50).
func (s *AgentImages) AddPitch(agentID, imageID string, pngData []byte, htmlData string, note string) (AgentImagePitchMeta, error) {
	if !agentImageName.MatchString(imageID) {
		return AgentImagePitchMeta{}, ErrAgentImageNotFound
	}
	if len(pngData) == 0 || len(pngData) > MaxAgentImageBytes || agentImageExtension(pngData) != "png" {
		return AgentImagePitchMeta{}, newAgentWorktreeError(400, "Pitch image must be a valid PNG")
	}
	if htmlData != "" {
		if err := ValidateScriptlessHTML(htmlData); err != nil {
			return AgentImagePitchMeta{}, err
		}
	}

	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return AgentImagePitchMeta{}, ErrAgentImageNotFound
	}
	if err != nil {
		return AgentImagePitchMeta{}, err
	}
	defer folder.Close()

	if _, _, err := verifyExistingImage(folder, imageID); err != nil {
		return AgentImagePitchMeta{}, err
	}

	stem := imageStem(imageID)
	existing := s.listPitches(folder, agentID, stem)
	if len(existing) >= MaxPitchesPerImage {
		return AgentImagePitchMeta{}, ErrAgentImagePitchLimitReached
	}
	nextVersion := 1
	if len(existing) > 0 {
		nextVersion = existing[len(existing)-1].Version + 1
	}
	if nextVersion > MaxPitchesPerImage {
		return AgentImagePitchMeta{}, ErrAgentImagePitchLimitReached
	}

	pitchDirName := stem + ".pitches"
	pitchDir, err := ownFolder(folder, pitchDirName)
	if err != nil {
		return AgentImagePitchMeta{}, err
	}
	defer pitchDir.Close()

	var width, height int
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(pngData)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		width, height = cfg.Width, cfg.Height
	}

	prefix := fmt.Sprintf("v%d", nextVersion)
	pngName := prefix + ".png"
	htmlName := prefix + ".html"
	metaName := prefix + ".meta.json"

	cleanup := func() {
		_ = pitchDir.Remove(metaName)
		_ = pitchDir.Remove(htmlName)
		_ = pitchDir.Remove(pngName)
	}

	if err := writeFileAtomic(pitchDir, pngName, pngData); err != nil {
		cleanup()
		return AgentImagePitchMeta{}, err
	}

	hasHTML := htmlData != ""
	var htmlBytes int64
	if hasHTML {
		rawHTML := []byte(htmlData)
		htmlBytes = int64(len(rawHTML))
		if err := writeFileAtomic(pitchDir, htmlName, rawHTML); err != nil {
			cleanup()
			return AgentImagePitchMeta{}, err
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	cleanNote := trimAndCapNote(note)
	metaFile := pitchMetaFile{
		Version:   nextVersion,
		Note:      cleanNote,
		HasHTML:   hasHTML,
		Width:     width,
		Height:    height,
		ImageSize: int64(len(pngData)),
		HTMLBytes: htmlBytes,
		CreatedAt: now,
	}
	metaEncoded, err := json.Marshal(metaFile)
	if err != nil {
		cleanup()
		return AgentImagePitchMeta{}, err
	}
	if err := writeFileAtomic(pitchDir, metaName, metaEncoded); err != nil {
		cleanup()
		return AgentImagePitchMeta{}, err
	}

	out := AgentImagePitchMeta{
		Version:   nextVersion,
		Note:      cleanNote,
		HasHTML:   hasHTML,
		Width:     width,
		Height:    height,
		ImageSize: int64(len(pngData)),
		HTMLBytes: htmlBytes,
		CreatedAt: now,
		ImagePath: filepath.Join(s.dir, agentID, pitchDirName, pngName),
	}
	if hasHTML {
		out.HTMLPath = filepath.Join(s.dir, agentID, pitchDirName, htmlName)
	}
	return out, nil
}

// OpenPitchImage opens the stored PNG for pitch version (positive int or "latest"). Caller must close File.
func (s *AgentImages) OpenPitchImage(agentID, imageID, version string) (*OpenedAgentImageFile, error) {
	if !agentImageName.MatchString(imageID) {
		return nil, ErrAgentImageNotFound
	}
	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageNotFound
	}
	if err != nil {
		return nil, err
	}
	defer folder.Close()

	if _, _, err := verifyExistingImage(folder, imageID); err != nil {
		return nil, err
	}

	stem := imageStem(imageID)
	verNum, err := s.resolvePitchVersion(folder, agentID, stem, version)
	if err != nil {
		return nil, err
	}
	pitchDir, err := openExistingFolder(folder, stem+".pitches")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImagePitchNotFound
	}
	if err != nil {
		return nil, err
	}
	defer pitchDir.Close()

	f, size, err := openRegularFile(pitchDir, fmt.Sprintf("v%d.png", verNum), MaxAgentImageBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImagePitchNotFound
	}
	if err != nil {
		return nil, err
	}

	var header [8]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = f.Close()
		return nil, err
	}
	if agentImageExtension(header[:n]) != "png" {
		_ = f.Close()
		return nil, ErrAgentImagePitchNotFound
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &OpenedAgentImageFile{
		File:        f,
		ContentType: "image/png",
		Size:        size,
	}, nil
}

// OpenPitchHTML opens the stored HTML for pitch version (positive int or "latest"). Caller must close File.
func (s *AgentImages) OpenPitchHTML(agentID, imageID, version string) (*OpenedAgentImageFile, error) {
	if !agentImageName.MatchString(imageID) {
		return nil, ErrAgentImageNotFound
	}
	folder, err := s.openAgentFolder(agentID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImageNotFound
	}
	if err != nil {
		return nil, err
	}
	defer folder.Close()

	if _, _, err := verifyExistingImage(folder, imageID); err != nil {
		return nil, err
	}

	stem := imageStem(imageID)
	verNum, err := s.resolvePitchVersion(folder, agentID, stem, version)
	if err != nil {
		return nil, err
	}
	pitchDir, err := openExistingFolder(folder, stem+".pitches")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImagePitchNotFound
	}
	if err != nil {
		return nil, err
	}
	defer pitchDir.Close()

	f, size, err := openRegularFile(pitchDir, fmt.Sprintf("v%d.html", verNum), MaxPitchHTMLBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrAgentImagePitchNotFound
	}
	if err != nil {
		return nil, err
	}
	return &OpenedAgentImageFile{
		File:        f,
		ContentType: "text/html; charset=utf-8",
		Size:        size,
	}, nil
}

func (s *AgentImages) resolvePitchVersion(folder *os.Root, agentID, stem, version string) (int, error) {
	if version == "latest" {
		pitches := s.listPitches(folder, agentID, stem)
		if len(pitches) == 0 {
			return 0, ErrAgentImagePitchNotFound
		}
		return pitches[len(pitches)-1].Version, nil
	}
	if !pitchVersionRe.MatchString(version) {
		return 0, ErrAgentImagePitchNotFound
	}
	v, err := strconv.Atoi(version)
	if err != nil || v < 1 || v > MaxPitchesPerImage {
		return 0, ErrAgentImagePitchNotFound
	}
	return v, nil
}

func (s *AgentImages) listPitches(folder *os.Root, agentID, stem string) []AgentImagePitchMeta {
	pitchDirName := stem + ".pitches"
	pitchDir, err := openExistingFolder(folder, pitchDirName)
	if err != nil {
		return nil
	}
	defer pitchDir.Close()

	entries, err := fs.ReadDir(pitchDir.FS(), ".")
	if err != nil {
		return nil
	}
	var out []AgentImagePitchMeta
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		m := pitchMetaFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		verNum, err := strconv.Atoi(m[1])
		if err != nil || verNum < 1 || verNum > MaxPitchesPerImage {
			continue
		}
		mf, _, err := openRegularFile(pitchDir, e.Name(), maxPitchMetaBytes)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(mf, maxPitchMetaBytes+1))
		_ = mf.Close()
		if err != nil || len(raw) > maxPitchMetaBytes {
			continue
		}
		var pm pitchMetaFile
		if err := json.Unmarshal(raw, &pm); err != nil || pm.Version != verNum {
			continue
		}

		pngName := fmt.Sprintf("v%d.png", verNum)
		pinfo, err := pitchDir.Lstat(pngName)
		if err != nil || !pinfo.Mode().IsRegular() || pinfo.Size() > MaxAgentImageBytes {
			continue
		}
		entry := AgentImagePitchMeta{
			Version:   pm.Version,
			Note:      pm.Note,
			HasHTML:   pm.HasHTML,
			Width:     pm.Width,
			Height:    pm.Height,
			ImageSize: pinfo.Size(),
			HTMLBytes: pm.HTMLBytes,
			CreatedAt: pm.CreatedAt.UTC().Truncate(time.Second),
			ImagePath: filepath.Join(s.dir, agentID, pitchDirName, pngName),
		}
		if pm.HasHTML {
			htmlName := fmt.Sprintf("v%d.html", verNum)
			if hinfo, err := pitchDir.Lstat(htmlName); err == nil && hinfo.Mode().IsRegular() && hinfo.Size() <= MaxPitchHTMLBytes {
				entry.HTMLBytes = hinfo.Size()
				entry.HTMLPath = filepath.Join(s.dir, agentID, pitchDirName, htmlName)
			} else {
				entry.HasHTML = false
				entry.HTMLBytes = 0
			}
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b AgentImagePitchMeta) int {
		return a.Version - b.Version
	})
	return out
}

func readCaptureMeta(folder *os.Root, stem string) (captureMetaFile, bool) {
	f, _, err := openRegularFile(folder, stem+".meta.json", maxCaptureMetaBytes)
	if err != nil {
		return captureMetaFile{}, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCaptureMetaBytes+1))
	if err != nil || len(raw) > maxCaptureMetaBytes {
		return captureMetaFile{}, false
	}
	var cm captureMetaFile
	if err := json.Unmarshal(raw, &cm); err != nil {
		return captureMetaFile{}, false
	}
	if cm.ColorScheme != "" && cm.ColorScheme != "light" && cm.ColorScheme != "dark" {
		cm.ColorScheme = ""
	}
	return cm, true
}

func verifyExistingImage(folder *os.Root, imageID string) (width, height int, err error) {
	f, _, err := openRegularFile(folder, imageID, MaxAgentImageBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, ErrAgentImageNotFound
	}
	if err != nil {
		return 0, 0, ErrAgentImageNotFound
	}
	defer f.Close()

	var header [8]byte
	n, err := io.ReadFull(f, header[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, 0, err
	}
	ext := agentImageExtension(header[:n])
	if ext == "" || !strings.HasSuffix(imageID, "."+ext) {
		return 0, 0, ErrAgentImageNotFound
	}
	if _, err := f.Seek(0, io.SeekStart); err == nil {
		if cfg, _, err := image.DecodeConfig(f); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			width, height = cfg.Width, cfg.Height
		}
	}
	return width, height, nil
}

func openRegularFile(dir *os.Root, name string, maxBytes int64) (*os.File, int64, error) {
	linfo, err := dir.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !linfo.Mode().IsRegular() || linfo.Size() > maxBytes {
		return nil, 0, fs.ErrNotExist
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, 0, err
	}
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) || finfo.Size() > maxBytes {
		_ = f.Close()
		return nil, 0, fs.ErrNotExist
	}
	return f, finfo.Size(), nil
}

func writeFileAtomic(dir *os.Root, name string, data []byte) error {
	tmpID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	tmpName := ".tmp-" + tmpID.String()
	f, err := dir.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = dir.Remove(tmpName)
		return err
	}
	if err := dir.Rename(tmpName, name); err != nil {
		_ = dir.Remove(tmpName)
		return err
	}
	return nil
}
