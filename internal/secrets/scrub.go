package secrets

import "strings"

// ScrubDaemon strips delivery and loopback API tokens from base while preserving QITS_TOKEN
// and QITS_TOKEN_SUBJECT so git's credential helper and `qits checkout-daemon` can authenticate
// as the container (mirrors Java DaemonSecrets.scrubDaemon).
func ScrubDaemon(base []string) []string {
	drop := map[string]struct{}{
		DeliveryToken:           {},
		DeliveryTokenSubject:    {},
		ProjectsDaemonAPIToken:  {},
		WorkspaceDaemonAPIToken: {},
	}
	out := make([]string, 0, len(base))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, blocked := drop[key]; blocked {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}
