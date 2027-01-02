package workspacemode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/apigen"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/codingagents"
	"qits.wohlben.eu/qits-workspace-godaemon/internal/daemonlog"
)

const (
	// egressAskTimeout is short, as a start of an agent waits for the answer.
	egressAskTimeout = 3 * time.Second
	// egressPause is how long a harness is not asked for again after no answer, so that a silent qits-egress does not
	// slow down every start and every look at the harnesses.
	egressPause = 30 * time.Second
	// egressAnswerMax bounds an answer, and sharedFileMax a file of the volume: both are a few hundred bytes, only
	// .claude.json grows.
	egressAnswerMax = 1 << 20
	sharedFileMax   = 32 << 20

	// The placeholders are those of the runner of qits-system (internal/signin there), field for field: another form would
	// make the two rewrite each other's.
	egressPlaceholder          = codingagents.ClaudeEgressPlaceholderToken
	claudePlaceholderExpiresAt = 4102444800000 // 2100-01-01: Claude Code never refreshes on its own
	agyPlaceholderExpiry       = "2100-01-01T00:00:00Z"
	agyPlaceholderAuthMethod   = "consumer"
	agyPlaceholderExpiresIn    = 3599

	agyTokenFile          = "antigravity-oauth-token"
	agyUnifiedTokenFile   = "antigravity-oauth-token-unified"
	agyUnifiedSessionFile = "antigravity-oauth-token-unified-session"
)

// EgressPlaceholders keeps the placeholders of the logins that qits-egress holds on the credential volume (qits-5828).
// All agents of a node share that volume, and the runner of qits-system writes the same files, so it only creates what
// is missing and heals a damaged placeholder. It never writes a login that is not a placeholder, a file that it cannot
// read, or a placeholder that is whole, and it writes nothing unless qits-egress holds a login that works.
type EgressPlaceholders struct {
	base      string // https://egress.qits.<domain>/egress
	token     string
	mount     string
	processes codingagents.ProcessRunner
	client    *http.Client
	now       func() time.Time
	logger    *slog.Logger
	// beforeSwap runs between the read of a file and its last check or its removal, for the tests of what others write
	// meanwhile.
	beforeSwap func(path string)

	mu          sync.Mutex
	pausedUntil map[apigen.AgentType]time.Time
	said        map[string]string // the last text of a topic, so that a state is logged once
	inspected   map[string]bool   // the configuration files whose missing keys are logged
}

