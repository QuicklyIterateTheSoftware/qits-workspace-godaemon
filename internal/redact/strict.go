package redact

import (
	"regexp"
	"strings"
)

// strictEdge is what Strict gives up at the beginning of the tail's window: the rest of a secret whose
// beginning is outside is not recognised, and masks behind it can move it into what is kept. A secret that
// the head's window halves is masked by its beginning, or is the last word, which is given up.
const strictEdge = 2 << 10

// form is a kind of secret with a fixed shape. It is looked for only when the text has one of its marks.
type form struct {
	marks []string
	shape *regexp.Regexp
	mask  string
}

const (
	keyBlockEnd = `-----END [A-Z0-9 ]*PRIVATE KEY[A-Z ]*-----`
	stems       = `token|password|passwd|pwd|passphrase|secret|credential|authorization|cookie|(?:api|access|private)[_. -]?key`
)

var (
	forms = []form{
		{[]string{"PRIVATE KEY"}, regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY.*?(?:` + keyBlockEnd + `|\z)`), textMask},
		// The end of a block whose beginning is in another text.
		{[]string{"PRIVATE KEY"}, regexp.MustCompile(`(?s)\A.*` + keyBlockEnd), textMask},
		{[]string{"@"}, regexp.MustCompile(`[\w.%+-]+:[^\s@/"']+@`), textMask + "@"},
		{[]string{"eyJ", "sk-ant-", "gh", "github_pat_"}, knownForms, textMask},
		{[]string{"AKIA", "ASIA"}, regexp.MustCompile(`\bA(?:KI|SI)A[0-9A-Z]{12,}`), textMask},
		{[]string{"gl"}, regexp.MustCompile(`\bgl[a-z]{2,6}-[\w-]{10,}`), textMask},
		{[]string{"xox", "xapp-"}, regexp.MustCompile(`\b(?:xox[a-z]|xapp)-[\w-]+`), textMask},
		{[]string{"sk-", "sk_", "rk_"}, regexp.MustCompile(`\b(?:sk-|[sr]k_(?:live|test)_)[\w-]{16,}`), textMask},
		{[]string{"AIza"}, regexp.MustCompile(`\bAIza[\w-]{30,}`), textMask},
		{[]string{"npm_"}, regexp.MustCompile(`\bnpm_\w{30,}`), textMask},
	}
	scheme = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[\w.~+/=-]{8,}`)
	// secretName is a name that says it holds a secret, up to its value.
	secretName = regexp.MustCompile(`(?i)(` + stems + `)[\w.-]*(?:\\*["'` + "`" + `])?\]?\s*(?:=>|:=|[:=]|%3[ad])\s*`)
	secretFlag = regexp.MustCompile(`(?i)(?:^|\s)--?[\w-]*(` + stems + `)[\w-]*[ \t]+`)
	stemMarks  = []string{"token", "passw", "pwd", "passphrase", "secret", "credential", "authorization", "cookie", "key"}
	nameParts  = []string{"token", "password", "passwd", "pwd", "passphrase", "secret", "credential", "authorization",
		"cookie", "apikey", "accesskey", "privatekey"}
	nameFiller = strings.NewReplacer("_", "", "-", "", ".", "", " ", "")
)

// SecretName reports whether an attribute of this name is taken to hold a secret, whatever its value is.
func SecretName(name string) bool {
	return containsAny(nameFiller.Replace(strings.ToLower(name)), nameParts)
}

// Strict is Text for what other people's programs say: it masks more forms, rather too much than too
// little, and keeps at most limit bytes, the head and the tail. It cannot tell a secret in a sentence,
// one of an unknown form, or one that is split over two texts. limit may be up to 8 KiB.
func (r *Redactor) Strict(s string, limit int) string {
	const gap = " [...] "
	var head, tail string
	if len(s) > 2*textWindow {
		head = r.strict(s[:textWindow])
		head = head[:strings.LastIndexAny(head, " \t\r\n")+1]
		tail = r.strict(s[len(s)-textWindow:])
		tail = tail[min(len(tail), strictEdge):]
		if at := strings.IndexAny(tail, " \t\r\n"); at >= 0 {
			tail = tail[at:]
		} else {
			tail = ""
		}
	} else if head = r.strict(s); len(head) <= limit {
		return strings.ToValidUTF8(head, "")
	} else {
		tail = head
	}
	half := max(0, limit-len(gap)) / 2
	return strings.ToValidUTF8(head[:min(half, len(head))], "") + gap[:min(len(gap), limit)] +
		strings.ToValidUTF8(tail[max(0, len(tail)-half):], "")
}

func (r *Redactor) strict(s string) string {
	s = r.String(s)
	if strings.Contains(s, "://") {
		s = URLUserInfo(s)
	}
	for _, f := range forms {
		if containsAny(s, f.marks) {
			s = f.shape.ReplaceAllLiteralString(s, f.mask)
		}
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "bearer") || strings.Contains(low, "basic") {
		s = scheme.ReplaceAllString(s, "${1} "+textMask)
	}
	if containsAny(low, stemMarks) {
		s = maskValues(maskValues(s, secretFlag, true), secretName, false)
	}
	return s
}

// maskValues masks the value behind each match of name. A value without quotes is one word, or else as
// long as the first group of name tells.
func maskValues(s string, name *regexp.Regexp, word bool) string {
	var out strings.Builder
	done := 0
	for done < len(s) {
		at := name.FindStringSubmatchIndex(s[done:])
		if at == nil {
			break
		}
		start := done + at[1]
		stem := strings.ToLower(s[done+at[2] : done+at[3]])
		if word {
			stem = "token"
		}
		end := valueEnd(s, start, stem)
		out.WriteString(s[done:start])
		if end > start {
			out.WriteString(textMask)
		}
		done = end
	}
	if done == 0 {
		return s
	}
	out.WriteString(s[done:])
	return out.String()
}

// valueEnd is where the value that starts at i ends: a quoted one at its quote, a bracketed one at its
// bracket, any other after one word, after the words up to the next name, or with the line.
func valueEnd(s string, i int, stem string) int {
	open := i
	for open < len(s) && s[open] == '\\' {
		open++
	}
	if open < len(s) {
		switch s[open] {
		case '"', '\'', '`':
			return quoteEnd(s, open+1, s[open], open-i)
		case '[', '{', '(':
			return bracketEnd(s, open)
		}
	}
	line := len(s)
	if at := strings.IndexAny(s[i:], "\r\n"); at >= 0 {
		line = i + at
	}
	if stem == "authorization" || stem == "cookie" {
		return line
	}
	word := func(from int) int {
		if at := strings.IndexAny(s[from:line], " \t"); at >= 0 {
			return from + at
		}
		return line
	}
	end := word(i)
	if stem == "token" || strings.HasSuffix(stem, "key") {
		return end
	}
	for end < line {
		next := end
		for next < line && (s[next] == ' ' || s[next] == '\t') {
			next++
		}
		until := word(next)
		if strings.ContainsAny(s[next:until], "=:") {
			break
		}
		end = until
	}
	return end
}

// quoteEnd is behind the quote that closes what began with the same quote after depth backslashes.
func quoteEnd(s string, i int, quote byte, depth int) int {
	slashes := 0
	for ; i < len(s); i++ {
		switch {
		case s[i] == '\\':
			slashes++
			continue
		case s[i] == quote && slashes <= depth:
			return i + 1
		}
		slashes = 0
	}
	return len(s)
}

func bracketEnd(s string, i int) int {
	depth := 0
	for ; i < len(s); i++ {
		switch s[i] {
		case '[', '{', '(':
			depth++
		case ']', '}', ')':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return len(s)
}

func containsAny(s string, parts []string) bool {
	for _, part := range parts {
		if strings.Contains(s, part) {
			return true
		}
	}
	return false
}
