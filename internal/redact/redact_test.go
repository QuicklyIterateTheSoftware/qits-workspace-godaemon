package redact

import (
	"net/url"
	"strings"
	"testing"
)

// Synthetic, obviously fake values only.
const (
	fakeToken  = "qits_tok_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fakeToken2 = "qits_tok_abc-DEF_0123456789abcdefghijklmnopqrstuvwxy"
	fakeSecret = "fake-secret-value-0123456789"
)

func TestTokenPatternIsPinned(t *testing.T) {
	if TokenPattern != `qits_tok_[A-Za-z0-9_-]{43}` {
		t.Fatalf("TokenPattern = %q", TokenPattern)
	}
	if len(fakeToken) != len(TokenPrefix)+TokenBodyLength || len(fakeToken2) != len(fakeToken) {
		t.Fatalf("fixture tokens have the wrong length")
	}
}

func TestTokensMaskedWithSameByteLength(t *testing.T) {
	in := `{"out":"QITS_TOKEN=` + fakeToken + `\nalso ` + fakeToken2 + `"}`
	got := Tokens(in)
	if len(got) != len(in) {
		t.Fatalf("length changed: %d -> %d", len(in), len(got))
	}
	if strings.Contains(got, fakeToken) || strings.Contains(got, fakeToken2) {
		t.Fatalf("token survived: %s", got)
	}
	want := "qits_tok_" + strings.Repeat("*", 43)
	if strings.Count(got, want) != 2 {
		t.Fatalf("expected two masked tokens in %s", got)
	}
}

func TestValuesMasked(t *testing.T) {
	r := New(fakeSecret)
	in := "Authorization: Bearer " + fakeSecret + " and again " + fakeSecret
	got := r.String(in)
	if len(got) != len(in) || strings.Contains(got, fakeSecret) {
		t.Fatalf("got %q", got)
	}
	if !strings.Contains(got, strings.Repeat("*", len(fakeSecret))) {
		t.Fatalf("expected mask in %q", got)
	}
}

func TestLongestValueFirst(t *testing.T) {
	short := "fake-secret-0123"
	long := short + "-and-more-0123"
	got := New(short, long).String("x " + long + " y")
	if got != "x "+strings.Repeat("*", len(long))+" y" {
		t.Fatalf("got %q", got)
	}
}

func TestShortAndEmptyValuesIgnored(t *testing.T) {
	r := New("", "short-value", "fifteen-bytes!!")
	in := "short-value fifteen-bytes!! stays"
	if got := r.String(in); got != in {
		t.Fatalf("got %q", got)
	}
}

func TestURLEscapedFormMasked(t *testing.T) {
	value := "fake+secret/with chars@0123"
	r := New(value)
	for _, form := range []string{url.QueryEscape(value), url.PathEscape(value)} {
		in := "http://agent:" + form + "@proxy:3128"
		got := r.String(in)
		if len(got) != len(in) || strings.Contains(got, form) {
			t.Fatalf("escaped form %q survived: %q", form, got)
		}
	}
}

func TestNilRedactorMasksTokens(t *testing.T) {
	var r *Redactor
	in := "token " + fakeToken + " and " + fakeSecret
	got := r.String(in)
	if strings.Contains(got, fakeToken) || !strings.Contains(got, fakeSecret) || len(got) != len(in) {
		t.Fatalf("got %q", got)
	}
}

func TestUnrelatedTextUnchanged(t *testing.T) {
	r := New(fakeSecret)
	for _, in := range []string{"", "plain text", "qits_tok_tooShort", `{"type":"assistant","message":"héllo ✓"}`} {
		if got := r.String(in); got != in {
			t.Fatalf("%q changed to %q", in, got)
		}
	}
}

func TestFromEnviron(t *testing.T) {
	environ := []string{
		"QITS_TOKEN=" + fakeToken,
		"QITS_TOKEN_SUBJECT=agent-subject-name-not-secret",
		"QITS_DELIVERY_TOKEN=fake-delivery-token-000000",
		"QITS_MCP_HEADER_0=Bearer fake-mcp-header-000000",
		"HTTPS_PROXY=http://agent:fake%2Bproxy%2Fpassword00@127.0.0.1:3128",
		"HOME=/home/someone-with-a-long-name",
		"NOEQUALS",
	}
	r := FromEnviron(environ)
	in := strings.Join([]string{
		"fake-delivery-token-000000",
		"Bearer fake-mcp-header-000000",
		"fake+proxy/password00",
		"fake%2Bproxy%2Fpassword00",
	}, " ")
	got := r.String(in)
	if strings.Trim(strings.ReplaceAll(got, " ", ""), "*") != "" {
		t.Fatalf("secret survived: %q", got)
	}
	for _, kept := range []string{"agent-subject-name-not-secret", "/home/someone-with-a-long-name"} {
		if r.String(kept) != kept {
			t.Fatalf("%q was masked", kept)
		}
	}
}

func TestTrailingPartial(t *testing.T) {
	r := New(fakeSecret)
	cases := []struct {
		in   string
		want int
	}{
		{"plain text", 0},
		{"ends with q", 1},
		{"ends with qits_t", 6},
		{"ends with qits_tok_", 9},
		{"ends with " + fakeToken[:30], 30},
		{"ends with " + fakeToken[:51], 51},
		{"ends with whole " + fakeToken, 0},
		{"ends with fake-secret-val", len("fake-secret-val")},
	}
	for _, c := range cases {
		if got := r.TrailingPartial([]byte(c.in)); got != c.want {
			t.Errorf("TrailingPartial(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	var none *Redactor
	if got := none.TrailingPartial([]byte("x fake-secret-val")); got != 0 {
		t.Errorf("nil redactor held back %d", got)
	}
}
