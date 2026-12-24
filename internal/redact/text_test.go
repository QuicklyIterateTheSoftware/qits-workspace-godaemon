package redact

import (
	"strings"
	"testing"
)

func TestTextMasksWhatItCanTell(t *testing.T) {
	r := ForLog([]string{"QITS_WORKSPACE_DAEMON_TOKEN=" + fakeSecret, "SOME_TOKEN_SUBJECT=agent-subject-name-not-secret"})
	const secret = "hunter2-fake"
	for name, in := range map[string]string{
		"url":           "fatal: unable to access 'https://agent:" + secret + "@host/git/r.git/': 403",
		"url with an @": "https://agent:x@" + secret + "@host/r.git",
		"header":        "Authorization: Basic " + secret,
		"bearer":        "sent bearer " + secret,
		"assignment":    "MY_API_KEY=" + secret + " other",
		"query":         "GET https://host/x?a=1&access_token=" + secret + "&b=2",
		"json":          `{"password": "` + secret + `"}`,
		"claude":        "key sk" + "-ant-oat01-" + secret,
		"jwt":           "eyJhbGciOi.eyJ" + secret + ".sig",
		"environment":   "said " + fakeSecret,
		"platform":      "said " + fakeToken,
	} {
		got := r.Text(in)
		if strings.Contains(got, secret) || strings.Contains(got, fakeSecret) || strings.Contains(got, fakeToken) || !strings.Contains(got, "***") {
			t.Errorf("%s: %q", name, got)
		}
	}
	for _, in := range []string{
		"", "fatal: couldn't find remote ref refs/heads/ticket/qits-1", "error: invalid token: '<'",
		"To http://githost.dev.internal:8080/git/qits/qits-ci-service", "agent-subject-name-not-secret",
		"! [remote rejected] x -> x (pre-receive hook declined)",
	} {
		if got := r.Text(in); got != in {
			t.Errorf("%q changed to %q", in, got)
		}
	}
}

func TestTextIsBounded(t *testing.T) {
	// The secret lies across the edge of what is read, of what is kept, and in between.
	for _, before := range []int{0, MaxText/2 - 10, MaxText, textWindow - 10, 1 << 20} {
		for _, after := range []int{0, MaxText/2 - 10, textWindow - 10, 1 << 20} {
			got := New(fakeSecret).Text("first " + strings.Repeat("é", before/2) + fakeSecret + strings.Repeat("x", after) + " last")
			if len(got) > MaxText+10 || !strings.HasPrefix(got, "first ") || !strings.HasSuffix(got, " last") {
				t.Errorf("%d, %d: %d bytes", before, after, len(got))
			}
			for i := 0; i+8 <= len(fakeSecret); i++ {
				if strings.Contains(got, fakeSecret[i:i+8]) {
					t.Errorf("%d, %d: a part of the secret is left", before, after)
					break
				}
			}
		}
	}
}
