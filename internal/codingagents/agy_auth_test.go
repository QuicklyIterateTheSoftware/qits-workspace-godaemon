package codingagents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
)

// signInAgy puts a login that works on the credential volume mount.
func signInAgy(t *testing.T, mount string) {
	t.Helper()
	writeAgyLogin(t, mount, `{"auth_method":"consumer","token":{"access_token":"a","refresh_token":"r"}}`)
}

func writeAgyLogin(t *testing.T, mount, file string) {
	t.Helper()
	path := filepath.Join(mount, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAnAntigravityLoginCountsOnlyWhileItWorks(t *testing.T) {
	past, future := time.Now().Add(-time.Hour).Format(time.RFC3339Nano), time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	for name, tc := range map[string]struct {
		file     string // "" is none
		signedIn bool
		detail   string
	}{
		"none":                    {"", false, "Nobody has signed in"},
		"valid":                   {`{"auth_method":"x","token":{"access_token":"a","expires_in":3599,"expiry":"` + future + `"}}`, true, "Signed in"},
		"expired":                 {`{"auth_method":"consumer","token":{"access_token":"a","expiry":"` + past + `"}}`, false, "expired at"},
		"expired, with a refresh": {`{"auth_method":"consumer","token":{"access_token":"a","refresh_token":"r","expiry":"` + past + `"}}`, true, "Signed in"},
		"flat":                    {`{"auth_method":"consumer","access_token":"a","refresh_token":"r"}`, false, "does not read"},
		"without an auth_method":  {`{"token":{"access_token":"a","refresh_token":"r"}}`, false, "does not read"},
		"a stand-in of another":   {`{"auth_method":"gcp","token":{"access_token":"` + ClaudeEgressPlaceholderToken + `"}}`, false, "does not read"},
		"a real one of another":   {`{"auth_method":"gcp","token":{"access_token":"a","refresh_token":"r"}}`, true, "Signed in"},
		"without an expiry":       {`{"auth_method":"consumer","token":{"access_token":"a"}}`, true, "Signed in"},
		"held by qits-egress":     {`{"auth_method":"consumer","token":{"access_token":"` + ClaudeEgressPlaceholderToken + `","expiry":"` + past + `"}}`, true, "Signed in"},
		"without a token":         {`{"auth_method":"consumer","token":{}}`, false, "holds no token"},
		"cut off in the middle":   {`{"auth_method":"consumer","token":{"access_`, false, "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			mount := t.TempDir()
			if tc.file != "" {
				writeAgyLogin(t, mount, tc.file)
			}
			auth := NewAgentAuthStatus(&fakeRunner{}, mount, t.TempDir())
			signedIn, detail, err := auth.Check(apigen.AgentTypeAgy)
			if err != nil || signedIn != tc.signedIn || !strings.Contains(detail, tc.detail) {
				t.Fatalf("%v %q %v", signedIn, detail, err)
			}
			if !signedIn && !strings.Contains(detail, "Open the AGY sign-in terminal") {
				t.Fatalf("no way on: %q", detail)
			}
			caps := NewHarnessCapabilityService(&fakeRunner{}, auth, mount, t.TempDir()).Report(apigen.AgentTypeAgy)
			if caps.Authenticated != tc.signedIn || caps.AuthDetail != detail {
				t.Fatalf("reported %v %q", caps.Authenticated, caps.AuthDetail)
			}
		})
	}
}

// agy 1.6.4 starts signed out with a good stand-in while its marker of a unified session is there (qits-5626).
func TestAnAntigravityLoginBesideTheMarkerOfAUnifiedSessionCountsAsNone(t *testing.T) {
	mount := t.TempDir()
	signInAgy(t, mount)
	auth := NewAgentAuthStatus(&fakeRunner{}, mount, t.TempDir())
	if signedIn, detail, err := auth.Check(apigen.AgentTypeAgy); err != nil || !signedIn {
		t.Fatalf("without the marker: %q %v", detail, err)
	}
	if err := os.WriteFile(filepath.Join(mount, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified-session"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if signedIn, detail, err := auth.Check(apigen.AgentTypeAgy); err != nil || signedIn || !strings.Contains(detail, "is not looked at") {
		t.Fatalf("%v %q %v", signedIn, detail, err)
	}
}
