package httpx

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func anyURL(string) bool { return true }

func TestPublicURL(t *testing.T) {
	for _, raw := range []string{
		"", "http://example.com/a.jpg", "ftp://example.com/a.jpg", "//example.com/a.jpg", "https:example.com/a.jpg",
		"https://127.0.0.1/a.jpg", "https://[::1]/a.jpg", "https://[::ffff:127.0.0.1]/a.jpg",
		"https://169.254.169.254/latest", "https://2130706433/a.jpg", "https://127.1/a.jpg", "https://0x7f.1/a.jpg", "https://0177.0.0.1/a.jpg",
		"https://user:pass@example.com/a.jpg", "https://example.com:8443/a.jpg", "https://example.com./a.jpg",
		"https://localhost/a.jpg", "https://searxng/a.jpg", "https://media.local/a.jpg", "https://printer.internal/a.jpg",
		"https://x.lan/a.jpg", "https://a.onion/x", "https://a.test/x", "https://a.invalid/x",
		"https://example.com\\@127.0.0.1/a.jpg", "https://example.com/a\n.jpg", "https://example.com/a b.jpg",
		"https://-bad.example.com/a.jpg", "https://a..example.com/a.jpg",
		"https://example.com/" + strings.Repeat("a", 4096),
	} {
		if PublicURL(raw) {
			t.Errorf("PublicURL accepted %q", raw)
		}
	}
	for _, raw := range []string{"https://example.com/a.jpg", "https://CDN.example.org:443/a.jpg?x=1", "https://1.example.com/a"} {
		if !PublicURL(raw) {
			t.Errorf("PublicURL refused %q", raw)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for _, raw := range []string{
		"0.0.0.0", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.0.0.9", "192.0.2.1", "192.168.1.1", "198.18.0.1", "198.51.100.7", "203.0.113.9", "224.0.0.1",
		"240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "::7f00:1", "fe80::1", "fe80::1%en0", "fc00::1", "fd00::1",
		"fec0::1", "ff02::1", "100::1", "2001::1", "2001:db8::1", "3fff::1", "2002:7f00:1::1",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::1",
	} {
		if PublicAddr(netip.MustParseAddr(raw)) {
			t.Errorf("PublicAddr accepted %s", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "172.32.0.1", "::ffff:8.8.8.8", "2606:4700:4700::1111", "64:ff9b::808:808"} {
		if !PublicAddr(netip.MustParseAddr(raw)) {
			t.Errorf("PublicAddr refused %s", raw)
		}
	}
	if PublicAddr(netip.Addr{}) {
		t.Error("PublicAddr accepted the zero address")
	}
}

func fetches(t *testing.T, client *http.Client, target string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// The name passes the URL check and only its address gives it away, which is all
// a rebinding attack ever shows. The connection itself has to be refused.
func TestGuardChecksTheAddressItConnectsTo(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	byName := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)

	if !fetches(t, NewGuarded(anyURL, netip.Addr.IsLoopback), byName) || hits.Load() != 1 {
		t.Fatalf("control request failed after %d hits", hits.Load())
	}
	for _, target := range []string{byName, server.URL} {
		if fetches(t, NewGuarded(anyURL, PublicAddr), target) || hits.Load() != 1 {
			t.Fatalf("a private address was reached through %s", target)
		}
	}
}

func TestNewPublicRefusesTheLocalNetwork(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	client := NewPublic()
	for _, target := range []string{
		server.URL, "http://169.254.169.254/latest/meta-data", "https://searxng:8080/search", "file:///etc/passwd", "",
	} {
		if fetches(t, client, target) {
			t.Errorf("fetched %q", target)
		}
	}
	if hits.Load() != 0 {
		t.Error("a loopback server was reached")
	}
	transport := client.Transport.(guard).Transport
	// ProxyFromEnvironment would hand the connecting to HTTPS_PROXY.
	if transport.Proxy != nil {
		t.Error("a proxy can connect in place of the guarded dialer")
	}
	if transport.MaxResponseHeaderBytes <= 0 {
		t.Error("response headers are not bounded")
	}
}

func TestGuardChecksEveryRedirect(t *testing.T) {
	var secret atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc("/hop/{left}", func(w http.ResponseWriter, r *http.Request) {
		if left, _ := strconv.Atoi(r.PathValue("left")); left > 0 {
			http.Redirect(w, r, fmt.Sprintf("/hop/%d", left-1), http.StatusFound)
		}
	})
	mux.HandleFunc("/to", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("url"), http.StatusFound)
	})
	mux.HandleFunc("/secret", func(http.ResponseWriter, *http.Request) { secret.Add(1) })
	client := NewGuarded(func(raw string) bool { return !strings.HasSuffix(raw, "/secret") }, netip.Addr.IsLoopback)
	for path, want := range map[string]bool{
		fmt.Sprintf("/hop/%d", maxRedirects):           true,
		fmt.Sprintf("/hop/%d", maxRedirects+1):         false,
		"/secret":                                      false, // the first URL is checked as well
		"/to?url=" + url.QueryEscape("/secret"):        false,
		"/to?url=" + url.QueryEscape("http://8.8.8.8"): false, // the address check applies to the hop
	} {
		if got := fetches(t, client, server.URL+path); got != want {
			t.Errorf("%s fetched = %v, want %v", path, got, want)
		}
	}
	if secret.Load() != 0 {
		t.Error("a refused URL was requested")
	}
}

func TestGuardBoundsResponseHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Filler", strings.Repeat("x", 128<<10))
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	if fetches(t, NewGuarded(anyURL, netip.Addr.IsLoopback), server.URL) {
		t.Error("128 KiB of headers were accepted")
	}
}

// Whatever PublicURL accepts, the transport has to dial a DNS name on 443.
func FuzzPublicURLNamesAHost(f *testing.F) {
	for _, raw := range []string{"https://example.com/a", "https://0x7f.1/", "https://example.com:443/", "https://[::1]/", "https://1.2.3.4.nip.io/", "https://a.b%2ec/", "https://xn--e1afmkfd.xn--p1ai/", "https://a.com:0443/"} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if !PublicURL(raw) {
			return
		}
		dialed := ""
		tr := &http.Transport{DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, net.ErrClosed
		}}
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			return
		}
		_, _ = tr.RoundTrip(req)
		if dialed == "" {
			return
		}
		host, port, err := net.SplitHostPort(dialed)
		if err != nil || port != "443" {
			t.Fatalf("%q dials %q", raw, dialed)
		}
		if _, err := netip.ParseAddr(host); err == nil {
			t.Fatalf("%q dials the address %q", raw, dialed)
		}
		if u, _ := url.Parse(raw); u.Hostname() == "" {
			t.Fatal(raw)
		}
	})
}

