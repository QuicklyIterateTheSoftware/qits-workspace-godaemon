package workspacemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
)

const (
	egressTestToken = "marker-token-of-the-agent"
	realMarker      = "marker-of-a-real-login"

	claudeHeld = `{"held":true,"usable":true,"scopes":["user:inference","user:<profile>"],"subscriptionType":"max",` +
		`"rateLimitTier":"tier_20x","lastRefreshError":null}`
	agyHeld = `{"held":true,"usable":true,"idTokenEmail":"held@example.org","lastRefreshError":null}`

	// What the runner of qits-system writes, byte for byte (placeholderFor and agyPlaceholderFor of its internal/signin).
	runnersClaude = `{"claudeAiOauth":{"accessToken":"qits-egress-placeholder","refreshToken":"qits-egress-placeholder",` +
		`"expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000,"scopes":["user:inference","user:<profile>"],` +
		`"subscriptionType":"max","rateLimitTier":"tier_20x"}}` + "\n"
	runnersAgy = `{"auth_method":"consumer","id_token_email":"held@example.org","token":{"access_token":"qits-egress-placeholder",` +
		`"expires_in":3599,"expiry":"2100-01-01T00:00:00Z","refresh_token":"qits-egress-placeholder","token_type":"Bearer"}}` + "\n"
)

// egressVolume is a credential volume in a temporary directory with a stand-in for qits-egress.
type egressVolume struct {
	t       *testing.T
	mount   string
	p       *EgressPlaceholders
	log     bytes.Buffer
	version codingagents.ProcessResult

	mu      sync.Mutex
	asked   []string
	status  int
	answers map[string]string // by the last part of the path
	fail    error
}

func (v *egressVolume) RoundTrip(r *http.Request) (*http.Response, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked = append(v.asked, r.Method+" "+r.URL.String()+" "+r.Header.Get("Authorization"))
	if v.fail != nil {
		return nil, v.fail
	}
	status, name := v.status, filepath.Base(r.URL.Path)
	if r.URL.Host == "elsewhere.example.org" { // where a redirect goes
		status = 200
	}
	header := http.Header{"Location": {"https://elsewhere.example.org/" + name}}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(v.answers[name]))}, nil
}

func (v *egressVolume) config() Config {
	return Config{EgressProxy: "127.0.0.1:3128", QitsToken: egressTestToken, Domain: "example.org", ClaudeMount: v.mount}
}

func newEgressVolume(t *testing.T) *egressVolume {
	v := &egressVolume{t: t, mount: t.TempDir(), status: 200,
		answers: map[string]string{"claude-credential": claudeHeld, "agy-credential": agyHeld},
		version: codingagents.ProcessResult{Stdout: "2.9.9 (Claude Code)\n"}}
	v.p = v.daemon()
	return v
}

// daemon is one more daemon on the same volume.
func (v *egressVolume) daemon() *EgressPlaceholders {
	return NewEgressPlaceholders(v.config(), fakeProcessRunner{exec: func(argv []string, _ string, env map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
		if strings.Join(argv, " ") != "claude --version" || env["HOME"] != v.mount {
			v.t.Errorf("ran %v with %v", argv, env)
		}
		return v.version, nil
	}}, v, slog.New(slog.NewTextHandler(&v.log, nil)))
}

func (v *egressVolume) claude() string { return filepath.Join(v.mount, ".claude", ".credentials.json") }
func (v *egressVolume) agy(suffix string) string {
	return filepath.Join(v.mount, ".gemini", "antigravity-cli", "antigravity-oauth-token"+suffix)
}

func (v *egressVolume) put(path, content string) {
	v.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		v.t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		v.t.Fatal(err)
	}
}

// files are all files of the volume, with their mode, modification time and content.
func (v *egressVolume) files() map[string]string {
	v.t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(v.mount, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		content, _ := os.ReadFile(path)
		name, _ := filepath.Rel(v.mount, path)
		found[name] = info.Mode().String() + " " + info.ModTime().String() + " " + string(content)
		return nil
	})
	if err != nil {
		v.t.Fatal(err)
	}
	return found
}

