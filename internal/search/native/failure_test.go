package native

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"searchy/internal/search"
)

const wikiBusyBody = `{"error":{"code":"cirrussearch-too-busy-error","info":"Search is currently too busy. Please try again later."},"servedby":"mw"}`

func answer(status int, body string, header ...string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "duckduckgo.com" && r.URL.Path == "/" {
			return fixtureResponse(`vqd="4-123-456"`), nil
		}
		response := fixtureResponse(body)
		response.StatusCode = status
		for i := 0; i+1 < len(header); i += 2 {
			response.Header.Set(header[i], header[i+1])
		}
		return response, nil
	}
}

func TestFailureReasonsUseFixedVocabulary(t *testing.T) {
	redirect := answer(http.StatusFound, "", "Location", "https://evil.example.com/?q=secret-query")
	for _, c := range []struct {
		name, want string
		source     string
		fn         func(*http.Request) (*http.Response, error)
	}{
		{"server error", "http_500", "Bing images", answer(500, "secret-query")},
		{"forbidden", "http_403", "Bing videos", answer(403, "secret-query")},
		{"unavailable without a time", "http_503", "Bing images", answer(503, "secret-query")},
		{"odd status", "http_other", "Bing images", answer(999, "secret-query")},
		{"challenge page", "bad_response", "Bing images", answer(200, "<html>secret-query</html>")},
		{"unknown API error", "bad_response", "Wikimedia", answer(200, `{"error":{"code":"internal_api_error_secret-query"}}`)},
		{"oversized", "too_large", "Bing images", answer(200, strings.Repeat("x", maxBody+1))},
		{"foreign redirect", "redirect", "Bing images", redirect},
		{"transport", "transport", "Wikimedia", func(*http.Request) (*http.Response, error) {
			return nil, errors.New("https://upstream/?q=secret-query")
		}},
		{"timeout", "timeout", "Bing images", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			if c.want == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			_, err := sourceFor(t, fixtureSources(t, 0, c.fn), c.source).SearchSource(ctx, search.SourceRequest{Query: "secret-query"})
			if got := search.FailureReason(err); got != c.want || strings.Contains(err.Error(), "secret") {
				t.Fatalf("reason=%q err=%v, want %q", got, err, c.want)
			}
		})
	}
	long := strings.Repeat("x", 500)
	_, err := sourceFor(t, fixtureSources(t, 0, answer(200, "")), "DuckDuckGo images").SearchSource(context.Background(), search.SourceRequest{Query: long})
	if got := search.FailureReason(err); got != "query_too_long" {
		t.Fatalf("reason=%q", got)
	}
}

func pauseOf(t *testing.T, source search.Source) *pause {
	t.Helper()
	switch s := source.(type) {
	case *bing:
		return &s.pause
	case *duckSource:
		return &s.pause
	case *wikimedia:
		return &s.pause
	}
	t.Fatalf("source %q has no pause", source.Name())
	return nil
}

func TestRefusalsPauseTheSourceForABoundedTime(t *testing.T) {
	for _, c := range []struct {
		name, source string
		status       int
		body         string
		retryAfter   string
		want         time.Duration
	}{
		{"Bing 429", "Bing images", 429, "", "", 30 * time.Second},
		{"Bing videos 429", "Bing videos", 429, "", "", 30 * time.Second},
		{"Bing asks for an hour", "Bing images", 429, "", "3600", 2 * time.Minute},
		{"Bing asks for no time", "Bing images", 429, "", "0", 30 * time.Second},
		{"Bing asks for a second", "Bing images", 429, "", "1", shortestPause},
		{"Bing 503 with a time", "Bing images", 503, "", "60", time.Minute},
		{"Wikimedia 429", "Wikimedia", 429, "", "", time.Minute},
		{"Wikimedia too busy", "Wikimedia", 200, wikiBusyBody, "", time.Minute},
		{"Wikimedia rate limit", "Wikimedia", 200, `{"error":{"code":"ratelimited"}}`, "", time.Minute},
		{"Wikimedia lagging", "Wikimedia", 200, `{"error":{"code":"maxlag"}}`, "", time.Minute},
		{"Wikimedia asks for a day", "Wikimedia", 503, "", "86400", 5 * time.Minute},
		{"DuckDuckGo images 403", "DuckDuckGo images", 403, "", "", 10 * time.Minute},
		{"DuckDuckGo images 202", "DuckDuckGo images", 202, "", "", 10 * time.Minute},
		{"DuckDuckGo videos 429", "DuckDuckGo videos", 429, "", "", 10 * time.Minute},
		{"DuckDuckGo asks for a day", "DuckDuckGo videos", 403, "", "86400", 30 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			reply := answer(c.status, c.body, "Retry-After", c.retryAfter)
			source := sourceFor(t, fixtureSources(t, 0, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/" {
					calls++
				}
				return reply(r)
			}), c.source)
			start := time.Now()
			for range 3 {
				if page, err := source.SearchSource(context.Background(), search.SourceRequest{Query: "panda"}); !errors.Is(err, search.ErrSourcePaused) || len(page.Results) != 0 {
					t.Fatalf("err=%v page=%+v", err, page)
				}
			}
			if calls != 1 {
				t.Fatalf("paused source called its provider %d times", calls)
			}
			p := pauseOf(t, source)
			if got := p.until.Sub(start); got < c.want || got > c.want+time.Second {
				t.Fatalf("paused for %v, want %v", got, c.want)
			}
			p.until = time.Now().Add(-time.Second)
			_, _ = source.SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
			if calls != 2 {
				t.Fatal("source never came back after its pause")
			}
		})
	}
}

