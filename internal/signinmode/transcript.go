package signinmode

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Transcript is what a login CLI printed so far. Output arrives in chunks that may cut a line, an escape sequence or a URL
// anywhere, so every reading is made over the whole of it, and a URL counts only once whitespace follows. Ported from
// internal/signin of qits-system-runner-godaemon, which has the measured transcripts. It never prints itself.
//
// Not safe for concurrent use.
type Transcript struct {
	raw []byte
}

const (
	// transcriptKeep is the tail that is kept, so that a CLI that never stops printing cannot fill the memory.
	transcriptKeep = 64 * 1024
	// detailMax is the longest detail, in characters.
	detailMax = 300

	// claudePrompt and agyPrompt have no newline behind them and the code is not echoed, so the CLI's next words land on
	// the same line.
	claudePrompt = "Paste code here if prompted >"
	agyPrompt    = "Paste the authorization code (or full callback URL) and press Enter:"

	// claudeVoiceScope is requested on Claude OAuth sign-in so /voice call works without a later scope upgrade.
	claudeVoiceScope = "user:voice"
)

var (
	oscEscape = regexp.MustCompile("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	csiEscape = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]")
	feEscape  = regexp.MustCompile("\x1b[@-Z\\\\-_]?")
	controls  = regexp.MustCompile("[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
	claudeURL = regexp.MustCompile(`visit:\s*(https://\S+)\s`)
	firstURL  = regexp.MustCompile(`(https://\S+)\s`)
)

func (t *Transcript) String() string   { return "Transcript" }
func (t *Transcript) GoString() string { return t.String() }

// Append adds a chunk and keeps the last transcriptKeep bytes, in whole characters.
func (t *Transcript) Append(chunk []byte) {
	t.raw = append(t.raw, chunk...)
	if len(t.raw) > transcriptKeep {
		cut := len(t.raw) - transcriptKeep
		for cut < len(t.raw) && !utf8.RuneStart(t.raw[cut]) {
			cut++
		}
		t.raw = append([]byte(nil), t.raw[cut:]...)
	}
}

// text is the transcript as a person would read it: no escapes, a carriage return is a line break.
func (t *Transcript) text() string {
	s := strings.ReplaceAll(string(t.raw), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = oscEscape.ReplaceAllString(s, "")
	s = csiEscape.ReplaceAllString(s, "")
	s = feEscape.ReplaceAllString(s, "")
	return controls.ReplaceAllString(s, "")
}

// SignInURL is the address where the person signs in, once it is whole: Claude's on its visit: line, else the first one.
func (t *Transcript) SignInURL(harness string) (string, bool) {
	pattern := firstURL
	if harness == harnessClaude {
		pattern = claudeURL
	}
	found := pattern.FindStringSubmatch(t.text())
	if found == nil {
		return "", false
	}
	if u, err := url.Parse(found[1]); err != nil || u.Host == "" {
		return "", false
	}
	return found[1], true
}

// withClaudeVoiceScope ensures a Claude OAuth authorize URL carrying a scope query parameter includes user:voice,
// leaving all other query parameters untouched.
func withClaudeVoiceScope(harness, address string) string {
	if harness != harnessClaude {
		return address
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" || !strings.HasSuffix(u.Path, "/oauth/authorize") || u.RawQuery == "" {
		return address
	}
	parts := strings.Split(u.RawQuery, "&")
	scopeIdx := -1
	var scopeKey, scopeRawVal string
	for i, part := range parts {
		key, rawVal, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		decodedKey, err := url.QueryUnescape(key)
		if err != nil || decodedKey != "scope" {
			continue
		}
		decodedVal, err := url.QueryUnescape(rawVal)
		if err != nil {
			continue
		}
		scopes := strings.Fields(decodedVal)
		if slices.Contains(scopes, claudeVoiceScope) {
			return address
		}
		if scopeIdx < 0 && len(scopes) > 0 {
			scopeIdx, scopeKey, scopeRawVal = i, key, rawVal
		}
	}
	if scopeIdx < 0 {
		return address
	}
	sep := "+"
	if strings.Contains(scopeRawVal, "%20") && !strings.Contains(scopeRawVal, "+") {
		sep = "%20"
	}
	if !strings.HasSuffix(scopeRawVal, "+") && !strings.HasSuffix(scopeRawVal, "%20") {
		scopeRawVal += sep
	}
	parts[scopeIdx] = scopeKey + "=" + scopeRawVal + url.QueryEscape(claudeVoiceScope)
	u.RawQuery = strings.Join(parts, "&")
	return u.String()
}

// Detail is the last words of the CLI without any of secrets, or "" when nothing is left to read. What it said until it gave
// the address, if it did, says nothing of a failure.
func (t *Transcript) Detail(address string, secrets []string) string {
	said := t.text()
	if _, after, ok := strings.Cut(said, address); ok && address != "" {
		said = after
	}
	said = strings.NewReplacer(claudePrompt, "\n", agyPrompt, "\n").Replace(said)
	lines := strings.Split(scrubbed(said, secrets), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.Trim(strings.ReplaceAll(line, removed, ""), " .,:;'\"") == "" {
			return ""
		}
		if r := []rune(line); len(r) > detailMax {
			line = string(r[:detailMax])
		}
		return line
	}
	return ""
}
