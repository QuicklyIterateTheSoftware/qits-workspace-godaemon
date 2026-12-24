package redact

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const planted = "hunter2-Planted"

// Everything the relay of qits-5126 must catch: the form, and what must still be there.
// Values in the forms of real secrets are put together from parts: a forge refuses a push that holds
// one, made up or not (qits-5198).
func TestStrictMasksTheFormsThatTextMisses(t *testing.T) {
	r := New("the-daemons-own-secret-value")
	for text, keeps := range map[string]string{
		"user: bob\npassword: hunter2-Planted\nport: 80":                                                  "port: 80",
		"AWS_SECRET_ACCESS_KEY=hunter2-Planted region=eu":                                                 "region=eu",
		"aws_access_key_id: hunter2-Planted":                                                              "aws_access_key_id",
		"pwd=hunter2-Planted&x":                                                                           "pwd=",
		"password=two hunter2-Planted":                                                                    "password=",
		"password=two hunter2-Planted user=bob":                                                           "user=bob",
		`body {\"token\":\"hunter2-Planted\",\"user\":\"bob\"}`:                                           `\"user\":\"bob\"`,
		`{\\\"api_key\\\": \\\"hunter2-Planted\\\"}`:                                                      "api_key",
		`{"clientSecret" : "with \" quote hunter2-Planted", "n": 1}`:                                      `"n": 1`,
		`{"passwords": ["a", "hunter2-Planted"], "n": 1}`:                                                 `"n": 1`,
		"{Password:hunter2-Planted User:bob}":                                                             "User:bob",
		"Cookie: a=b; session=hunter2-Planted\nHost: x":                                                   "Host: x",
		"set-cookie=sid=hunter2-Planted; Path=/":                                                          "set-cookie",
		"Authorization: Digest username=x, response=hunter2-Planted":                                      "Authorization",
		"map[Authorization:[Bearer hunter2-Planted]]":                                                     "Authorization",
		"curl -H 'authorization: hunter2-Planted'":                                                        "curl",
		"psql --password hunter2-Planted -h db":                                                           "-h db",
		"tool --api-key 'x hunter2-Planted' run":                                                          "run",
		"GET /x?access_token=hunter2-Planted HTTP/1.1":                                                    "HTTP/1.1",
		"GET /x?user%5Bpassword%5D%3Dy&passwd%3Dhunter2-Planted HTTP/1.1":                                 "GET /x?",
		"dial postgres://bob:hunter2-Planted@db/x":                                                        "@db/x",
		"dsn bob:hunter2-Planted@tcp(db:3306)/x":                                                          "tcp(db:3306)",
		"key gl" + "pat-hunter2-Planted-0123 end":                                                         "end",
		"key xo" + "xb-hunter2-Planted end":                                                               "end",
		"key sk" + "-proj-hunter2-Planted-0123 end":                                                       "end",
		"a\n-----BEGIN RSA PRIV" + "ATE KEY-----\nhunter2-Planted\n-----END RSA PRIV" + "ATE KEY-----\nb": "\nb",
		"-----BEGIN OPENSSH PRIV" + "ATE KEY-----\nhunter2-Planted":                                       "",
		"hunter2-Planted\n-----END PRIV" + "ATE KEY-----\nb":                                              "\nb",
		"passphrase is not masked, passphrase = `hunter2-Planted` is":                                     "is not masked",
		"Basic aHVudGVyMi1QbGFudGVk":                                                                      "Basic",
		"sent the-daemons-own-secret-value to host":                                                       "to host",
	} {
		got := r.Strict(text, 1<<10)
		if strings.Contains(got, planted) || strings.Contains(got, "aHVudGVyMi1") || strings.Contains(got, "own-secret-value") {
			t.Errorf("%q still holds the secret: %q", text, got)
		}
		if !strings.Contains(got, keeps) {
			t.Errorf("%q lost %q: %q", text, keeps, got)
		}
	}
	for _, text := range []string{"key AK" + "IAIOSFODNN7EXAMPLE end", "eyJhbGciOi.eyJzdWIi.abc_-9"} {
		if got := r.Strict(text, 1<<10); strings.Contains(got, "IOSFODNN") || strings.Contains(got, "eyJzdWIi") {
			t.Errorf("%q", got)
		}
	}
}

