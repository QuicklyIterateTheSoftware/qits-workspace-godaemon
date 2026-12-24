// Package redact masks credentials in text that leaves the container, such as
// stored agent transcripts and command logs (qits-4720).
//
// Every replacement but those of Text and URLUserInfo is length-preserving in bytes: a masked secret becomes the
// same number of '*' bytes, so byte offsets computed over the raw text stay
// valid over the redacted text.
package redact

import (
	"net/url"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/secrets"
)

const (
	// TokenPrefix starts every opaque platform token minted by qits-idp.
	TokenPrefix = "qits_tok_"
	// TokenBodyLength is the length of the base64url(32 bytes) body after TokenPrefix.
	TokenBodyLength = 43
	// TokenPattern matches an opaque platform token.
	TokenPattern = `qits_tok_[A-Za-z0-9_-]{43}`
	// MinValueLength is the shortest secret value a Redactor masks; shorter
	// values would mask ordinary text.
	MinValueLength = 16
)

// TokenRegexp is the compiled TokenPattern.
var TokenRegexp = regexp.MustCompile(TokenPattern)

var maskedToken = TokenPrefix + strings.Repeat("*", TokenBodyLength)

// Tokens replaces every platform token in s with TokenPrefix followed by
// TokenBodyLength '*' bytes.
func Tokens(s string) string {
	if !strings.Contains(s, TokenPrefix) {
		return s
	}
	return TokenRegexp.ReplaceAllLiteralString(s, maskedToken)
}

// Redactor masks a fixed set of secret values, plus every platform token.
// A nil *Redactor masks platform tokens only.
type Redactor struct {
	forms []string // every literal form to mask, longest first
}

// New builds a Redactor from secret values. Empty values and values shorter
// than MinValueLength are ignored. Each value is also masked in its
// url.QueryEscape and url.PathEscape forms.
func New(values ...string) *Redactor {
	seen := make(map[string]struct{})
	var forms []string
	add := func(f string) {
		if _, ok := seen[f]; ok {
			return
		}
		seen[f] = struct{}{}
		forms = append(forms, f)
	}
	for _, v := range values {
		if len(v) < MinValueLength {
			continue
		}
		add(v)
		add(url.QueryEscape(v))
		add(url.PathEscape(v))
	}
	slices.SortStableFunc(forms, func(a, b string) int { return len(b) - len(a) })
	return &Redactor{forms: forms}
}

// String masks every secret value form and every platform token in s.
func (r *Redactor) String(s string) string {
	if r != nil {
		for _, f := range r.forms {
			if strings.Contains(s, f) {
				s = strings.ReplaceAll(s, f, strings.Repeat("*", len(f)))
			}
		}
	}
	return Tokens(s)
}

// TrailingPartial returns how many trailing bytes of b could be the start of a
// platform token or of a secret value form that continues past the end of b.
// A caller cutting text mid-line holds those bytes back so the next piece
// carries the whole secret.
func (r *Redactor) TrailingPartial(b []byte) int {
	longest := 0
	maxToken := min(len(b), len(TokenPrefix)+TokenBodyLength-1)
	for k := maxToken; k > 0; k-- {
		if isTokenPrefix(b[len(b)-k:]) {
			longest = k
			break
		}
	}
	if r == nil {
		return longest
	}
	for _, f := range r.forms {
		for k := min(len(b), len(f)-1); k > longest; k-- {
			if string(b[len(b)-k:]) == f[:k] {
				longest = k
				break
			}
		}
	}
	return longest
}

func isTokenPrefix(s []byte) bool {
	if len(s) <= len(TokenPrefix) {
		return string(s) == TokenPrefix[:len(s)]
	}
	if string(s[:len(TokenPrefix)]) != TokenPrefix {
		return false
	}
	for _, c := range s[len(TokenPrefix):] {
		if !isTokenByte(c) {
			return false
		}
	}
	return true
}

func isTokenByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

var proxyKeys = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"}

// FromEnviron builds a Redactor from an environment in os.Environ form: the
// values of secrets.DefaultKeys (except the *_SUBJECT names), of every
// secrets.MCPHeaderEnvPrefix variable, and the password of any proxy URL.
func FromEnviron(environ []string) *Redactor { return New(environSecrets(environ)...) }

func environSecrets(environ []string) []string {
	secretKeys := make(map[string]struct{})
	for _, k := range secrets.DefaultKeys() {
		if !strings.HasSuffix(k, "_SUBJECT") {
			secretKeys[k] = struct{}{}
		}
	}
	var values []string
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		if _, secret := secretKeys[key]; secret || strings.HasPrefix(key, secrets.MCPHeaderEnvPrefix) {
			values = append(values, value)
			continue
		}
		if slices.Contains(proxyKeys, key) {
			values = append(values, proxyPassword(value)...)
		}
	}
	return values
}

func proxyPassword(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return nil
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		return nil
	}
	out := []string{password}
	// The literal (still percent-encoded) password as written in the URL.
	if _, rest, found := strings.Cut(raw, "://"); found {
		authority, _, _ := strings.Cut(rest, "/")
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			if _, literal, hasColon := strings.Cut(authority[:at], ":"); hasColon && literal != password {
				out = append(out, literal)
			}
		}
	}
	return out
}
