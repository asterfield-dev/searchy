package bot

import (
	"net/netip"
	"net/url"
	"strings"
)

// publicHTTPS reports whether raw is a plain https URL on a public host name.
// Providers never need a literal address, a port, credentials or a local name,
// and each of those can lead Telegram or the bot itself to a private endpoint.
func publicHTTPS(raw string) bool {
	if raw == "" || len(raw) > 4096 || strings.ContainsAny(raw, "\\ \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, suffix := range []string{".local", ".localhost", ".internal", ".lan", ".home", ".onion", ".test", ".invalid"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	numeric := true
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			switch {
			case r >= '0' && r <= '9':
			case r >= 'a' && r <= 'z', r == '-':
				numeric = false
			default:
				return false
			}
		}
	}
	return !numeric // 127.1 and similar are addresses to some resolvers
}
