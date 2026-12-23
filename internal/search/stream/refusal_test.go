package stream_test

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
	"searchy/internal/search/native"
	"searchy/internal/search/stream"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func bingPage(category string, first, count int) string {
	var b strings.Builder
	if category == "videos" {
		fmt.Fprintf(&b, `<div class="dg_b" beg="%d" end="%d">`, first-1, first+count-2)
	} else {
		fmt.Fprintf(&b, `<div data-nextUrl="/images/async?q=x&amp;first=%d&amp;count=35">`, first+count)
	}
	for i := first; i < first+count; i++ {
		record, _ := json.Marshal(map[string]any{
			"murl": fmt.Sprintf("https://%s.example.com/%d.jpg", category, i), "purl": fmt.Sprintf("https://pages%d.example.com/%s/%d", i, category, i),
			"turl": fmt.Sprintf("https://ts1.mm.bing.net/th?id=OIP.%s%d&pid=15.1", category, i), "t": "Red panda", "vt": "Red panda", "w": 1600, "h": 1200,
		})
		name := "m"
		if category == "videos" {
			name = "vrhm"
		}
		fmt.Fprintf(&b, `<a class="iusc" %s="%s"></a>`, name, html.EscapeString(string(record)))
	}
	return b.String()
}

// upstream plays Bing and an address that DuckDuckGo refuses, which is its
// usual state in production.
func upstream(bing func(endpoint string, first int) *http.Response) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "www.bing.com" {
			return reply(http.StatusForbidden, ""), nil
		}
		first, _ := strconv.Atoi(r.URL.Query().Get("first"))
		return bing(strings.Split(r.URL.Path, "/")[1], first), nil
	})}
}

func realEngine(t *testing.T, client *http.Client) *stream.Engine {
	t.Helper()
	e := stream.New(stream.Options{
		Sources: native.NewSources(native.Options{HTTP: client, SafeSearch: 1, MaxConcurrent: 8}), Rank: native.Rank,
		FirstPageWait: 50 * time.Millisecond, NativeTimeout: time.Second, Timeout: 2 * time.Second, MaxResults: 500,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(e.Close)
	return e
}

func count(results []search.MediaResult, category search.Category) (n int) {
	for _, r := range results {
		if r.Category == category {
			n++
		}
	}
	return n
}

// Bing answers one image request with 429. The page has no pictures at all, and
// docs/search.md calls a page without a requested category degraded.
func TestRefusedImagesMakeAPageWithoutPicturesDegraded(t *testing.T) {
	e := realEngine(t, upstream(func(endpoint string, first int) *http.Response {
		if endpoint == "images" {
			return reply(http.StatusTooManyRequests, "")
		}
		return reply(200, bingPage(endpoint, first, 35))
	}))
	p, err := e.SearchPage(context.Background(), search.PageRequest{Query: "red panda", UserID: 1, Scope: "inline", Limit: 24})
	if err != nil {
		t.Fatal(err)
	}
	images, videos := count(p.Results, search.CatImage), count(p.Results, search.CatVideo)
	t.Logf("%d images, %d videos, degraded=%v", images, videos, p.Degraded)
	if images == 0 && !p.Degraded {
		t.Error("a page without a single picture is reported as complete, so Telegram and the engine keep it")
	}
}

// Bing answers the continuation with 429 once and works again right after.
func TestRefusedContinuationDoesNotEndTheSearch(t *testing.T) {
	var refused atomic.Int32
	e := realEngine(t, upstream(func(endpoint string, first int) *http.Response {
		if first > 1 && refused.Add(1) == 1 {
			return reply(http.StatusTooManyRequests, "")
		}
		return reply(200, bingPage(endpoint, first, 35))
	}))
	r := search.PageRequest{Query: "red panda", Categories: []search.Category{search.CatImage}, UserID: 1, Scope: "inline", Limit: 24}
	first, err := e.SearchPage(context.Background(), r)
	if err != nil || len(first.Results) != 24 || first.NextOffset == "" {
		t.Fatalf("first page: %d, %v", len(first.Results), err)
	}
	r.Offset = first.NextOffset
	second, err := e.SearchPage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second page: %d results, degraded=%v, more=%v", len(second.Results), second.Degraded, second.NextOffset != "")
	if len(second.Results) < 24 && !second.Degraded {
		t.Error("a page cut short by a refusal is reported as complete")
	}
	if second.NextOffset == "" {
		t.Error("the search ends at 35 results although Bing has hundreds more")
	}
}
