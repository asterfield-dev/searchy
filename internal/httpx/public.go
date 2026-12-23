package httpx

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// maxRedirects is how many hops a client from NewPublic follows.
const maxRedirects = 3

var (
	errRefusedURL     = errors.New("httpx: not a public https URL")
	errRefusedAddress = errors.New("httpx: host is not on the public internet")
	errRedirects      = errors.New("httpx: too many redirects")
)

// NewPublic returns a client for URLs that strangers chose, such as the pictures
// a search found. It must never become a way into the network searchy runs in:
// every URL, redirects included, has to pass PublicURL, and every address it
// connects to PublicAddr. Callers bound the request by context and the body
// themselves.
func NewPublic() *http.Client { return NewGuarded(PublicURL, PublicAddr) }

// NewGuarded is NewPublic with other rules. Tests need it to reach their own
// servers, with netip.Addr.IsLoopback for allowAddr. Everything else belongs on
// NewPublic, which has no switch to turn a rule off.
//
// The address is checked while dialing, after DNS. Resolving the name up front
// would let it answer with a public address for the check and a private one for
// the connection.
func NewGuarded(allowURL func(string) bool, allowAddr func(netip.Addr) bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   4 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil || !allowAddr(target.Addr()) {
				return errRefusedAddress
			}
			return nil
		},
	}
	return &http.Client{
		Transport: guard{allowURL: allowURL, Transport: &http.Transport{
			// No proxy, not even one from the environment: it would do the
			// connecting, and the address check would only ever see the proxy.
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
			// The same reasons as in New: find dead connections before a request
			// does, and resume TLS sessions.
			HTTP2:                  &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 5 * time.Second},
			TLSClientConfig:        &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(0)},
			TLSHandshakeTimeout:    4 * time.Second,
			ResponseHeaderTimeout:  8 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		}},
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errRedirects
			}
			return nil
		},
	}
}

// guard checks the URL of every request, the first one and each redirect alike.
type guard struct {
	*http.Transport
	allowURL func(string) bool
}

func (g guard) RoundTrip(req *http.Request) (*http.Response, error) {
	if !g.allowURL(req.URL.String()) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errRefusedURL
	}
	return g.Transport.RoundTrip(req)
}

// PublicURL reports whether raw is a plain https URL on a public host name.
// Providers never need a literal address, a port, credentials or a local name,
// and each of those can lead to a private endpoint, for searchy as well as for
// Telegram fetching the URL.
func PublicURL(raw string) bool {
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
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r == '-') {
				return false
			}
		}
	}
	// Resolvers also read 127.1, 0177.0.0.1 and 0x7f.1 as IPv4. No top-level
	// domain starts with a digit, so the last label tells them from a name.
	last := host[strings.LastIndexByte(host, '.')+1]
	return last < '0' || last > '9'
}

// nonPublic lists the ranges inside otherwise routable space that never belong
// to a media host. IPv6 outside 2000::/3 is refused by PublicAddr itself.
var nonPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, cidr := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "3fff::/20",
		"2002::/16", // 6to4 wraps an IPv4 address, a private one included
	} {
		out = append(out, netip.MustParsePrefix(cidr))
	}
	return out
}()

var (
	globalIPv6 = netip.MustParsePrefix("2000::/3")
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
)

// PublicAddr reports whether addr is an ordinary internet address, as opposed to
// this machine, its network, a cloud metadata service or reserved space.
func PublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if nat64.Contains(addr) {
		// An IPv6-only network reaches IPv4 hosts this way. What counts is the
		// address behind the translator.
		wrapped := addr.As16()
		addr = netip.AddrFrom4([4]byte(wrapped[12:]))
	}
	if addr.Is6() && !globalIPv6.Contains(addr) {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