func TestStrictKeepsOrdinaryText(t *testing.T) {
	for _, text := range []string{"", "GET /api/items 200 in 12ms", "https://example.org:8443/a?b=c", "keyboard: us",
		"main.go:12: undefined: x", "Grüße, 世界", "git@github.com:qits/x.git", "the tokenizer is ready"} {
		if got := (*Redactor)(nil).Strict(text, 1<<10); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
}

func TestStrictCutsAfterItMasks(t *testing.T) {
	r := New()
	secret := "password: " + strings.Repeat("hunter2 ", 40)
	for _, length := range []int{0, 100, 900, 990, 1100, 32<<10 - 200, 32 << 10, 64 << 10, 200 << 10} {
		for _, limit := range []int{200, 1 << 10, 8 << 10} {
			filler := strings.Repeat("a line of text\n", length/15+1)[:length]
			for _, text := range []string{filler + "\n" + secret + "\n" + filler, filler + secret, secret + "\n" + filler} {
				got := r.Strict(text, limit)
				if strings.Contains(got, "hunter2") || len(got) > limit {
					t.Fatalf("length %d, limit %d: %d bytes, %q", length, limit, len(got), got)
				}
			}
		}
	}
	// Masks shrink a window, and must not pull a halved secret into sight.
	many := strings.Repeat("password: "+strings.Repeat("x", 990)+"\n", 31)
	pad := strings.Repeat("y", 32<<10-len(many)-12)
	text := many + pad + "\nAK" + "IAIOSFODNN7EXAMPLE " + strings.Repeat("z ", 40<<10)
	if got := r.Strict(text, 8<<10); strings.Contains(got, "AKIA") {
		t.Errorf("a halved key is left: %q", got)
	}
	text = strings.Repeat("z ", 40<<10) + "\npassword: " + strings.Repeat("hunter2 ", 100)
	text += strings.Repeat("\npassword: "+strings.Repeat("x", 990), (32<<10-400)/1001)
	if got := r.Strict(text, 8<<10); strings.Contains(got, "hunter2") {
		t.Errorf("the rest of a password is left: %q", got)
	}
}

func TestSecretName(t *testing.T) {
	for name, want := range map[string]bool{"password": true, "db.Pass_wd": true, "http.request.header.authorization": true,
		"API-Key": true, "aws.access_key": true, "x.private key": true, "set-cookie": true, "input_tokens": true,
		"http.method": false, "keyboard": false, "": false, "exception.message": false} {
		if SecretName(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
}

// The relay's limits count on this: no text costs more than a few hundredths of a second.
func TestStrictIsBounded(t *testing.T) {
	for _, piece := range []string{"password", "password=", "a:b@", "://", "-----BEGIN PRIV" + "ATE KEY", "token: x ", "\\\"", "secret=[{(", "bearer ", "--token "} {
		text := strings.Repeat(piece, 1<<20/len(piece))
		begin := time.Now()
		got := New().Strict(text, 8<<10)
		if took := time.Since(begin); took > 2*time.Second {
			t.Errorf("%q takes %s", piece, took)
		} else if testing.Verbose() {
			fmt.Printf("%-24q %8s, %d bytes\n", piece, took.Round(time.Microsecond), len(got))
		}
	}
}

func BenchmarkStrict(b *testing.B) {
	for name, text := range map[string]string{
		"plain":  strings.Repeat("GET /api/items answered 200 in 12ms. ", 28),
		"secret": strings.Repeat("password: x user=bob key postgres://a:b@c/d ", 23)} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				New().Strict(text, 1<<10)
			}
		})
	}
}
