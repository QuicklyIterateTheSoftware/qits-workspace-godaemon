package signinmode

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Kind is what a login file is.
type Kind string

const (
	KindMissing     Kind = "MISSING"
	KindEmpty       Kind = "EMPTY"       // names no usable login
	KindReal        Kind = "REAL"        // the only one that is sent
	KindPlaceholder Kind = "PLACEHOLDER" // qits-egress holds that login
	KindUnreadable  Kind = "UNREADABLE"
)

const (
	placeholder  = "qits-egress-placeholder"
	loginFileMax = 1 << 20
)

// Login is a login file as read. It prints only its kind.
type Login struct {
	Kind Kind
	// body is the body of the PUT to qits-egress, of a real login only.
	body json.RawMessage
	// secrets are the tokens of the file, of any kind.
	secrets []string
}

func (l Login) String() string   { return "Login[" + string(l.Kind) + "]" }
func (l Login) GoString() string { return l.String() }

// readLogin reads the login that harness left below home. Its errors are only a kind, as their text could quote the file.
func readLogin(harness, home string) Login {
	path, parse := filepath.Join(home, ".claude", ".credentials.json"), ParseCredential
	if harness == harnessAgy {
		path, parse = filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token"), ParseAgyCredential
	}
	// Not blocking, as the path could be a pipe.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return Login{Kind: KindMissing}
	}
	if err != nil {
		return Login{Kind: KindUnreadable}
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return Login{Kind: KindUnreadable}
	}
	content, err := io.ReadAll(io.LimitReader(file, loginFileMax+1))
	if err != nil || len(content) > loginFileMax {
		return Login{Kind: KindUnreadable}
	}
	return parse(content)
}

// ParseCredential reads Claude Code's .credentials.json.
func ParseCredential(content []byte) Login {
	file, ok := object(content)
	if !ok {
		return Login{Kind: KindUnreadable}
	}
	oauth, ok := object(file["claudeAiOauth"])
	if !ok {
		return Login{Kind: KindEmpty}
	}
	login := loginOf(text(oauth["accessToken"]), text(oauth["refreshToken"]))
	if login.secrets[0] == "" {
		login.Kind = KindEmpty
	}
	if login.Kind == KindReal {
		login.body = Body(oauth)
	}
	return login
}

// loginOf is a placeholder with one of its tokens, else a real login.
func loginOf(access, refresh string) Login {
	login := Login{Kind: KindReal, secrets: []string{strings.TrimSpace(access), strings.TrimSpace(refresh)}}
	if access == placeholder || refresh == placeholder {
		login.Kind = KindPlaceholder
	}
	return login
}

// Body is the body of the PUT to qits-egress for Claude: the fields that it takes, those the login has, in this order.
func Body(oauth map[string]json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	for _, field := range []string{"accessToken", "refreshToken", "expiresAt", "refreshTokenExpiresAt", "scopes",
		"subscriptionType", "rateLimitTier"} {
		raw, ok := oauth[field]
		if !ok {
			continue
		}
		b.WriteString(`,"` + field + `":`)
		_ = json.Compact(&b, raw) // it was parsed before
	}
	return json.RawMessage("{" + strings.TrimPrefix(b.String(), ",") + "}")
}

// ParseAgyCredential reads Antigravity's antigravity-oauth-token, whose token is nested or not.
func ParseAgyCredential(content []byte) Login {
	top, ok := object(content)
	if !ok {
		return Login{Kind: KindUnreadable}
	}
	token := top
	if nested, ok := object(top["token"]); ok {
		token = nested
	}
	login := loginOf(text(token["access_token"]), text(token["refresh_token"]))
	if login.Kind == KindReal && (login.secrets[0] == "" || login.secrets[1] == "") {
		login.Kind = KindEmpty
	}
	if login.Kind == KindReal {
		login.body = AgyBody(top, token)
	}
	return login
}

// AgyBody is the body of the PUT to qits-egress for Antigravity.
func AgyBody(top, token map[string]json.RawMessage) json.RawMessage {
	body := struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    *int64 `json:"expiresAt,omitempty"` // milliseconds
		AuthMethod   string `json:"authMethod,omitempty"`
		IDTokenEmail string `json:"idTokenEmail,omitempty"`
	}{AccessToken: text(token["access_token"]), RefreshToken: text(token["refresh_token"]),
		AuthMethod: text(top["auth_method"]), IDTokenEmail: text(top["id_token_email"])}
	if expiry, err := time.Parse(time.RFC3339Nano, text(token["expiry"])); err == nil {
		body.ExpiresAt = new(expiry.UnixMilli())
	}
	raw, _ := json.Marshal(body)
	return raw
}

func object(raw []byte) (map[string]json.RawMessage, bool) {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return nil, false
	}
	return members, true
}

// text is a JSON string, "" for anything else.
func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
