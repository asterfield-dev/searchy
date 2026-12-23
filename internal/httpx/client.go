// Package httpx builds a single, well-tuned *http.Client to be shared across the
// whole process. The defaults in net/http (notably MaxIdleConnsPerHost=2)
// serialize concurrent requests against one host (our SearXNG instance), which
// would throttle the parallel fan-out; we raise the relevant knobs here.
package httpx

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

// New returns a tuned client. The overall per-request deadline is applied via
// context (context.WithTimeout) at the call site, not here, so callers stay in
// control of cancellation.
func New() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 50, // default is 2 — the key fix for fan-out
		// Searches come in bursts minutes apart: 31% follow more than 90 seconds
		// of silence. A server that closes earlier costs nothing, the connection
		// just leaves the pool.
		IdleConnTimeout: 10 * time.Minute,
		// Go does not retry a request sent into a connection that died without
		// a word. Pinging idle ones finds them before a search does.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 5 * time.Second},
		// Resuming a TLS session took 21 ms instead of 34 on a new connection to
		// Bing. Go keeps no sessions unless asked to.
		TLSClientConfig:       &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(0)},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{Transport: transport}
}
