package bot

import (
	"bytes"
	"context"
	"fmt"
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

// loopbackMedia is the production fetcher with a policy for test servers: any
// URL, but only addresses of this machine.
func loopbackMedia() *mediaFetcher {
	return newMediaFetcher(anyURL, netip.Addr.IsLoopback)
}

func anyURL(string) bool { return true }

func TestPublicHTTPS(t *testing.T) {
	for _, raw := range []string{
		"", "http://example.com/a.jpg", "ftp://example.com/a.jpg", "//example.com/a.jpg", "https:example.com/a.jpg",
		"https://127.0.0.1/a.jpg", "https://[::1]/a.jpg", "https://[::ffff:127.0.0.1]/a.jpg",
		"https://169.254.169.254/latest", "https://2130706433/a.jpg", "https://127.1/a.jpg",
		"https://user:pass@example.com/a.jpg", "https://example.com:8443/a.jpg", "https://example.com./a.jpg",
		"https://localhost/a.jpg", "https://searxng/a.jpg", "https://media.local/a.jpg", "https://printer.internal/a.jpg",
		"https://x.lan/a.jpg", "https://a.onion/x", "https://a.test/x", "https://a.invalid/x",
		"https://example.com\\@127.0.0.1/a.jpg", "https://example.com/a\n.jpg", "https://example.com/a b.jpg",
		"https://-bad.example.com/a.jpg", "https://a..example.com/a.jpg",
		"https://example.com/" + strings.Repeat("a", 4096),
	} {
		if publicHTTPS(raw) {
			t.Errorf("publicHTTPS accepted %q", raw)
		}
	}
	for _, raw := range []string{"https://example.com/a.jpg", "https://CDN.example.org:443/a.jpg?x=1", "https://1.example.com/a"} {
		if !publicHTTPS(raw) {
			t.Errorf("publicHTTPS refused %q", raw)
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
		if publicAddr(netip.MustParseAddr(raw)) {
			t.Errorf("publicAddr accepted %s", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "172.32.0.1", "::ffff:8.8.8.8", "2606:4700:4700::1111", "64:ff9b::808:808"} {
		if !publicAddr(netip.MustParseAddr(raw)) {
			t.Errorf("publicAddr refused %s", raw)
		}
	}
	if publicAddr(netip.Addr{}) {
		t.Error("publicAddr accepted the zero address")
	}
}

// The name passes the URL check and only its address gives it away, which is all
// a rebinding attack ever shows. The connection itself has to be refused.
func TestMediaFetchChecksTheAddressItConnectsTo(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(testJPEG(t))
	}))
	defer server.Close()
	byName := strings.Replace(server.URL, "127.0.0.1", "localhost", 1) + "/cover.jpg"

	if _, ok := loopbackMedia().fetch(context.Background(), byName, maxCoverBytes); !ok || hits.Load() != 1 {
		t.Fatalf("control fetch failed after %d hits", hits.Load())
	}
	guarded := newMediaFetcher(anyURL, publicAddr)
	for _, target := range []string{byName, server.URL + "/cover.jpg"} {
		if _, ok := guarded.fetch(context.Background(), target, maxCoverBytes); ok || hits.Load() != 1 {
			t.Fatalf("a private address was reached through %s", target)
		}
	}
}

func TestProductionMediaFetcherIsGuarded(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	media := NewHandlers(Options{Logger: discardLogger()}).media
	for _, target := range []string{
		server.URL + "/cover.jpg", "http://169.254.169.254/latest/meta-data", "https://searxng:8080/search",
		"file:///etc/passwd", "", "://bad url",
	} {
		if _, ok := media.fetch(context.Background(), target, maxCoverBytes); ok {
			t.Errorf("fetched %q", target)
		}
	}
	if hits.Load() != 0 {
		t.Error("a loopback server was reached")
	}
	// ProxyFromEnvironment would hand the connecting to HTTPS_PROXY.
	if media.client.Transport.(*http.Transport).Proxy != nil {
		t.Error("a proxy can connect in place of the guarded dialer")
	}
}

func TestMediaFetchRevalidatesRedirects(t *testing.T) {
	var secret atomic.Int32
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	mux.HandleFunc("/hop/{left}", func(w http.ResponseWriter, r *http.Request) {
		left, _ := strconv.Atoi(r.PathValue("left"))
		if left == 0 {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testJPEG(t))
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/hop/%d", left-1), http.StatusFound)
	})
	mux.HandleFunc("/to", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("url"), http.StatusFound)
	})
	mux.HandleFunc("/secret", func(w http.ResponseWriter, _ *http.Request) {
		secret.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(testJPEG(t))
	})
	media := newMediaFetcher(func(raw string) bool { return !strings.HasSuffix(raw, "/secret") }, netip.Addr.IsLoopback)
	for path, want := range map[string]bool{
		fmt.Sprintf("/hop/%d", maxMediaRedirects):      true,
		fmt.Sprintf("/hop/%d", maxMediaRedirects+1):    false,
		"/to?url=" + url.QueryEscape("/secret"):        false, // the URL check applies to the hop
		"/to?url=" + url.QueryEscape("http://8.8.8.8"): false, // and so does the address check
	} {
		if _, ok := media.fetch(context.Background(), server.URL+path, maxCoverBytes); ok != want {
			t.Errorf("%s fetched = %v, want %v", path, ok, want)
		}
	}
	if secret.Load() != 0 {
		t.Error("a refused redirect target was requested")
	}
}

func TestMediaFetchEnforcesTypeAndSize(t *testing.T) {
	const limit = 1000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, size := "image/jpeg", limit
		switch r.URL.Path {
		case "/html":
			kind = "text/html"
		case "/octets":
			kind = "application/octet-stream"
		case "/empty":
			size = 0
		case "/announced-too-big":
			size = limit + 1
			w.Header().Set("Content-Length", strconv.Itoa(size))
		case "/streamed-too-big":
			size = limit + 1
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/endless-error":
			w.WriteHeader(http.StatusNotFound)
			for r.Context().Err() == nil {
				if _, err := w.Write(make([]byte, 32<<10)); err != nil {
					return
				}
			}
			return
		}
		w.Header().Set("Content-Type", kind)
		if strings.HasPrefix(r.URL.Path, "/streamed") {
			w.(http.Flusher).Flush() // no Content-Length
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), size))
	}))
	defer server.Close()
	media := loopbackMedia()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for path, want := range map[string]bool{
		"/at-the-limit": true, "/streamed": true,
		"/html": false, "/octets": false, "/empty": false, "/missing": false,
		"/announced-too-big": false, "/streamed-too-big": false, "/endless-error": false,
	} {
		data, ok := media.fetch(ctx, server.URL+path, limit)
		if ok != want || ok && len(data) != limit {
			t.Errorf("%s fetched = %v (%d bytes), want %v", path, ok, len(data), want)
		}
	}
	if ctx.Err() != nil {
		t.Error("an endless body held the fetch until its deadline")
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, ok := media.fetch(cancelled, server.URL+"/at-the-limit", limit); ok {
		t.Error("a cancelled context fetched")
	}
}
