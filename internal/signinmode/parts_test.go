package signinmode

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestTheVariables(t *testing.T) {
	good := map[string]string{EnvHarness: "claude", EnvURL: "wss://workspaces.qits.example/workspaces/sign-in/1", EnvToken: "marker-token"}
	for name, c := range map[string]struct {
		change map[string]string
		wrong  []string
	}{
		"claude":           {nil, nil},
		"agy":              {map[string]string{EnvHarness: "agy"}, nil},
		"loopback":         {map[string]string{EnvURL: "ws://127.0.0.1:80/x"}, nil},
		"loopback by name": {map[string]string{EnvURL: "ws://localhost:80/x"}, nil},
		"loopback, IPv6":   {map[string]string{EnvURL: "ws://[::1]:80/x"}, nil},
		"nothing":          {map[string]string{EnvHarness: "", EnvURL: "", EnvToken: " "}, []string{EnvHarness, EnvURL, EnvToken}},
		"kimi":             {map[string]string{EnvHarness: "kimi"}, []string{EnvHarness}},
		"not encrypted":    {map[string]string{EnvURL: "ws://workspaces.qits.example/x"}, []string{EnvURL}},
		"loopback's name":  {map[string]string{EnvURL: "ws://127.0.0.1.example/x"}, []string{EnvURL}},
		"no socket":        {map[string]string{EnvURL: "https://workspaces.qits.example/x"}, []string{EnvURL}},
		"no host":          {map[string]string{EnvURL: "wss:///x"}, []string{EnvURL}},
		"a user":           {map[string]string{EnvURL: "wss://user:marker@workspaces.qits.example/x"}, []string{EnvURL}},
		"no address":       {map[string]string{EnvURL: "://marker"}, []string{EnvURL}},
		"a token of lines": {map[string]string{EnvToken: "marker\nmarker"}, []string{EnvToken}},
	} {
		t.Run(name, func(t *testing.T) {
			var order []string
			cfg, wrong := Load(func(key string) string {
				if value, ok := c.change[key]; ok {
					return value
				}
				return good[key]
			}, func(key string) error { order = append(order, key); return nil })
			if !slices.Equal(wrong, c.wrong) {
				t.Errorf("wrong are %v, not %v", wrong, c.wrong)
			}
			if len(order) != 3 || order[0] != EnvToken {
				t.Errorf("removed %v", order)
			}
			for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
				if text := fmt.Sprintf(format, cfg); strings.Contains(text, "marker") || strings.Contains(text, "://") {
					t.Errorf("%s prints it", format)
				}
			}
		})
	}
}

// The address arrives in pieces, among escapes, in a hyperlink, and with a carriage return behind it.
func TestTheAddressIsRelayedOnceItIsWhole(t *testing.T) {
	address := signInAddress(t)
	for _, harness := range bothHarnesses {
		text := "\x1b[?25l\x1b[2mOpening browser to sign in…\x1b[22m\nIf the browser didn't open, visit: " +
			"\x1b]8;;" + address + "\x1b\\\x1b[1m" + address + "\x1b[0m\x1b]8;;\x1b\\\r"
		var transcript Transcript
		for i := range len(text) {
			if got, ok := transcript.SignInURL(harness); ok {
				t.Fatalf("%s: relayed at byte %d of %d: %q", harness, i, len(text), got)
			}
			transcript.Append([]byte{text[i]})
		}
		transcript.Append([]byte("Paste code here if prompted > "))
		if got, ok := transcript.SignInURL(harness); !ok || got != address {
			t.Errorf("%s: the address is %q", harness, got)
		}
	}
	var transcript Transcript
	transcript.Append([]byte("A new version is out: https://other.example/x \nvisit: https:// \n"))
	if got, ok := transcript.SignInURL(harnessClaude); ok {
		t.Errorf("claude's address is %q", got)
	}
}

