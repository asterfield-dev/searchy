package bot

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

const (
	// maxCoverBytes caps one grid cover. Covers are thumbnails; anything near
	// this size is not one.
	maxCoverBytes = 5 << 20
	// maxPhotoBytes is Telegram's own limit for an uploaded photo.
	maxPhotoBytes = 10 << 20
	// maxDrainBytes is read from a refused response so its connection can be
	// reused. A longer body is not worth the wait: the connection is dropped.
	maxDrainBytes     = 64 << 10
	maxMediaRedirects = 3
)

var (
	errPrivateAddress = errors.New("media host is not on the public internet")
	errUnsafeRedirect = errors.New("media redirect refused")
)

// mediaFetcher downloads pictures a search found. Third parties choose those
// URLs, so it must never become a way into the network the bot runs in.
type mediaFetcher struct {
	client   *http.Client
	allowURL func(string) bool
}

// newMediaFetcher builds a fetcher that asks allowURL about every URL, redirects
// included, and allowAddr about every address it is about to connect to. The bot
// uses publicHTTPS and publicAddr.
//
// The address is checked while dialing, after DNS. Resolving the name up front
// would let it answer with a public address for the check and a private one for
// the connection.
func newMediaFetcher(allowURL func(string) bool, allowAddr func(netip.Addr) bool) *mediaFetcher {
	dialer := &net.Dialer{
		Timeout:   4 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil || !allowAddr(target.Addr()) {
				return errPrivateAddress
			}
			return nil
		},
	}
	return &mediaFetcher{
		allowURL: allowURL,
		client: &http.Client{
			Transport: &http.Transport{
				// No proxy, not even one from the environment: it would do the
				// connecting, and the address check would only ever see the proxy.
				Proxy:                  nil,
				DialContext:            dialer.DialContext,
				ForceAttemptHTTP2:      true,
				MaxIdleConns:           64,
				MaxIdleConnsPerHost:    gridPageSize,
				IdleConnTimeout:        90 * time.Second,
				TLSHandshakeTimeout:    4 * time.Second,
				ResponseHeaderTimeout:  8 * time.Second,
				MaxResponseHeaderBytes: 64 << 10,
			},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > maxMediaRedirects || !allowURL(req.URL.String()) {
					return errUnsafeRedirect
				}
				return nil
			},
		},
	}
}

// fetch downloads one picture, at most limit bytes of it. Sending bytes instead
// of handing Telegram the URL avoids WEBPAGE_CURL_FAILED and lets the grid be
// composed here.
func (f *mediaFetcher) fetch(ctx context.Context, url string, limit int64) ([]byte, bool) {
	if f == nil || !f.allowURL(url) {
		return nil, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; searchy-bot/1.0)")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainBytes)
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return nil, false
	}
	return data, true
}

// nonPublic lists the ranges inside otherwise routable space that never belong
// to a media host. IPv6 outside 2000::/3 is refused by publicAddr itself.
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

// publicAddr reports whether addr is an ordinary internet address, as opposed to
// this machine, its network, a cloud metadata service or reserved space.
func publicAddr(addr netip.Addr) bool {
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