// The IANA special-purpose registries, checked against the list in the code.
func TestSpecialPurposeRanges(t *testing.T) {
	for _, cidr := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "224.0.0.0/4",
		"::1/128", "::/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "100:0:0:1::/64", "2001::/32", "2001:2::/48", "2001:db8::/32", "2001:10::/28", "2001:20::/28", "2002::/16", "3fff::/20", "5f00::/16", "fc00::/7", "fe80::/10", "ff00::/8", "fec0::/10",
		"64:ff9b::10.0.0.0/104", "64:ff9b::127.0.0.0/104", "64:ff9b::169.254.0.0/112", "64:ff9b::192.168.0.0/112", "::ffff:0:10.0.0.0/112", "::10.0.0.0/104",
	} {
		p := netip.MustParsePrefix(cidr)
		first := p.Masked().Addr()
		last := first.AsSlice()
		for bit := p.Bits(); bit < len(last)*8; bit++ {
			last[bit/8] |= 1 << (7 - bit%8)
		}
		end, _ := netip.AddrFromSlice(last)
		if cidr == "::ffff:0:0/96" {
			continue // means the IPv4 address inside
		}
		if PublicAddr(first) || PublicAddr(end) {
			t.Errorf("%s: %s %v, %s %v", cidr, first, PublicAddr(first), end, PublicAddr(end))
		}
	}
}