func TestWithClaudeVoiceScope(t *testing.T) {
	const (
		baseParams   = "code=true&client_id=example-client-id&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback"
		tailParams   = "code_challenge=example-code-challenge&code_challenge_method=S256&state=example-sign-in-state"
		plusURL      = "https://claude.com/cai/oauth/authorize?" + baseParams + "&scope=org%3Acreate_api_key+user%3Aprofile+user%3Ainference&" + tailParams
		wantPlusURL  = "https://claude.com/cai/oauth/authorize?" + baseParams + "&scope=org%3Acreate_api_key+user%3Aprofile+user%3Ainference+user%3Avoice&" + tailParams
		pct20URL     = "https://claude.com/cai/oauth/authorize?" + baseParams + "&scope=user%3Aprofile%20user%3Ainference&" + tailParams
		wantPct20URL = "https://claude.com/cai/oauth/authorize?" + baseParams + "&scope=user%3Aprofile%20user%3Ainference%20user%3Avoice&" + tailParams
	)
	for name, c := range map[string]struct {
		harness string
		in      string
		want    string
	}{
		"appends with plus separator": {
			harness: harnessClaude,
			in:      plusURL,
			want:    wantPlusURL,
		},
		"appends with %20 separator": {
			harness: harnessClaude,
			in:      pct20URL,
			want:    wantPct20URL,
		},
		"deduplicates existing user:voice": {
			harness: harnessClaude,
			in:      wantPlusURL,
			want:    wantPlusURL,
		},
		"whole token match only": {
			harness: harnessClaude,
			in:      "https://claude.com/cai/oauth/authorize?scope=user%3Aprofile+user%3Avoice%3Aextra&state=st",
			want:    "https://claude.com/cai/oauth/authorize?scope=user%3Aprofile+user%3Avoice%3Aextra+user%3Avoice&state=st",
		},
		"leaves URL without scope untouched": {
			harness: harnessClaude,
			in:      signInAddress(t),
			want:    signInAddress(t),
		},
		"leaves opaque short link untouched": {
			harness: harnessClaude,
			in:      "https://claude.ai/oauth/authorize?z-opaque-token",
			want:    "https://claude.ai/oauth/authorize?z-opaque-token",
		},
		"leaves empty scope untouched": {
			harness: harnessClaude,
			in:      "https://claude.com/cai/oauth/authorize?scope=&state=st",
			want:    "https://claude.com/cai/oauth/authorize?scope=&state=st",
		},
		"leaves non-authorize path untouched": {
			harness: harnessClaude,
			in:      "https://claude.com/docs?scope=user%3Aprofile",
			want:    "https://claude.com/docs?scope=user%3Aprofile",
		},
		"leaves agy URL untouched": {
			harness: harnessAgy,
			in:      "https://accounts.example/oauth/authorize?scope=openid+email&state=st",
			want:    "https://accounts.example/oauth/authorize?scope=openid+email&state=st",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := withClaudeVoiceScope(c.harness, c.in); got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestDetailScrubsOriginalAndAugmentedURLs(t *testing.T) {
	raw := "https://claude.com/cai/oauth/authorize?code=true&client_id=example-client-id&scope=user%3Aprofile+user%3Ainference&code_challenge=example-code-challenge&state=example-sign-in-state"
	augmented := withClaudeVoiceScope(harnessClaude, raw)
	if augmented == raw {
		t.Fatal("expected augmented URL to differ from raw")
	}
	secrets := slices.Concat(secretsOfURL(raw), secretsOfURL(augmented))
	for name, tail := range map[string]struct {
		text string
		want string
	}{
		"silent exit after visit": {"", ""},
		"repeats raw URL":         {"visit " + raw + " again\n", "visit [removed] again"},
		"repeats augmented URL":   {"visit " + augmented + " again\n", "visit [removed] again"},
		"repeats challenge":       {"proof example-code-challenge is old\n", "proof [removed] is old"},
	} {
		t.Run(name, func(t *testing.T) {
			var transcript Transcript
			transcript.Append([]byte("If the browser didn't open, visit: " + raw + "\n" + claudePrompt + " " + tail.text))
			if got := transcript.Detail(raw, secrets); got != tail.want {
				t.Errorf("got %q, want %q", got, tail.want)
			}
		})
	}
}

func TestTheTranscriptIsBounded(t *testing.T) {
	var transcript Transcript
	for range 100 {
		transcript.Append([]byte(strings.Repeat("ä", 1000)))
	}
	if n := len(transcript.raw); n > transcriptKeep || n < transcriptKeep-4 || strings.ContainsRune(transcript.text(), '�') {
		t.Errorf("it keeps %d bytes", n)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", &transcript, &transcript, &transcript), "ä") {
		t.Error("it prints itself")
	}
}

func TestDetail(t *testing.T) {
	const secret = "s3cret-value-with-length"
	for text, want := range map[string]string{
		"":                               "",
		"a\n\n  b c \n\n":                "b c",
		claudePrompt + " ":               "",
		claudePrompt + " Login failed":   "Login failed",
		agyPrompt + "\n":                 "",
		"a\rb\r\n":                       "b",
		"x " + strings.Repeat("ä ", 400): "x " + strings.TrimSpace(strings.Repeat("ä ", 149)),
		"no s3cret-value-with-length":    "no [removed]",
		"no s3cret-\x1b[1mvalue here":    "no [removed] here",
		"no\ns3cre\nt-va is bad":         "[removed] is bad", // wrapped, and each piece is short
		"no S3CR":                        "no S3CR",
		"the pin is ab1!":                "the pin is [removed]",
		"see HTTPS://x.example?a=b now":  "see [removed] now",
		"[removed]":                      "",
		// a word nobody knows, which the terminal wrapped
		"token\n" + strings.Repeat("k", 30) + "\nrest is bad": "[removed] is bad",
		"token\n" + strings.Repeat("k", 30) + " \nrest":       "",
		strings.Repeat("k", 30) + "\nrest\nLogin failed":      "Login failed",
	} {
		var transcript Transcript
		transcript.Append([]byte(text))
		got := transcript.Detail("", []string{secret, "ab1!", ""})
		if got != want && !(strings.HasPrefix(text, "x ") && len([]rune(got)) <= detailMax && strings.HasPrefix(got, "x ä")) {
			t.Errorf("%q: %q, not %q", text, got, want)
		}
	}
}

func TestTheFormsOfACode(t *testing.T) {
	for code, repeated := range map[string][]string{
		"abcd#efgh": {"abcd#efgh", "abcd", "efgh"},
		"https://x.example/cb?code=4%2F0AbCd&state=wxyz1": {"4%2F0AbCd", "4/0AbCd", "wxyz1"},
		"4/0AbCd": {"4%2F0AbCd"},
	} {
		for _, form := range repeated {
			if got := scrubbed("bad "+form+" given", formsOf(code)); got != "bad [removed] given" {
				t.Errorf("%s of %s: %q", form, code, got)
			}
		}
	}
	if got := scrubbed("the state of the code is invalid", formsOf("https://x.example/cb?code=4%2F0AbCd&state=wxyz1")); got != "the state of the code is invalid" {
		t.Errorf("the names of a callback URL are cut: %q", got)
	}
}

func TestALoginPrintsOnlyItsKind(t *testing.T) {
	login := ParseCredential([]byte(`{"claudeAiOauth":{"accessToken":"marker-a","refreshToken":"marker-b"}}`))
	if login.Kind != KindReal || !strings.Contains(string(login.body), "marker-a") {
		t.Fatal("not a real login")
	}
	raw, _ := json.Marshal(login)
	frame := credentialFrame{Harness: "claude", Credential: login.body}
	if text := fmt.Sprintf("%v %+v %#v %s %v %+v %#v %s", login, login, login, raw, frame, frame, frame, frame); strings.Contains(text, "marker") || strings.Contains(text, "109 97") {
		t.Error("it prints a token")
	}
}

func TestAntigravitysFlatLogin(t *testing.T) {
	login := ParseAgyCredential([]byte(`{"access_token":"a","refresh_token":"b","expiry":"no time"}`))
	if login.Kind != KindReal || string(login.body) != `{"accessToken":"a","refreshToken":"b"}` {
		t.Errorf("%v with %d bytes", login, len(login.body))
	}
}

func TestTheContractNamesEachExample(t *testing.T) {
	text, err := os.ReadFile("../../docs/sign-in-socket.md")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(contract)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 7 {
		t.Errorf("%d examples", len(entries))
	}
	for _, entry := range entries {
		parsed(t, example(t, entry.Name()))
		if !strings.Contains(string(text), "sign-in-socket/"+entry.Name()) {
			t.Errorf("the contract does not name %s", entry.Name())
		}
	}
}
