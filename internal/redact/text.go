package redact

import (
	"regexp"
	"slices"
	"strings"
)

// MaxText is the most bytes of one text that Text keeps.
const MaxText = 2 << 10

const (
	textMask = "***"
	// textWindow is what Text reads of each end of a longer text. It is far more than Text keeps, so
	// a secret that the window halves is cut away.
	textWindow = 32 << 10
)

var (
	urlUserInfo = regexp.MustCompile(`://[^/\s]+@`)
	knownForms  = regexp.MustCompile(`\beyJ[\w-]+\.[\w-]+\.[\w-]*|\bsk-ant-[\w-]+|\bgh[pousr]_\w+|\bgithub_pat_\w+`)
	named       = regexp.MustCompile(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:basic|bearer)\s+|\bbearer\s+|[\w-]*(?:token|password|passwd|secret|api[_-]?key)(?:["']?\s*=\s*["']?|["']\s*:\s*["']))[^\s"'&]+`)
)

// URLUserInfo masks the user and password in URLs. It does not keep the length.
func URLUserInfo(s string) string {
	return urlUserInfo.ReplaceAllString(s, "://"+textMask+"@")
}

// Text is s for a log line: without the credentials it can tell, and at most MaxText bytes plus a
// mark where the middle is left out. It does not keep the length.
func (r *Redactor) Text(s string) string {
	clean := func(s string) string {
		s = URLUserInfo(r.String(s))
		s = knownForms.ReplaceAllLiteralString(s, textMask)
		return named.ReplaceAllString(s, "${1}"+textMask)
	}
	head, tail := s, s
	if len(s) > 2*textWindow {
		head, tail = clean(s[:textWindow]), clean(s[len(s)-textWindow:])
	} else if head = clean(s); len(head) <= MaxText {
		return head
	} else {
		tail = head
	}
	const half = MaxText / 2
	return strings.ToValidUTF8(head[:min(half, len(head))], "") + " [...] " +
		strings.ToValidUTF8(tail[max(0, len(tail)-half):], "")
}

// ForLog is FromEnviron that also knows every variable whose name says that it holds a secret. It is
// wider, as a log line has no reader that needs the text byte for byte.
func ForLog(environ []string) *Redactor {
	var values []string
	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		key = strings.ToUpper(key)
		if strings.HasSuffix(key, "_SUBJECT") || value == "" {
			continue
		}
		if strings.Contains(key, "TOKEN") || strings.Contains(key, "SECRET") || strings.Contains(key, "PASSWORD") {
			values = append(values, value)
		}
	}
	return New(slices.Concat(environSecrets(environ), values)...)
}
