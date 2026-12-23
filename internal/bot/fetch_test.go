package bot

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/httpx"
)

// loopbackMedia is the production fetcher with a policy for test servers: any
// URL, but only addresses of this machine.
func loopbackMedia() *mediaFetcher {
	return &mediaFetcher{client: httpx.NewGuarded(func(string) bool { return true }, netip.Addr.IsLoopback)}
}

// The bot itself has to be built with the guarded client.
func TestHandlersFetchOnlyPublicMedia(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	media := NewHandlers(Options{Logger: discardLogger()}).media
	for _, target := range []string{server.URL + "/cover.jpg", "http://example.com/cover.jpg", "", "://bad url"} {
		if _, ok := media.fetch(context.Background(), target, maxCoverBytes); ok {
			t.Errorf("fetched %q", target)
		}
	}
	if hits.Load() != 0 {
		t.Error("a loopback server was reached")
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
