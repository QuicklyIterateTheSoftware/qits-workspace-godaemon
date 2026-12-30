package signinmode

import (
	"net/url"
	"regexp"
	"strings"
)

const (
	// removed stands in a detail for what was cut out.
	removed = "[removed]"
	// pieceLength is how much of a secret counts as the secret: a CLI may print it shortened or wrapped.
	pieceLength = 8
	// opaqueLength is the length from which a word is cut although nothing is known of it: a token of a login that the
	// CLI printed and did not write. Words of a language are shorter; a long path is lost with it.
	opaqueLength = 24
)

var (
	anyURL     = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://\S*`)
	opaqueWord = regexp.MustCompile(`[^\s"'<>(){}\[\],;]+`)
)

// scrubbed is text without secrets, without URLs and without words long enough to be a token. Whitespace inside a secret
// does not hide it, as a terminal wraps long lines.
func scrubbed(text string, secrets []string) string {
	cut := make([]bool, len(text))
	mark := func(from, to int) {
		for i := from; i < to; i++ {
			cut[i] = true
		}
	}

	pieces := map[string]bool{}
	for _, secret := range secrets {
		secret = withoutSpace(secret)
		for i := 0; i+pieceLength <= len(secret); i++ {
			pieces[secret[i:i+pieceLength]] = true
		}
		if secret != "" && len(secret) < pieceLength {
			for at := 0; ; {
				i := strings.Index(text[at:], secret)
				if i < 0 {
					break
				}
				mark(at+i, at+i+len(secret))
				at += i + len(secret)
			}
		}
	}
	var dense []byte
	var where []int
	for i := range len(text) {
		if !isSpace(text[i]) {
			dense = append(dense, text[i])
			where = append(where, i)
		}
	}
	for i := 0; i+pieceLength <= len(dense); i++ {
		if pieces[string(dense[i:i+pieceLength])] {
			for _, at := range where[i : i+pieceLength] {
				cut[at] = true
			}
		}
	}

	for _, at := range anyURL.FindAllStringIndex(text, -1) {
		mark(at[0], at[1])
	}
	long := -1 // the end of the last long word
	for _, at := range opaqueWord.FindAllStringIndex(text, -1) {
		isLong := at[1]-at[0] >= opaqueLength
		// A terminal wraps, so what begins the line behind a long word can be the rest of it.
		if isLong || (long >= 0 && isLineBreak(text[long:at[0]])) {
			mark(at[0], at[1])
		}
		long = -1
		if isLong {
			long = at[1]
		}
	}

	var out strings.Builder
	for i := range len(text) {
		switch {
		case !cut[i]:
			out.WriteByte(text[i])
		case i == 0 || !cut[i-1]:
			out.WriteString(removed)
		}
	}
	return strings.ToValidUTF8(out.String(), "")
}

// isLineBreak: one line ends here, and nothing else stands between.
func isLineBreak(between string) bool {
	return strings.Count(between, "\n") == 1 && strings.TrimSpace(between) == ""
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

func withoutSpace(s string) string { return strings.Join(strings.Fields(s), "") }

// formsOf are the forms in which a CLI may repeat the person's code: whole, and the values of a pasted callback URL or of
// Claude's code#state, each also decoded and encoded.
func formsOf(code string) []string {
	forms := []string{code}
	for _, part := range strings.FieldsFunc(code, func(r rune) bool { return strings.ContainsRune("?&# ", r) }) {
		if name, value, ok := strings.Cut(part, "="); ok && value != "" && !strings.Contains(name, "://") {
			part = value
		}
		if len(part) < 4 || strings.Contains(part, "://") {
			continue
		}
		forms = append(forms, part, url.QueryEscape(part))
		if plain, err := url.QueryUnescape(part); err == nil {
			forms = append(forms, plain)
		}
	}
	return forms
}

// secretsOfURL are the values of the sign-in URL that are no plain words. The URL itself is cut wherever it stands.
func secretsOfURL(address string) []string {
	u, err := url.Parse(address)
	if err != nil {
		return nil
	}
	var secrets []string
	for _, values := range u.Query() {
		for _, value := range values {
			if len(value) >= pieceLength && !strings.ContainsAny(value, " :/") {
				secrets = append(secrets, value)
			}
		}
	}
	return secrets
}