func (v *egressVolume) holds(path, want string, mode os.FileMode) {
	v.t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		v.t.Fatalf("%s holds %q (%v), not %q", path, got, err, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != mode {
		v.t.Fatalf("%s has the mode %v", path, info.Mode())
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.qits-egress.*"))
	if len(leftovers) > 0 {
		v.t.Fatalf("left behind: %v", leftovers)
	}
}

func TestMissingPlaceholdersAndFirstRunFilesAreMadeAsTheRunnerWritesThem(t *testing.T) {
	v := newEgressVolume(t)
	v.p.HealAll()
	v.holds(v.claude(), runnersClaude, 0o600)
	v.holds(v.agy(""), runnersAgy, 0o600)
	v.holds(filepath.Join(v.mount, ".claude", ".claude.json"), firstRunFiles[0].content("2.9.9"), 0o600)
	v.holds(filepath.Join(v.mount, ".claude", "settings.json"), firstRunFiles[1].content(""), 0o644)
	for _, file := range firstRunFiles {
		if missing, ok := file.missingIn(readShared(filepath.Join(v.mount, ".claude", file.name))); !ok || len(missing) > 0 {
			t.Errorf("%s: %v %v", file.name, missing, ok)
		}
	}
	slices.Sort(v.asked)
	if want := []string{
		"GET https://egress.qits.example.org/egress/api/agy-credential Bearer " + egressTestToken,
		"GET https://egress.qits.example.org/egress/api/claude-credential Bearer " + egressTestToken,
	}; !slices.Equal(v.asked, want) {
		t.Errorf("asked %q", v.asked)
	}
	before := v.files()
	v.p.HealAll()
	v.daemon().HealAll()
	if after := v.files(); !reflect.DeepEqual(before, after) {
		t.Errorf("written again:\n%v\n%v", before, after)
	}
}

func TestWithoutTheProxyNothingIsAskedOrWritten(t *testing.T) {
	for name, drop := range map[string]func(*Config){
		"proxy":  func(c *Config) { c.EgressProxy = "" },
		"token":  func(c *Config) { c.QitsToken = " " },
		"domain": func(c *Config) { c.Domain = "" },
	} {
		t.Run(name, func(t *testing.T) {
			v := newEgressVolume(t)
			cfg := v.config()
			drop(&cfg)
			p := NewEgressPlaceholders(cfg, nil, v, nil)
			p.HealAll()
			if why := p.SignedOut(apigen.AgentTypeClaude); why != "" || len(v.asked) > 0 || len(v.files()) > 0 {
				t.Errorf("%q, asked %v, wrote %v", why, v.asked, v.files())
			}
		})
	}
}

const (
	ph          = "qits-egress-placeholder"
	wholeClaude = `{"claudeAiOauth":{"scopes":["user:inference","user:<profile>"],"refreshToken":"` + ph + `","accessToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`
	// agy has refreshed it: qits-egress answered with the placeholder and an hour.
	wholeAgy = `{"auth_method":"consumer","id_token_email":"held@example.org","token":{"access_token":"` + ph + `","refresh_token":"` + ph + `","expiry":"2026-12-30T10:00:00Z"}}`
	realAgy  = `{"auth_method":"consumer","token":{"access_token":"` + realMarker + `","refresh_token":"r"}}`
)

func TestALoginThatIsNoDamagedPlaceholderIsNeverTouched(t *testing.T) {
	for name, content := range map[string]string{
		"real":                       `{"claudeAiOauth":{"accessToken":"` + realMarker + `","refreshToken":"r","expiresAt":1}}`,
		"real, access token blanked": `{"claudeAiOauth":{"accessToken":"","refreshToken":"` + realMarker + `"}}`,
		"real beside a placeholder":  `{"claudeAiOauth":{"accessToken":"` + ph + `","refreshToken":"` + realMarker + `"}}`,
		"whole":                      wholeClaude,
		"whole, reordered scopes":    `{"claudeAiOauth":{"scopes":["user:<profile>","user:inference"],"refreshToken":"` + ph + `","accessToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"cut off":                    `{"claudeAiOauth":{"accessToken":"` + ph,
		"empty":                      "",
		"no object":                  `["` + ph + `"]`,
		"another login":              `{"mcpOAuth":{"x":{"accessToken":"` + ph + `"}}}`,
		"blank tokens":               `{"claudeAiOauth":{"accessToken":"","refreshToken":""}}`,
	} {
		t.Run("claude "+name, func(t *testing.T) {
			v := newEgressVolume(t)
			v.p.HealAll()
			v.put(v.claude(), content)
			leavesAlone(t, v)
		})
	}
	for name, files := range map[string]map[string]string{
		"real":                          {"": realAgy},
		"real, flat":                    {"": `{"access_token":"` + realMarker + `","refresh_token":"r"}`},
		"real beside a placeholder":     {"": `{"auth_method":"consumer","token":{"access_token":"` + ph + `","refresh_token":"` + realMarker + `"}}`},
		"real without a refresh token":  {"": `{"auth_method":"x","token":{"access_token":"` + realMarker + `"}}`},
		"real with the marker":          {"": realAgy, "-unified-session": ""},
		"whole":                         {"": wholeAgy},
		"cut off":                       {"": `{"token":{"access_token":"` + ph},
		"no token":                      {"": `{"auth_method":"consumer"}`},
		"unified, read by agy":          {"": wholeAgy, "-unified": realMarker, "-unified-session": ""},
		"unified, damaged beside":       {"": `{"token":{"access_token":"` + ph + `"}}`, "-unified": realMarker, "-unified-session": ""},
		"unified, nothing beside":       {"-unified": realMarker, "-unified-session": ""},
		"unified, without the marker":   {"-unified": realMarker},
		"unified, whole one beside it":  {"": wholeAgy, "-unified": realMarker},
		"unified placeholder, with one": {"": wholeAgy, "-unified": wholeAgy, "-unified-session": ""},
	} {
		t.Run("agy "+name, func(t *testing.T) {
			v := newEgressVolume(t)
			v.p.SignedOut(apigen.AgentTypeClaude)
			for suffix, content := range files {
				v.put(v.agy(suffix), content)
			}
			leavesAlone(t, v)
			_, marked := files["-unified-session"]
			want := 0
			if marked && files["-unified"] != "" {
				want = 2 // each of the two daemons says it once
			}
			if said := strings.Count(v.log.String(), "agy reads a unified login"); said != want {
				t.Errorf("said %d times that agy reads another login: %s", said, v.log.String())
			}
		})
	}
}

// leavesAlone heals as two daemons, twice each, and wants every file as it was.
func leavesAlone(t *testing.T, v *egressVolume) {
	t.Helper()
	before := v.files()
	for _, p := range []*EgressPlaceholders{v.p, v.daemon()} {
		p.HealAll()
		p.HealAll()
	}
	if after := v.files(); !reflect.DeepEqual(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	if strings.Contains(v.log.String(), realMarker) || strings.Contains(v.log.String(), egressTestToken) {
		t.Errorf("a token in the log: %s", v.log.String())
	}
}

func TestALoginThatCannotBeReadIsNeverTouched(t *testing.T) {
	v := newEgressVolume(t)
	v.p.HealAll()
	for _, path := range []string{v.claude(), v.agy("")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/nowhere/"+realMarker, path); err != nil {
			t.Fatal(err)
		}
	}
	leavesAlone(t, v)
	for _, path := range []string{v.claude(), v.agy("")} {
		if to, err := os.Readlink(path); err != nil || to != "/nowhere/"+realMarker {
			t.Errorf("%s: %q %v", path, to, err)
		}
	}
}

// A link is somebody's own doing, whatever it leads to: a swap would put a file in its place.
func TestALinkedLoginIsNeverTouched(t *testing.T) {
	for name, contents := range map[string][2]string{
		"to a real login": {`{"claudeAiOauth":{"accessToken":"` + realMarker + `","refreshToken":"r"}}`, realAgy},
		"to a damaged placeholder": {`{"claudeAiOauth":{"accessToken":"` + ph + `"}}`,
			`{"token":{"access_token":"` + ph + `"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEgressVolume(t)
			v.p.HealAll()
			elsewhere := t.TempDir()
			links := map[string]string{v.claude(): filepath.Join(elsewhere, "claude"), v.agy(""): filepath.Join(elsewhere, "agy")}
			v.put(links[v.claude()], contents[0])
			v.put(links[v.agy("")], contents[1])
			for link, target := range links {
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			leavesAlone(t, v)
			for link, target := range links {
				if to, err := os.Readlink(link); err != nil || to != target {
					t.Errorf("%s leads to %q (%v)", link, to, err)
				}
			}
			v.holds(links[v.claude()], contents[0], 0o600)
			v.holds(links[v.agy("")], contents[1], 0o600)
		})
	}
}

func TestADamagedPlaceholderIsHealed(t *testing.T) {
	for name, content := range map[string]string{
		"access token blanked":   `{"claudeAiOauth":{"accessToken":"","refreshToken":"` + ph + `","expiresAt":0,"refreshTokenExpiresAt":4102444800000}}`,
		"refresh token gone":     `{"claudeAiOauth":{"accessToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"refreshed":              `{"claudeAiOauth":{"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":1800000000000,"refreshTokenExpiresAt":4102444800000}}`,
		"refresh expiry gone":    `{"claudeAiOauth":{"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000}}`,
		"expiry is not a number": `{"claudeAiOauth":{"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":"x","refreshTokenExpiresAt":4102444800000}}`,
		"empty scopes":           `{"claudeAiOauth":{"scopes":[],"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"missing scopes":         `{"claudeAiOauth":{"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"null scopes":            `{"claudeAiOauth":{"scopes":null,"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"invalid scopes":         `{"claudeAiOauth":{"scopes":"user:inference","accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"missing a scope":        `{"claudeAiOauth":{"scopes":["user:inference"],"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
		"extra scope":            `{"claudeAiOauth":{"scopes":["user:inference","user:<profile>","user:extra"],"accessToken":"` + ph + `","refreshToken":"` + ph + `","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000}}`,
	} {
		t.Run("claude "+name, func(t *testing.T) {
			v := newEgressVolume(t)
			v.put(v.claude(), content)
			former := filepath.Join(t.TempDir(), "former")
			if err := os.Link(v.claude(), former); err != nil {
				t.Fatal(err)
			}
			v.p.HealAll()
			v.holds(v.claude(), runnersClaude, 0o600)
			v.holds(former, content, 0o600) // a reader of the former file never sees half of the new one
			leavesAlone(t, v)
		})
	}
	for name, files := range map[string]map[string]string{
		"flat":                 {"": `{"auth_method":"consumer","access_token":"` + ph + `","refresh_token":"` + ph + `"}`},
		"another auth_method":  {"": strings.Replace(wholeAgy, "consumer", "gcp", 1)},
		"another account":      {"": strings.Replace(wholeAgy, "held@", "former@", 1)},
		"a token blanked":      {"": `{"auth_method":"consumer","id_token_email":"held@example.org","token":{"access_token":"","refresh_token":"` + ph + `"}}`},
		"the marker":           {"": wholeAgy, "-unified-session": ""},
		"the marker alone":     {"-unified-session": ""},
		"the marker, an empty": {"": wholeAgy, "-unified": "", "-unified-session": ""},
		"unified placeholder":  {"": strings.Replace(wholeAgy, "consumer", "gcp", 1), "-unified": wholeAgy},
	} {
		t.Run("agy "+name, func(t *testing.T) {
			v := newEgressVolume(t)
			for suffix, content := range files {
				v.put(v.agy(suffix), content)
			}
			v.p.HealAll()
			v.holds(v.agy(""), runnersAgy, 0o600)
			for _, suffix := range []string{"-unified", "-unified-session"} {
				if _, err := os.Lstat(v.agy(suffix)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s: %v", suffix, err)
				}
			}
			leavesAlone(t, v)
		})
	}
}

// The runner removes any unified login here. A real one stays, as agy does not read it without the marker.
func TestARealUnifiedLoginStaysBesideAHealedPlaceholder(t *testing.T) {
	v := newEgressVolume(t)
	v.put(v.agy(""), strings.Replace(wholeAgy, "consumer", "gcp", 1))
	v.put(v.agy("-unified"), realAgy)
	v.p.HealAll()
	v.holds(v.agy(""), runnersAgy, 0o600)
	v.holds(v.agy("-unified"), realAgy, 0o600)
}

// Claude Code keeps the logins of MCP servers in the same file.
func TestTheLoginsOfMCPServersSurviveAHeal(t *testing.T) {
	v := newEgressVolume(t)
	v.put(v.claude(), `{"mcpOAuth": {"x":{"accessToken":"`+realMarker+`"}}, "claudeAiOauth":{"accessToken":"","refreshToken":"`+ph+`"}}`)
	v.p.HealAll()
	v.holds(v.claude(), strings.TrimSuffix(runnersClaude, "}\n")+`,"mcpOAuth":{"x":{"accessToken":"`+realMarker+`"}}}`+"\n", 0o600)
	leavesAlone(t, v)
}

// When the held Claude login gains a new scope (e.g. user:voice after owner re-sign-in), existing shared volumes
// heal automatically while preserving MCP logins, and stop rewriting once scopes match.
func TestClaudeScopeDriftHealsExistingVolume(t *testing.T) {
	v := newEgressVolume(t)
	v.put(v.claude(), `{"mcpOAuth":{"x":{"accessToken":"`+realMarker+`"}},"claudeAiOauth":{"accessToken":"`+ph+`","refreshToken":"`+ph+`",`+
		`"expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000,"scopes":["user:inference","user:<profile>"]}}`)
	// Matching scopes: left completely untouched.
	v.p.HealAll()
	leavesAlone(t, v)

	// Held login acquires user:voice.
	v.mu.Lock()
	v.answers["claude-credential"] = `{"held":true,"usable":true,"scopes":["user:inference","user:<profile>","user:voice"],` +
		`"subscriptionType":"max","rateLimitTier":"tier_20x","lastRefreshError":null}`
	v.mu.Unlock()

	v.p.HealAll()
	want := `{"claudeAiOauth":{"accessToken":"` + ph + `","refreshToken":"` + ph + `",` +
		`"expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000,"scopes":["user:inference","user:<profile>","user:voice"],` +
		`"subscriptionType":"max","rateLimitTier":"tier_20x"},"mcpOAuth":{"x":{"accessToken":"` + realMarker + `"}}}` + "\n"
	v.holds(v.claude(), want, 0o600)
	if !strings.Contains(v.log.String(), "result=healed") {
		t.Errorf("expected healed log line, got: %s", v.log.String())
	}
	// Once healed, further checks do not rewrite the file.
	leavesAlone(t, v)
}

func TestALoginThatAppearsMeanwhileStays(t *testing.T) {
	real := `{"claudeAiOauth":{"accessToken":"` + realMarker + `","refreshToken":"r"}}`
	for name, c := range map[string]struct {
		before map[string]string
		path   string
		write  string
	}{
		"claude, none before":        {nil, ".claude/.credentials.json", real},
		"claude, a damaged before":   {map[string]string{".claude/.credentials.json": `{"claudeAiOauth":{"accessToken":"` + ph + `"}}`}, ".claude/.credentials.json", real},
		"claude, configuration":      {nil, ".claude/.claude.json", `{"numStartups":7}`},
		"claude, settings":           {nil, ".claude/settings.json", `{"theme":"light"}`},
		"agy, none before":           {nil, ".gemini/antigravity-cli/antigravity-oauth-token", realAgy},
		"agy, a damaged before":      {map[string]string{".gemini/antigravity-cli/antigravity-oauth-token": `{"token":{"access_token":"` + ph + `"}}`}, ".gemini/antigravity-cli/antigravity-oauth-token", realAgy},
		"agy, a unified one":         {nil, ".gemini/antigravity-cli/antigravity-oauth-token-unified", realAgy},
		"agy, a unified one, healed": {map[string]string{".gemini/antigravity-cli/antigravity-oauth-token": `{"token":{"access_token":"` + ph + `"}}`}, ".gemini/antigravity-cli/antigravity-oauth-token-unified", realAgy},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEgressVolume(t)
			for path, content := range c.before {
				v.put(filepath.Join(v.mount, path), content)
			}
			path := filepath.Join(v.mount, c.path)
			// The other writer comes once, at the swap of that very file: a second write would mend what the daemon overwrote.
			at, landed := path, 0
			if strings.HasSuffix(c.path, "-unified") {
				at = v.agy("")
			}
			v.p.beforeSwap = func(swapped string) {
				if swapped == at && landed == 0 {
					landed++
					v.put(path, c.write)
				}
			}
			harness := apigen.AgentTypeClaude
			if strings.HasPrefix(name, "agy") {
				harness = apigen.AgentTypeAgy
			}
			v.p.SignedOut(harness)
			if landed != 1 {
				t.Fatal("nothing landed")
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != c.write {
				t.Errorf("holds %q (%v)", got, err)
			}
			token, _ := os.ReadFile(v.agy(""))
			if strings.HasSuffix(c.path, "-unified") && string(token) != c.before[".gemini/antigravity-cli/antigravity-oauth-token"] {
				t.Errorf("a placeholder was written beside the new unified login: %q", token)
			}
			if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.qits-egress.*")); len(leftovers) > 0 {
				t.Errorf("left behind: %v", leftovers)
			}
		})
	}
}

// The placeholder is written already, and the unified login was not there when clearUnified looked.
func TestAUnifiedLoginThatAppearsAfterTheHealStays(t *testing.T) {
	for name, before := range map[string]string{"none before": "", "a damaged before": `{"token":{"access_token":"` + ph + `"}}`} {
		t.Run(name, func(t *testing.T) {
			v := newEgressVolume(t)
			if before != "" {
				v.put(v.agy(""), before)
			}
			landed := false
			v.p.beforeSwap = func(path string) {
				if path == v.agy("-unified") {
					landed = true
					v.put(path, realAgy)
				}
			}
			v.p.SignedOut(apigen.AgentTypeAgy)
			if !landed {
				t.Fatal("no sign-in landed")
			}
			v.holds(v.agy(""), runnersAgy, 0o600)
			v.holds(v.agy("-unified"), realAgy, 0o600)
		})
	}
}

func TestDaemonsThatWriteAtTheSameMomentLeaveAWholeFile(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		v := newEgressVolume(t)
		if damaged {
			v.put(v.claude(), `{"claudeAiOauth":{"accessToken":"`+ph+`"}}`)
			v.put(v.agy(""), `{"token":{"access_token":"`+ph+`"}}`)
		}
		v.p.logger = slog.New(slog.DiscardHandler)
		daemons := []*EgressPlaceholders{v.p}
		for range 7 {
			p := v.daemon()
			p.logger = v.p.logger
			daemons = append(daemons, p)
		}
		stop := make(chan struct{})
		var reader, writers sync.WaitGroup
		reader.Go(func() { // an agent reads all the while: never half a file
			for {
				select {
				case <-stop:
					return
				default:
				}
				if raw, err := os.ReadFile(v.claude()); err == nil && !json.Valid(raw) {
					t.Errorf("read half a file: %q", raw)
					return
				}
			}
		})
		// All of them have read the files before the first one writes.
		ready := map[string]*sync.WaitGroup{v.claude(): {}, v.agy(""): {}}
		for _, all := range ready {
			all.Add(len(daemons))
		}
		for _, p := range daemons {
			p.beforeSwap = func(path string) {
				if all := ready[path]; all != nil {
					all.Done()
					all.Wait()
				}
			}
			// One after the other: both take the daemon's lock.
			writers.Go(func() { p.SignedOut(apigen.AgentTypeClaude); p.SignedOut(apigen.AgentTypeAgy) })
		}
		writers.Wait()
		close(stop)
		reader.Wait()
		v.holds(v.claude(), runnersClaude, 0o600)
		v.holds(v.agy(""), runnersAgy, 0o600)
	}
}

func TestExistingClaudeJsonMergesMissingFirstRunKeys(t *testing.T) {
	t.Run("missing claude.json is created with first-run keys", func(t *testing.T) {
		v := newEgressVolume(t)
		v.p.HealAll()
		config := filepath.Join(v.mount, ".claude", ".claude.json")
		v.holds(config, firstRunFiles[0].content("2.9.9"), 0o600)
		if missing, ok := firstRunFiles[0].missingIn(readShared(config)); !ok || len(missing) != 0 {
			t.Fatalf("missing=%v ok=%v", missing, ok)
		}
	})

	t.Run("existing claude.json missing keys gets them merged while preserving existing keys", func(t *testing.T) {
		v := newEgressVolume(t)
		config, settings := filepath.Join(v.mount, ".claude", ".claude.json"), filepath.Join(v.mount, ".claude", "settings.json")
		v.put(config, `{"hasCompletedOnboarding":false,"lastOnboardingVersion":"1","remoteDialogSeen":null,"fullscreenUpsellSeenCount":0,`+
			`"passesUpsellSeenCount":3,"hasSeenAutoModeEntryWarning":true,"hasSeenTasksHint":true,"oauthAccount":"`+realMarker+`",`+
			`"projects":{"/workspace":{"allowedTools":["Bash"]},"/other":{"hasTrustDialogAccepted":false}}}`)
		v.put(settings, "")
		v.put(v.claude(), wholeClaude)
		v.put(v.agy(""), wholeAgy)

		v.p.HealAll()
		raw, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		if missing, ok := firstRunFiles[0].missingIn(readShared(config)); !ok || len(missing) != 0 {
			t.Fatalf("still missing keys after merge: missing=%v ok=%v body=%s", missing, ok, raw)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		// Existing non-missing keys are preserved untouched.
		if doc["lastOnboardingVersion"] != "1" {
			t.Errorf("lastOnboardingVersion overwritten: %v", doc["lastOnboardingVersion"])
		}
		if doc["fullscreenUpsellSeenCount"] != float64(0) {
			t.Errorf("fullscreenUpsellSeenCount overwritten: %v", doc["fullscreenUpsellSeenCount"])
		}
		if doc["oauthAccount"] != realMarker {
			t.Errorf("oauthAccount lost: %v", doc["oauthAccount"])
		}
		// Missing / false / null first-run keys were merged.
		if doc["hasCompletedOnboarding"] != true || doc["remoteDialogSeen"] != true || doc["voiceRequestsWhileLocked"] != true {
			t.Errorf("missing flags not merged: %v", doc)
		}
		projects := doc["projects"].(map[string]any)
		ws := projects["/workspace"].(map[string]any)
		if ws["hasTrustDialogAccepted"] != true {
			t.Errorf("workspace trust flag not merged: %v", ws)
		}
		if tools, ok := ws["allowedTools"].([]any); !ok || len(tools) != 1 || tools[0] != "Bash" {
			t.Errorf("existing /workspace keys lost: %v", ws)
		}
		other := projects["/other"].(map[string]any)
		if other["hasTrustDialogAccepted"] != false {
			t.Errorf("other project overwritten: %v", other)
		}
		// Subsequent heals and another daemon leave the merged file alone.
		leavesAlone(t, v)
		log := v.log.String()
		if strings.Count(log, "missing first-run keys were merged") != 1 {
			t.Errorf("expected one merge log line, got: %s", log)
		}
		if !strings.Contains(log, `configKeys="[hasCompletedOnboarding remoteDialogSeen voiceRequestsWhileLocked projects./workspace.hasTrustDialogAccepted]"`) {
			t.Errorf("missing keys not logged: %s", log)
		}
		if strings.Count(log, "cannot be read") != 2 {
			t.Errorf("expected invalid settings.json warning from both daemons: %s", log)
		}
	})

	t.Run("existing claude.json that already has all first-run keys is left untouched", func(t *testing.T) {
		v := newEgressVolume(t)
		config := filepath.Join(v.mount, ".claude", ".claude.json")
		original := `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"1.0.0","remoteDialogSeen":true,` +
			`"fullscreenUpsellSeenCount":1,"passesUpsellSeenCount":1,"hasSeenAutoModeEntryWarning":true,` +
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":true,"projects":{"/workspace":{"hasTrustDialogAccepted":true}},"customKey":"keep"}`
		v.put(config, original)
		v.put(filepath.Join(v.mount, ".claude", "settings.json"), firstRunFiles[1].content(""))
		v.put(v.claude(), wholeClaude)
		v.put(v.agy(""), wholeAgy)

		leavesAlone(t, v)
		got, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original {
			t.Errorf("file was modified:\ngot:  %s\nwant: %s", got, original)
		}
		if strings.Contains(v.log.String(), "merged") || strings.Contains(v.log.String(), "lacks first-run keys") {
			t.Errorf("unexpected log: %s", v.log.String())
		}
	})

	t.Run("existing claude.json with null voiceRequestsWhileLocked backfills true and preserves other keys", func(t *testing.T) {
		v := newEgressVolume(t)
		config := filepath.Join(v.mount, ".claude", ".claude.json")
		v.put(config, `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"1.0.0","remoteDialogSeen":true,`+
			`"fullscreenUpsellSeenCount":1,"passesUpsellSeenCount":1,"hasSeenAutoModeEntryWarning":true,`+
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":null,"projects":{"/workspace":{"hasTrustDialogAccepted":true}},"customKey":"keep"}`)
		v.put(filepath.Join(v.mount, ".claude", "settings.json"), firstRunFiles[1].content(""))
		v.put(v.claude(), wholeClaude)
		v.put(v.agy(""), wholeAgy)

		v.p.HealAll()
		raw, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["voiceRequestsWhileLocked"] != true {
			t.Errorf("voiceRequestsWhileLocked = %v, want true", doc["voiceRequestsWhileLocked"])
		}
		if doc["customKey"] != "keep" {
			t.Errorf("customKey = %v, want keep", doc["customKey"])
		}
		leavesAlone(t, v)
	})

	t.Run("existing claude.json with explicit voiceRequestsWhileLocked false is left untouched", func(t *testing.T) {
		v := newEgressVolume(t)
		config := filepath.Join(v.mount, ".claude", ".claude.json")
		original := `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"1.0.0","remoteDialogSeen":true,` +
			`"fullscreenUpsellSeenCount":1,"passesUpsellSeenCount":1,"hasSeenAutoModeEntryWarning":true,` +
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":false,"projects":{"/workspace":{"hasTrustDialogAccepted":true}},"customKey":"keep"}`
		v.put(config, original)
		v.put(filepath.Join(v.mount, ".claude", "settings.json"), firstRunFiles[1].content(""))
		v.put(v.claude(), wholeClaude)
		v.put(v.agy(""), wholeAgy)

		if missing, ok := firstRunFiles[0].missingIn(readShared(config)); !ok || len(missing) != 0 {
			t.Fatalf("explicit false reported missing: missing=%v ok=%v", missing, ok)
		}
		leavesAlone(t, v)
		got, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original {
			t.Errorf("file was modified:\ngot:  %s\nwant: %s", got, original)
		}
		if strings.Contains(v.log.String(), "merged") || strings.Contains(v.log.String(), "lacks first-run keys") {
			t.Errorf("unexpected log: %s", v.log.String())
		}
	})

	t.Run("existing claude.json keeps explicit voiceRequestsWhileLocked false when merging other missing keys", func(t *testing.T) {
		v := newEgressVolume(t)
		config := filepath.Join(v.mount, ".claude", ".claude.json")
		v.put(config, `{"hasCompletedOnboarding":false,"lastOnboardingVersion":"1.0.0","remoteDialogSeen":false,`+
			`"fullscreenUpsellSeenCount":1,"passesUpsellSeenCount":1,"hasSeenAutoModeEntryWarning":true,`+
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":false,"projects":{"/workspace":{"hasTrustDialogAccepted":true}},"customKey":"keep"}`)
		v.put(filepath.Join(v.mount, ".claude", "settings.json"), firstRunFiles[1].content(""))
		v.put(v.claude(), wholeClaude)
		v.put(v.agy(""), wholeAgy)

		v.p.HealAll()
		raw, err := os.ReadFile(config)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["hasCompletedOnboarding"] != true || doc["remoteDialogSeen"] != true {
			t.Errorf("force-true flags not merged: %v", doc)
		}
		if doc["voiceRequestsWhileLocked"] != false {
			t.Errorf("voiceRequestsWhileLocked overwritten: %v", doc["voiceRequestsWhileLocked"])
		}
		if doc["customKey"] != "keep" {
			t.Errorf("customKey = %v, want keep", doc["customKey"])
		}
		if !strings.Contains(v.log.String(), `configKeys="[hasCompletedOnboarding remoteDialogSeen]"`) {
			t.Errorf("unexpected missing keys log: %s", v.log.String())
		}
		leavesAlone(t, v)
	})
}

func TestTheFirstRunVersionFallsBack(t *testing.T) {
	for name, says := range map[string]codingagents.ProcessResult{
		"nothing":   {},
		"an error":  {Stdout: "Error: no", ExitCode: 1},
		"timed out": {Stdout: "2.9.9", TimedOut: true},
	} {
		v := newEgressVolume(t)
		v.version = says
		v.p.HealAll()
		if got, _ := os.ReadFile(filepath.Join(v.mount, ".claude", ".claude.json")); string(got) != firstRunFiles[0].content("2.1.283") {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// Without a login that works nothing is written, whatever lies on the volume.
func TestNothingIsWrittenUnlessALoginThatWorksIsHeld(t *testing.T) {
	for name, answer := range map[string]func(*egressVolume){
		"none held":      func(v *egressVolume) { v.say(`{"held":false,"usable":false}`) },
		"not usable":     func(v *egressVolume) { v.say(`{"held":true,"usable":false}`) },
		"silent":         func(v *egressVolume) { v.fail = context.DeadlineExceeded },
		"forbidden":      func(v *egressVolume) { v.status = 403 },
		"restarting":     func(v *egressVolume) { v.status = 502 },
		"redirect":       func(v *egressVolume) { v.status = 302 },
		"a page":         func(v *egressVolume) { v.say(`<html>` + realMarker) },
		"no usable":      func(v *egressVolume) { v.say(`{"held":true}`) },
		"no held":        func(v *egressVolume) { v.say(`{"usable":true}`) },
		"a wrong usable": func(v *egressVolume) { v.say(`{"held":true,"usable":"true"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			v := newEgressVolume(t)
			answer(v)
			leavesAlone(t, v)
			if len(v.files()) > 0 {
				t.Errorf("wrote %v", v.files())
			}
			v.put(v.claude(), `{"claudeAiOauth":{"accessToken":"`+ph+`"}}`)
			v.put(v.agy(""), `{"token":{"access_token":"`+ph+`"}}`)
			leavesAlone(t, v)
			for _, asked := range v.asked {
				if !strings.Contains(asked, "https://egress.qits.example.org/") {
					t.Errorf("the token went to %q", asked)
				}
			}
		})
	}
}

func (v *egressVolume) say(body string) {
	v.answers = map[string]string{"claude-credential": body, "agy-credential": body}
}

func TestWithoutTheVolumeNothingIsWritten(t *testing.T) {
	v := newEgressVolume(t)
	v.mount = filepath.Join(v.mount, "not-mounted")
	v.daemon().HealAll()
	if _, err := os.Stat(v.mount); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("made it: %v", err)
	}
}

// Check with each answer of qits-egress. The local probe says yes to what lies there, so that a "no" is of qits-egress.
func TestWhatTheLoginCheckAnswers(t *testing.T) {
	realClaude := `{"claudeAiOauth":{"accessToken":"` + realMarker + `","refreshToken":"r"}}`
	for name, c := range map[string]struct {
		set         func(*egressVolume)
		claude, agy string // the files
		signedIn    bool
		detail      string
	}{
		"usable, nothing there":      {func(*egressVolume) {}, "", "", true, "Signed in"},
		"usable, one refresh failed": {func(v *egressVolume) { v.say(`{"held":true,"usable":true,"lastRefreshError":"x"}`) }, "", "", true, "Signed in"},
		"none held":                  {func(v *egressVolume) { v.say(`{"held":false,"usable":false}`) }, wholeClaude, wholeAgy, false, "qits-egress holds no "},
		"not usable":                 {func(v *egressVolume) { v.say(`{"held":true,"usable":false}`) }, wholeClaude, wholeAgy, false, "no longer works"},
		"none held, no file":         {func(v *egressVolume) { v.say(`{"held":false,"usable":false}`) }, "", "", false, "qits-egress holds no "},
		"none held, a real login":    {func(v *egressVolume) { v.say(`{"held":false,"usable":false}`) }, realClaude, realAgy, true, "Signed in"},
		"not usable, a real login":   {func(v *egressVolume) { v.say(`{"held":true,"usable":false}`) }, realClaude, realAgy, true, "Signed in"},
		"silent, a placeholder":      {func(v *egressVolume) { v.fail = context.DeadlineExceeded }, wholeClaude, wholeAgy, true, "Signed in"},
		"an error, a placeholder":    {func(v *egressVolume) { v.status = 500 }, wholeClaude, wholeAgy, true, "Signed in"},
		"an error, nothing":          {func(v *egressVolume) { v.status = 500 }, "", "", false, "Nobody has signed in"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEgressVolume(t)
			c.set(v)
			if c.claude != "" {
				v.put(v.claude(), c.claude)
				v.put(v.agy(""), c.agy)
			}
			auth := codingagents.NewAgentAuthStatus(fakeProcessRunner{exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
				if argv[0] == "claude" {
					if _, err := os.Stat(v.claude()); err != nil {
						return codingagents.ProcessResult{ExitCode: 1, Stdout: `{"loggedIn":false}`}, nil
					}
					return codingagents.ProcessResult{Stdout: `{"loggedIn":true}`}, nil
				}
				return codingagents.ProcessResult{}, nil
			}}, v.mount, t.TempDir())
			auth.AskFirst(v.p.SignedOut)
			for _, harness := range []apigen.AgentType{apigen.AgentTypeClaude, apigen.AgentTypeAgy} {
				signedIn, detail, err := auth.Check(harness)
				if err != nil || signedIn != c.signedIn || !strings.Contains(detail, c.detail) {
					t.Errorf("%s: %v %q %v", harness, signedIn, detail, err)
				}
				if strings.Contains(detail, "qits-egress") && !strings.Contains(detail, "sign in with 'qits targets sign-in") {
					t.Errorf("no way on: %q", detail)
				}
			}
		})
	}
}

// With the marker agy reads the unified login, so that one is a login although qits-egress holds none.
func TestAUnifiedLoginOfAntigravityIsLeftToTheProbe(t *testing.T) {
	v := newEgressVolume(t)
	v.say(`{"held":false,"usable":false}`)
	v.put(v.agy(""), wholeAgy)
	v.put(v.agy("-unified"), "not known here")
	if why := v.p.SignedOut(apigen.AgentTypeAgy); why == "" {
		t.Error("without the marker agy reads the placeholder")
	}
	v.put(v.agy("-unified-session"), "")
	if why := v.p.SignedOut(apigen.AgentTypeAgy); why != "" {
		t.Error(why)
	}
}

func TestASilentEgressIsAskedAgainLater(t *testing.T) {
	v := newEgressVolume(t)
	now := time.Unix(1000, 0)
	v.p.now = func() time.Time { return now }
	v.fail = errors.New("refused")
	for range 3 {
		v.p.HealAll()
	}
	if len(v.asked) != 2 || strings.Count(v.log.String(), "did not say") != 2 {
		t.Fatalf("asked %d times: %s", len(v.asked), v.log.String())
	}
	v.fail, now = nil, now.Add(egressPause)
	v.p.HealAll()
	v.holds(v.claude(), runnersClaude, 0o600)
	v.holds(v.agy(""), runnersAgy, 0o600)
}

func TestAQuestionToEgressEndsInTime(t *testing.T) {
	v := newEgressVolume(t)
	var left time.Duration
	v.p.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ := r.Context().Deadline()
		left = time.Until(deadline)
		return nil, context.DeadlineExceeded
	})
	v.p.SignedOut(apigen.AgentTypeClaude)
	if left <= 0 || left > 3*time.Second {
		t.Errorf("waits for %v", left)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The daemon's start heals before the first probe, does not wait for a silent qits-egress, and asks nothing in a
// container without the proxy.
func TestTheRuntimeHealsBeforeItProbes(t *testing.T) {
	for _, mode := range []string{"held", "silent", "no proxy"} {
		t.Run(mode, func(t *testing.T) {
			v := newEgressVolume(t)
			release := make(chan struct{})
			var transport http.RoundTripper = v
			if mode == "silent" {
				transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					<-release
					return nil, context.DeadlineExceeded
				})
			}
			cfg := v.config()
			if mode == "no proxy" {
				cfg.EgressProxy = ""
			}
			var mu sync.Mutex
			tooEarly := ""
			rt, err := NewRuntime(cfg, RuntimeOptions{
				Logger: slog.New(slog.DiscardHandler), WorkspaceDir: t.TempDir(), BaseDir: t.TempDir(), AgentsDir: t.TempDir(),
				CgroupDir: t.TempDir(), EgressTransport: transport,
				Processes: fakeProcessRunner{exec: func(argv []string, _ string, _ map[string]string, _ time.Duration) (codingagents.ProcessResult, error) {
					mu.Lock()
					defer mu.Unlock()
					_, claudeErr := os.Stat(v.claude())
					_, agyErr := os.Stat(v.agy(""))
					if (claudeErr != nil || agyErr != nil) && strings.Join(argv, " ") != "claude --version" && tooEarly == "" {
						tooEarly = strings.Join(argv, " ")
					}
					return codingagents.ProcessResult{Stdout: `{"loggedIn":true}`}, nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			go func() { rt.wireCommands(NewAgentWorktrees(rt.baseDir, rt.agentsDir, "")); close(started) }()
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("the start waits for qits-egress")
			}
			close(release)
			rt.bgWG.Wait()
			if len(rt.harnessCaps) != 2 {
				t.Fatalf("reported %v", rt.harnessCaps)
			}
			switch mode {
			case "held":
				if tooEarly != "" || !rt.harnessCaps[0].Authenticated || !rt.harnessCaps[1].Authenticated {
					t.Errorf("%q ran before the heal, or signed out: %+v", tooEarly, rt.harnessCaps)
				}
				asked := len(v.asked)
				rt.harnessAuth.Get()
				if len(v.asked) != asked+2 {
					t.Error("a later check does not ask")
				}
			default:
				if len(v.asked) > 0 || len(v.files()) > 0 {
					t.Errorf("asked %v, wrote %v", v.asked, v.files())
				}
			}
		})
	}
}

func TestTheConfigurationNamesTheProxyAndTheToken(t *testing.T) {
	cfg := LoadConfig(func(key string) string {
		return map[string]string{"QITS_EGRESS_PROXY": " 127.0.0.1:3128 ", "QITS_TOKEN": "agent", "QITS_WORKSPACE_DAEMON_TOKEN": "daemon"}[key]
	})
	if cfg.EgressProxy != "127.0.0.1:3128" || cfg.QitsToken != "agent" {
		t.Errorf("%q %q", cfg.EgressProxy, cfg.QitsToken)
	}
}

// TestLiveEgressPlaceholders asks the real qits-egress, writes into a temporary directory, and wants both harnesses to
// accept what is there. It runs with QITS_LIVE_EGRESS=1 only.
func TestLiveEgressPlaceholders(t *testing.T) {
	if os.Getenv("QITS_LIVE_EGRESS") != "1" {
		t.Skip("QITS_LIVE_EGRESS=1 asks the real qits-egress")
	}
	cfg := LoadConfigFromEnv()
	cfg.ClaudeMount = t.TempDir()
	t.Setenv("HOME", cfg.ClaudeMount)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(cfg.ClaudeMount, ".claude"))
	t.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "true")
	processes := codingagents.NewLocalProcessExecutor()
	p := NewEgressPlaceholders(cfg, processes, nil, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if p == nil {
		t.Fatal("this container does not reach its login through qits-egress")
	}
	// In a directory of its own, as `claude auth status` makes a .claude.json without the first-run keys.
	empty := t.TempDir()
	if result, err := processes.Exec([]string{"claude", "auth", "status"}, empty, map[string]string{"HOME": empty, "CLAUDE_CONFIG_DIR": empty},
		time.Minute); err != nil || codingagents.ParseClaudeLoggedIn(result.ExitCode, result.Output()) {
		t.Fatalf("claude is signed in without a login, so its word proves nothing: %v", err)
	}
	auth := codingagents.NewAgentAuthStatus(processes, cfg.ClaudeMount, t.TempDir())
	auth.AskFirst(p.SignedOut)
	for _, harness := range []apigen.AgentType{apigen.AgentTypeClaude, apigen.AgentTypeAgy} {
		if signedIn, detail, err := auth.Check(harness); err != nil || !signedIn {
			t.Errorf("%s: %q %v", harness, detail, err)
		}
	}
	if result, err := processes.Exec([]string{"agy", "models"}, cfg.ClaudeMount, map[string]string{"HOME": cfg.ClaudeMount}, time.Minute); err != nil || result.ExitCode != 0 {
		t.Errorf("agy models: exit %d, timed out %v, %v", result.ExitCode, result.TimedOut, err)
	}
	for _, file := range firstRunFiles {
		if missing, ok := file.missingIn(readShared(filepath.Join(cfg.ClaudeMount, ".claude", file.name))); !ok || len(missing) > 0 {
			t.Errorf("%s: %v %v", file.name, missing, ok)
		}
	}
}