// NewEgressPlaceholders is nil, which asks and writes nothing, in a container that does not reach its login through
// qits-egress: without QITS_EGRESS_PROXY, QITS_TOKEN or a domain. A nil transport is the default one.
func NewEgressPlaceholders(cfg Config, processes codingagents.ProcessRunner, transport http.RoundTripper, logger *slog.Logger) *EgressPlaceholders {
	if isJavaBlank(cfg.EgressProxy) || isJavaBlank(cfg.QitsToken) || isJavaBlank(cfg.Domain) || isJavaBlank(cfg.ClaudeMount) {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &EgressPlaceholders{
		base:      "https://egress.qits." + cfg.Domain + "/egress",
		token:     cfg.QitsToken,
		mount:     cfg.ClaudeMount,
		processes: processes,
		// The token goes to qits-egress or nowhere.
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:    time.Now, logger: logger,
		pausedUntil: map[apigen.AgentType]time.Time{}, said: map[string]string{}, inspected: map[string]bool{},
	}
}

// HealAll looks after the placeholders of both harnesses, and ends after egressAskTimeout when qits-egress is silent.
func (p *EgressPlaceholders) HealAll() {
	if p == nil {
		return
	}
	var both sync.WaitGroup
	for _, harness := range []apigen.AgentType{apigen.AgentTypeClaude, apigen.AgentTypeAgy} {
		both.Go(func() { p.SignedOut(harness) })
	}
	both.Wait()
}

// SignedOut heals the placeholder of harness when qits-egress holds a login that works. It answers why the harness
// counts as signed out, or "" when the local probe decides: also without an answer of qits-egress, so that its restart
// stops no agent.
func (p *EgressPlaceholders) SignedOut(harness apigen.AgentType) string {
	if p == nil || (harness != apigen.AgentTypeClaude && harness != apigen.AgentTypeAgy) {
		return ""
	}
	login, answered := p.ask(harness)
	if !answered {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	name, signIn := "Claude", codingagents.NewClaudeLoginHeldByEgressError().Error()
	if harness == apigen.AgentTypeAgy {
		name, signIn = "Antigravity", codingagents.NewAgyLoginHeldByEgressError().Error()
	}
	_, signIn, _ = strings.Cut(signIn, "; ")
	switch {
	case *login.Held && *login.Usable:
		if harness == apigen.AgentTypeAgy {
			p.healAgy(login)
		} else {
			p.healClaude(login)
		}
		return ""
	case p.realLogin(harness):
		return ""
	case *login.Held:
		return "The " + name + " login that qits-egress holds no longer works; " + signIn + "."
	}
	return "qits-egress holds no " + name + " login; " + signIn + "."
}

// egressLogin is what qits-egress says of a login it holds. It holds no token.
type egressLogin struct {
	Held             *bool   `json:"held"`
	Usable           *bool   `json:"usable"`
	Scopes           []any   `json:"scopes"`
	SubscriptionType *string `json:"subscriptionType"`
	RateLimitTier    *string `json:"rateLimitTier"`
	IDTokenEmail     string  `json:"idTokenEmail"`
}

func (p *EgressPlaceholders) ask(harness apigen.AgentType) (egressLogin, bool) {
	p.mu.Lock()
	paused := p.now().Before(p.pausedUntil[harness])
	p.mu.Unlock()
	if paused {
		return egressLogin{}, false
	}
	login, err := p.get(harness)
	p.mu.Lock()
	defer p.mu.Unlock()
	topic := "ask " + harness.String()
	if err != nil {
		p.pausedUntil[harness] = p.now().Add(egressPause)
		if p.news(topic, "no answer") {
			p.logger.Warn("qits-egress did not say whether it holds a login; the login on the volume decides",
				"reason", daemonlog.Because(err, daemonlog.RequestFailed), "harness", harness, "err", err)
		}
		return egressLogin{}, false
	}
	delete(p.said, topic)
	return login, true
}

func (p *EgressPlaceholders) get(harness apigen.AgentType) (egressLogin, error) {
	path := "/api/claude-credential"
	if harness == apigen.AgentTypeAgy {
		path = "/api/agy-credential"
	}
	ctx, cancel := context.WithTimeout(context.Background(), egressAskTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base+path, nil)
	if err != nil {
		return egressLogin{}, errors.New("the address of qits-egress is not valid")
	}
	request.Header.Set("Authorization", "Bearer "+p.token)
	request.Header.Set("Accept", "application/json")
	response, err := p.client.Do(request)
	if err != nil {
		if of, ok := errors.AsType[*url.Error](err); ok {
			err = of.Err
		}
		return egressLogin{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return egressLogin{}, fmt.Errorf("qits-egress answered %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, egressAnswerMax))
	if err != nil {
		return egressLogin{}, err
	}
	var login egressLogin
	// The parser's message can quote the body.
	if json.Unmarshal(body, &login) != nil || login.Held == nil || login.Usable == nil {
		return egressLogin{}, errors.New("the answer of qits-egress is not the state of a login")
	}
	return login, nil
}

// news reports whether text is not what was last said of topic.
func (p *EgressPlaceholders) news(topic, text string) bool {
	if p.said[topic] == text {
		return false
	}
	p.said[topic] = text
	return true
}

func (p *EgressPlaceholders) claudeDir() string { return filepath.Join(p.mount, ".claude") }

func (p *EgressPlaceholders) agyDir() string {
	return filepath.Join(p.mount, ".gemini", "antigravity-cli")
}

// realLogin reports whether harness has a login on the volume that is no placeholder.
func (p *EgressPlaceholders) realLogin(harness apigen.AgentType) bool {
	if harness == apigen.AgentTypeAgy {
		return agyFileOf(readShared(filepath.Join(p.agyDir(), agyTokenFile))).kind == loginReal || p.agyReadsUnified()
	}
	return claudeFileOf(readShared(filepath.Join(p.claudeDir(), ".credentials.json"))).kind == loginReal
}

// --- Claude Code -------------------------------------------------------------------------------

func (p *EgressPlaceholders) healClaude(login egressLogin) {
	p.firstRunFiles()
	path := filepath.Join(p.claudeDir(), ".credentials.json")
	was := readShared(path)
	file := claudeFileOf(was)
	kind := file.kind
	if kind == loginWhole && (!file.hasScopes || !sameScopes(file.scopes, stringScopes(login.Scopes))) {
		kind = loginDamaged
	}
	p.heal(apigen.AgentTypeClaude, path, was, kind, claudePlaceholder(login, file.others), func() bool { return true })
}

// loginKind is what a login file holds.
type loginKind int

const (
	loginOther   loginKind = iota // not readable, or no login in a form known here: left alone
	loginMissing                  // no file
	loginReal                     // a token that is no placeholder
	loginWhole                    // the placeholder as it has to be
	loginDamaged                  // a placeholder that somebody wrote over
)

// loginFile is a login file without its tokens.
type loginFile struct {
	kind loginKind
	// others are Claude's members beside its own login: the logins of its MCP servers.
	others map[string]json.RawMessage
	// scopes are the scopes of Claude's placeholder, and hasScopes tells an explicit array from a missing or invalid one.
	scopes    []string
	hasScopes bool
	// email is the account that Antigravity's placeholder names.
	email string
}

// kindOf tells a placeholder by one of its tokens. Any other token beside it is a real one, and stays.
func kindOf(tokens ...string) loginKind {
	kind := loginOther
	for _, token := range tokens {
		switch {
		case token == egressPlaceholder:
			kind = loginDamaged
		case strings.TrimSpace(token) != "":
			return loginReal
		}
	}
	return kind
}

func claudeFileOf(file sharedFile) loginFile {
	if file.missing {
		return loginFile{kind: loginMissing}
	}
	top, ok := jsonMembers(file.content)
	if !ok {
		return loginFile{}
	}
	oauth, ok := jsonMembers(top["claudeAiOauth"])
	if !ok {
		return loginFile{}
	}
	access, refresh := jsonText(oauth["accessToken"]), jsonText(oauth["refreshToken"])
	kind := kindOf(access, refresh)
	scopes, hasScopes := jsonStrings(oauth["scopes"])
	if kind == loginDamaged && access == refresh &&
		jsonIs(oauth["expiresAt"], claudePlaceholderExpiresAt) && jsonIs(oauth["refreshTokenExpiresAt"], claudePlaceholderExpiresAt) {
		kind = loginWhole
	}
	delete(top, "claudeAiOauth")
	return loginFile{kind: kind, others: top, scopes: scopes, hasScopes: hasScopes}
}

func stringScopes(raw []any) []string {
	var scopes []string
	for _, scope := range raw {
		if text, ok := scope.(string); ok {
			scopes = append(scopes, text)
		}
	}
	return scopes
}

func sameScopes(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

// claudePlaceholder is placeholderFor of the runner. Remote Control checks the scopes locally.
func claudePlaceholder(login egressLogin, others map[string]json.RawMessage) string {
	var b strings.Builder
	expiry := strconv.FormatInt(claudePlaceholderExpiresAt, 10)
	b.WriteString(`{"claudeAiOauth":{"accessToken":"` + egressPlaceholder + `","refreshToken":"` + egressPlaceholder +
		`","expiresAt":` + expiry + `,"refreshTokenExpiresAt":` + expiry + `,"scopes":[`)
	comma := ""
	for _, text := range stringScopes(login.Scopes) {
		b.WriteString(comma + jsonQuote(text))
		comma = ","
	}
	b.WriteString("]")
	if login.SubscriptionType != nil {
		b.WriteString(`,"subscriptionType":` + jsonQuote(*login.SubscriptionType))
	}
	if login.RateLimitTier != nil {
		b.WriteString(`,"rateLimitTier":` + jsonQuote(*login.RateLimitTier))
	}
	b.WriteString("}")
	names := make([]string, 0, len(others))
	for name := range others {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		b.WriteString("," + jsonQuote(name) + ":" + string(others[name]))
	}
	return b.String() + "}\n"
}

// --- Antigravity -------------------------------------------------------------------------------

func (p *EgressPlaceholders) healAgy(login egressLogin) {
	dir := p.agyDir()
	if p.agyReadsUnified() {
		if p.news("unified", "read") {
			p.logger.Warn("agy reads a unified login on the volume, not the one of qits-egress; nothing is changed",
				"reason", daemonlog.NotSignedIn, "harness", apigen.AgentTypeAgy, "path", dir)
		}
		return
	}
	delete(p.said, "unified")
	email := strings.TrimSpace(login.IDTokenEmail)
	path := filepath.Join(dir, agyTokenFile)
	was := readShared(path)
	file := agyFileOf(was)
	kind := file.kind
	if kind == loginWhole && ((email != "" && email != file.email) || onVolume(filepath.Join(dir, agyUnifiedSessionFile))) {
		kind = loginDamaged
	}
	// A unified login that appears meanwhile is a sign-in of a person. One that lay beside a placeholder already is not
	// read by agy; one beside no file is left to the person too.
	unified := filepath.Join(dir, agyUnifiedTokenFile)
	beside := kind != loginMissing && notEmpty(unified)
	if p.heal(apigen.AgentTypeAgy, path, was, kind, agyPlaceholder(email), func() bool {
		return !p.agyReadsUnified() && (beside || !notEmpty(unified))
	}) {
		p.clearUnified(dir)
	}
}

// agyReadsUnified: with the marker, agy reads the unified login and not agyTokenFile (agy 1.6.4, qits-5626).
func (p *EgressPlaceholders) agyReadsUnified() bool {
	return onVolume(filepath.Join(p.agyDir(), agyUnifiedSessionFile)) && notEmpty(filepath.Join(p.agyDir(), agyUnifiedTokenFile))
}

// clearUnified takes the marker away, with which agy does not read the placeholder just written, and a unified file
// that holds no login. The runner removes any unified file here; a real login stays. A unified file that was not there
// is not removed either: one that is there by then is a sign-in that landed meanwhile.
func (p *EgressPlaceholders) clearUnified(dir string) {
	unified := filepath.Join(dir, agyUnifiedTokenFile)
	remove := []string{filepath.Join(dir, agyUnifiedSessionFile)}
	if onVolume(unified) {
		if notEmpty(unified) {
			if kind := agyFileOf(readShared(unified)).kind; kind != loginWhole && kind != loginDamaged {
				return
			}
		}
		remove = []string{unified, remove[0]}
	}
	if p.beforeSwap != nil {
		p.beforeSwap(unified)
	}
	for _, path := range remove {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			p.logger.Warn("a file of agy's unified sign-in could not be removed",
				"reason", daemonlog.IOFailed, "harness", apigen.AgentTypeAgy, "path", path, "err", err)
		}
	}
}

func agyFileOf(file sharedFile) loginFile {
	if file.missing {
		return loginFile{kind: loginMissing}
	}
	top, ok := jsonMembers(file.content)
	if !ok {
		return loginFile{}
	}
	nested, isNested := jsonMembers(top["token"])
	access, refresh := jsonText(nested["access_token"]), jsonText(nested["refresh_token"])
	kind := kindOf(access, refresh, jsonText(top["access_token"]), jsonText(top["refresh_token"]))
	// The expiry is agy's to change: qits-egress answers its refreshes with the placeholder.
	if kind == loginDamaged && isNested && access == egressPlaceholder && refresh == egressPlaceholder &&
		jsonText(top["auth_method"]) == agyPlaceholderAuthMethod {
		kind = loginWhole
	}
	return loginFile{kind: kind, email: jsonText(top["id_token_email"])}
}

// agyPlaceholder is agyPlaceholderFor of the runner.
func agyPlaceholder(email string) string {
	out := map[string]any{
		"auth_method": agyPlaceholderAuthMethod,
		"token": map[string]any{
			"access_token":  egressPlaceholder,
			"refresh_token": egressPlaceholder,
			"token_type":    "Bearer",
			"expires_in":    agyPlaceholderExpiresIn,
			"expiry":        agyPlaceholderExpiry,
		},
	}
	if email != "" {
		out["id_token_email"] = email
	}
	raw, _ := json.Marshal(out)
	return string(raw) + "\n"
}

// --- the first-run files -----------------------------------------------------------------------

// firstRunFallbackVersion is lastOnboardingVersion when claude does not tell its own, as in the runner.
const firstRunFallbackVersion = "2.1.283"

// firstRunFile answers what Claude Code asks a person on its first start: FirstRunKeys of the runner.
type firstRunFile struct {
	name    string
	mode    fs.FileMode
	content func(version string) string
	keys    [][]string
	flags   []string // keys whose false leaves the question open
}

var firstRunFiles = []firstRunFile{
	{
		name: ".claude.json", mode: 0o600,
		content: func(version string) string {
			return `{
  "hasCompletedOnboarding": true,
  "lastOnboardingVersion": ` + jsonQuote(version) + `,
  "remoteDialogSeen": true,
  "fullscreenUpsellSeenCount": 3,
  "passesUpsellSeenCount": 3,
  "hasSeenAutoModeEntryWarning": true,
  "hasSeenTasksHint": true,
  "voiceRequestsWhileLocked": true,
  "projects": {
    "/workspace": {
      "hasTrustDialogAccepted": true
    }
  }
}
`
		},
		keys: [][]string{{"hasCompletedOnboarding"}, {"lastOnboardingVersion"}, {"remoteDialogSeen"},
			{"fullscreenUpsellSeenCount"}, {"passesUpsellSeenCount"}, {"hasSeenAutoModeEntryWarning"}, {"hasSeenTasksHint"},
			{"voiceRequestsWhileLocked"},
			{"projects", "/workspace", "hasTrustDialogAccepted"}},
		flags: []string{"hasCompletedOnboarding", "remoteDialogSeen", "hasSeenAutoModeEntryWarning", "hasSeenTasksHint",
			"hasTrustDialogAccepted"},
	},
	{
		name: "settings.json", mode: 0o644,
		content: func(string) string {
			return `{
  "skipDangerousModePermissionPrompt": true,
  "tui": "fullscreen",
  "theme": "dark"
}
`
		},
		keys:  [][]string{{"skipDangerousModePermissionPrompt"}, {"tui"}, {"theme"}},
		flags: []string{"skipDangerousModePermissionPrompt"},
	},
}

// firstRunFiles creates the files that are missing and merges missing first-run keys into an existing
// .claude.json (for example, one created by `claude auth status` before the daemon could write it)
// using compare-and-swap so concurrent writes by Claude Code are never overwritten.
func (p *EgressPlaceholders) firstRunFiles() {
	for _, file := range firstRunFiles {
		path := filepath.Join(p.claudeDir(), file.name)
		if !onVolume(path) {
			version := ""
			if file.name == ".claude.json" {
				version = p.claudeVersion()
			}
			created, err := p.create(path, file.content(version), file.mode, func() bool { return true })
			if err != nil {
				if p.news(path, "not created") {
					p.logger.Warn("a first-run file of Claude Code could not be created",
						"reason", daemonlog.IOFailed, "path", path, "err", err)
				}
				continue
			}
			if created {
				p.inspected[path] = true
				p.logger.Info("a missing first-run file of Claude Code was created", "path", path)
			}
			continue
		}
		if p.inspected[path] {
			continue
		}
		p.inspected[path] = true
		was := readShared(path)
		if missing, ok := file.missingIn(was); !ok {
			p.logger.Warn("a configuration file of Claude Code cannot be read; it is left as it is",
				"reason", daemonlog.ConfigInvalid, "path", path)
		} else if len(missing) > 0 {
			if file.name == ".claude.json" {
				merged, ok := file.mergeMissing(was.content, file.content(p.claudeVersion()))
				if ok {
					written, err := p.replace(path, merged, was, func() bool { return true })
					if err != nil {
						p.logger.Warn("a configuration file of Claude Code could not be updated",
							"reason", daemonlog.IOFailed, "path", path, "err", err)
					} else if written {
						p.logger.Info("missing first-run keys were merged into a configuration file of Claude Code",
							"path", path, "count", len(missing), "configKeys", missing)
					} else {
						p.logger.Info("a configuration file of Claude Code changed before first-run keys could be merged; it is left as it is",
							"path", path, "count", len(missing), "configKeys", missing)
					}
					continue
				}
			}
			p.logger.Info("a configuration file of Claude Code lacks first-run keys; it is left as it is",
				"path", path, "count", len(missing), "configKeys", missing)
		}
	}
}

// mergeMissing fills any keys that are missingIn content from defaults without overwriting existing
// non-missing keys. It returns the updated JSON document or ok=false if merging could not preserve
// the existing structure.
func (f firstRunFile) mergeMissing(content []byte, defaults string) (string, bool) {
	top, ok := jsonMembers(content)
	if !ok {
		return "", false
	}
	defTop, ok := jsonMembers([]byte(defaults))
	if !ok {
		return "", false
	}
	changed := false
	for _, key := range f.keys {
		if setMissingKey(top, defTop, key, f.flags) {
			changed = true
		}
	}
	if !changed {
		return "", false
	}
	encoded, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return "", false
	}
	return string(encoded) + "\n", true
}

func setMissingKey(dst, src map[string]json.RawMessage, path, flags []string) bool {
	k := path[0]
	defVal, hasDef := src[k]
	if !hasDef {
		return false
	}
	if len(path) == 1 {
		cur := string(bytes.TrimSpace(dst[k]))
		if cur == "" || cur == "null" || (cur != "true" && slices.Contains(flags, k)) {
			dst[k] = defVal
			return true
		}
		return false
	}
	srcChild, ok := jsonMembers(defVal)
	if !ok {
		return false
	}
	cur := string(bytes.TrimSpace(dst[k]))
	var dstChild map[string]json.RawMessage
	if cur == "" || cur == "null" {
		dstChild = make(map[string]json.RawMessage)
	} else {
		dstChild, ok = jsonMembers(dst[k])
		if !ok {
			return false
		}
	}
	if !setMissingKey(dstChild, srcChild, path[1:], flags) {
		return false
	}
	raw, err := json.Marshal(dstChild)
	if err != nil {
		return false
	}
	dst[k] = raw
	return true
}

// missingIn names the keys that are absent or null in content, and the flags that are false.
func (f firstRunFile) missingIn(file sharedFile) (missing []string, ok bool) {
	top, ok := jsonMembers(file.content)
	if !ok {
		return nil, false
	}
	for _, key := range f.keys {
		in, last := top, key[len(key)-1]
		for _, step := range key[:len(key)-1] {
			in, _ = jsonMembers(in[step])
		}
		value := string(bytes.TrimSpace(in[last]))
		if value == "" || value == "null" || (value != "true" && slices.Contains(f.flags, last)) {
			missing = append(missing, strings.Join(key, "."))
		}
	}
	return missing, true
}

func (p *EgressPlaceholders) claudeVersion() string {
	if p.processes != nil {
		result, err := p.processes.Exec([]string{"claude", "--version"}, p.mount, map[string]string{"HOME": p.mount}, 10*time.Second)
		if words := strings.Fields(result.Stdout); err == nil && !result.TimedOut && len(words) > 0 && words[0][0] >= '0' && words[0][0] <= '9' {
			return words[0]
		}
	}
	return firstRunFallbackVersion
}

// --- files that others write too ---------------------------------------------------------------

// sharedFile is a file of the volume as it was read. Without missing and content it could not be read.
type sharedFile struct {
	missing bool
	content []byte
	digest  [sha256.Size]byte
}

func readShared(path string) sharedFile {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return sharedFile{missing: true}
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > sharedFileMax {
		return sharedFile{}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return sharedFile{}
	}
	return sharedFile{content: content, digest: sha256.Sum256(content)}
}

// onVolume counts a path that cannot be looked at as there, so that nothing is made in its place.
func onVolume(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

func notEmpty(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return !info.Mode().IsRegular() || info.Size() > 0
}

// heal makes a missing placeholder, or replaces a damaged one, while still holds. It reports whether it wrote.
func (p *EgressPlaceholders) heal(harness apigen.AgentType, path string, was sharedFile, kind loginKind, content string, still func() bool) bool {
	var written bool
	var err error
	switch kind {
	case loginMissing:
		written, err = p.create(path, content, 0o600, still)
	case loginDamaged:
		written, err = p.replace(path, content, was, still)
	default:
		delete(p.said, path)
		return false
	}
	if err != nil {
		if p.news(path, "not written") {
			p.logger.Warn("the placeholder of a login that qits-egress holds could not be written",
				"reason", daemonlog.IOFailed, "harness", harness, "path", path, "err", err)
		}
		return false
	}
	delete(p.said, path)
	if written {
		result := "created"
		if kind == loginDamaged {
			result = "healed"
		}
		p.logger.Info("the placeholder of a login that qits-egress holds was written", "harness", harness, "result", result)
	}
	return written
}

// create makes path whole, and only where nobody else was first: link(2) fails on an existing name.
func (p *EgressPlaceholders) create(path, content string, mode fs.FileMode, still func() bool) (bool, error) {
	// Without the volume the file would land in the container's own layer.
	if info, err := os.Stat(p.mount); err != nil || !info.IsDir() {
		return false, errors.New("the credential volume is not there")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	next, err := writeBeside(path, content, mode)
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(next) }()
	if p.beforeSwap != nil {
		p.beforeSwap(path)
	}
	if !still() {
		return false, nil
	}
	if err := os.Link(next, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// replace puts content in the place of path while that is still the file that was read.
func (p *EgressPlaceholders) replace(path, content string, was sharedFile, still func() bool) (bool, error) {
	next, err := writeBeside(path, content, 0o600)
	if err != nil {
		return false, err
	}
	if p.beforeSwap != nil {
		p.beforeSwap(path)
	}
	if now := readShared(path); !still() || now.missing || now.content == nil || now.digest != was.digest {
		return false, os.Remove(next)
	}
	if err := os.Rename(next, path); err != nil {
		_ = os.Remove(next)
		return false, err
	}
	return true, nil
}

// writeBeside writes content to a new file beside path and answers its name.
func writeBeside(path, content string, mode fs.FileMode) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".qits-egress.*") // 0600
	if err != nil {
		return "", err
	}
	_, err = file.WriteString(content)
	if err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// --- JSON, never quoted in an error --------------------------------------------------------------

func jsonMembers(raw []byte) (map[string]json.RawMessage, bool) {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return nil, false
	}
	return members, true
}

func jsonText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

func jsonStrings(raw json.RawMessage) ([]string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	var list []string
	if json.Unmarshal(trimmed, &list) != nil {
		return nil, false
	}
	return list, true
}

func jsonIs(raw json.RawMessage, want int64) bool {
	var number float64
	return len(raw) > 0 && json.Unmarshal(raw, &number) == nil && number == float64(want)
}

func jsonQuote(text string) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return strings.TrimSuffix(b.String(), "\n")
}