func TestTokenPageRefusalPausesDuckDuckGo(t *testing.T) {
	calls := 0
	sources := fixtureSources(t, 0, func(*http.Request) (*http.Response, error) {
		calls++
		response := fixtureResponse("")
		response.StatusCode = http.StatusForbidden
		return response, nil
	})
	source := sourceFor(t, sources, "DuckDuckGo images")
	for range 2 {
		if _, err := source.SearchSource(context.Background(), search.SourceRequest{Query: "panda"}); !errors.Is(err, search.ErrSourcePaused) {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("token page asked %d times", calls)
	}
}

func TestOrdinaryFailuresDoNotPause(t *testing.T) {
	for _, c := range []struct {
		source string
		status int
		body   string
	}{
		{"Bing images", 500, ""}, {"Bing images", 503, ""}, {"Bing images", 200, "<html>changed</html>"},
		{"Wikimedia", 200, `{"error":{"code":"badvalue"}}`}, {"Wikimedia", 200, "not json"}, {"DuckDuckGo images", 500, ""},
	} {
		source := sourceFor(t, fixtureSources(t, 0, answer(c.status, c.body)), c.source)
		_, err := source.SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
		if err == nil || errors.Is(err, search.ErrSourcePaused) || pauseOf(t, source).active() {
			t.Fatalf("%s %d %q: err=%v", c.source, c.status, c.body, err)
		}
	}
}

func TestLateRefusalDoesNotShortenAPause(t *testing.T) {
	p := pause{usual: time.Minute, longest: time.Hour}
	_ = p.after(statusError{code: 429, retryAfter: 30 * time.Minute})
	_ = p.after(statusError{code: 429})
	if left := time.Until(p.until); left < 29*time.Minute {
		t.Fatalf("pause shortened to %v", left)
	}
}

func TestRetryAfterForms(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for raw, want := range map[string]time.Duration{
		"": 0, "soon": 0, "-5": 0, "0": 0, "90": 90 * time.Second, " 7 ": 7 * time.Second,
		"999999999999": 24 * time.Hour, "99999999999999999999": 0,
		"Fri, 02 Jan 2026 03:06:05 GMT": 2 * time.Minute, "Fri, 02 Jan 2026 03:00:00 GMT": 0,
	} {
		if got := retryAfter(http.Header{"Retry-After": {raw}}, now); got != want {
			t.Errorf("Retry-After %q = %v, want %v", raw, got, want)
		}
	}
}

// chunks hands out one piece per read and counts what was asked for.
type chunks struct {
	pieces []string
	reads  int
}

func (c *chunks) Read(p []byte) (int, error) {
	if c.reads == len(c.pieces) {
		return 0, io.EOF
	}
	n := copy(p, c.pieces[c.reads])
	c.reads++
	return n, nil
}

func (c *chunks) Close() error { return nil }

func TestTokenPageIsReadOnlyUpToTheToken(t *testing.T) {
	filler := strings.Repeat("<div>panda</div>", 400)
	for _, c := range []struct {
		name   string
		pieces []string
		reads  int // 0 means the page has no usable token
	}{
		{"whole", []string{filler, `x;vqd="4-123-456"&`, filler, filler}, 2},
		{"split inside the digits", []string{filler, filler + `vqd="4-12`, `3-456";`, filler}, 3},
		{"split inside the name", []string{filler + `v`, `qd='4-123-456'`, filler}, 2},
		{"split before the quote", []string{`vqd=`, `"4-123-456`, `"`, filler}, 3},
		{"invalid value first", []string{`vqd="----"`, filler, `vqd="4-123-456"`, filler}, 3},
		{"no token", []string{filler, `vqd="----"`, filler}, 0},
		{"no closing quote", []string{`vqd="4-123-456`}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := &chunks{pieces: c.pieces}
			source := sourceFor(t, fixtureSources(t, 0, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/" {
					if got := r.URL.Query().Get("vqd"); got != "4-123-456" {
						t.Errorf("token=%q", got)
					}
					return fixtureResponse(`{"results":[]}`), nil
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: body, ContentLength: -1}, nil
			}), "DuckDuckGo images")
			_, err := source.SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
			if c.reads == 0 {
				if search.FailureReason(err) != "bad_response" {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil || body.reads != c.reads {
				t.Fatalf("err=%v reads=%d, want %d", err, body.reads, c.reads)
			}
		})
	}
	source := sourceFor(t, fixtureSources(t, 0, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), ContentLength: -1, Body: io.NopCloser(io.LimitReader(endless{}, maxBody*2))}, nil
	}), "DuckDuckGo images")
	if _, err := source.SearchSource(context.Background(), search.SourceRequest{Query: "panda"}); search.FailureReason(err) != "too_large" {
		t.Fatalf("size cap: %v", err)
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}
