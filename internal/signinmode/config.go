// Package signinmode is the daemon's sign-in mode (qits-5828): it runs the login of one harness in a home of its own,
// relays the sign-in URL and the person's code over one socket, and hands the login over there. The contract of the
// socket is docs/sign-in-socket.md.
//
// The login, the code, the token and the sign-in URL are in no log line, error or detail. So a line here never quotes the
// CLI, a frame, an address or the text of an error of the network, and a detail goes through scrubbed.
package signinmode

import (
	"net"
	"net/url"
	"strings"
)

// The variables of the mode. Load takes all of them out of the environment.
const (
	EnvHarness = "QITS_SIGN_IN_HARNESS"
	EnvURL     = "QITS_SIGN_IN_URL"
	EnvToken   = "QITS_SIGN_IN_TOKEN"
)

const (
	harnessClaude = "claude"
	harnessAgy    = "agy"
)

// Config is what one sign-in needs. It prints only the harness.
type Config struct {
	harness string
	address string // of the socket
	token   string // good for one connection
}

func (c Config) String() string   { return "Config[" + c.harness + "]" }
func (c Config) GoString() string { return c.String() }

// Load reads the variables, the token first, and removes them. It answers the names of those that are missing or wrong,
// never a value.
func Load(getenv func(string) string, unset func(string) error) (Config, []string) {
	take := func(name string) string {
		value := strings.TrimSpace(getenv(name))
		_ = unset(name)
		return value
	}
	cfg := Config{token: take(EnvToken), harness: take(EnvHarness), address: take(EnvURL)}
	var wrong []string
	if cfg.harness != harnessClaude && cfg.harness != harnessAgy {
		wrong = append(wrong, EnvHarness)
		cfg.harness = ""
	}
	if !socketAddress(cfg.address) {
		wrong = append(wrong, EnvURL)
	}
	// net/http refuses such a header without sending anything, which would look like a service that does not answer.
	if cfg.token == "" || strings.ContainsFunc(cfg.token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		wrong = append(wrong, EnvToken)
	}
	return cfg, wrong
}

// socketAddress: wss, or ws to this machine, for tests. The token goes there.
func socketAddress(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "wss":
		return true
	case "ws":
		ip := net.ParseIP(u.Hostname())
		return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	}
	return false
}
