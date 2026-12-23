// Package native provides bounded direct image and video search sources.
package native

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"searchy/internal/search"
)

type Options struct {
	HTTP          *http.Client
	SafeSearch    int
	MaxConcurrent int // simultaneous upstream requests; 0 means 8
}

// NewSources shares transport limits and DDG token acquisition across categories.
// Commons has no adult-content filter and is excluded from filtered searches.
func NewSources(o Options) []search.Source {
	h := newFetcher(o.HTTP, o.MaxConcurrent)
	safe := o.SafeSearch
	if safe < 0 || safe > 2 {
		safe = 2
	}
	ddg := &duckDuckGo{http: h, safe: safe, entries: make(map[[32]byte]*tokenEntry)}
	_, _ = rand.Read(ddg.salt[:])
	sources := []search.Source{
		newBing(h, safe, search.CatImage),
		newDuckSource(ddg, search.CatImage),
		newBing(h, safe, search.CatVideo),
		newDuckSource(ddg, search.CatVideo),
	}
	if safe == 0 {
		sources = append(sources, newWikimedia(h))
	}
	return sources
}

const (
	userAgent      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"
	maxBody        = 4 << 20
	maxOffset      = 10000
	pageSize       = 50
	requestTimeout = 8 * time.Second
)

type fetcher struct {
	client http.Client
	active chan struct{}
}

func newFetcher(client *http.Client, limit int) *fetcher {
	if limit <= 0 {
		limit = 8
	}
	var c http.Client
	if client != nil {
		c = *client
	}
	// Do not inherit a cookie jar that could retain query-bearing redirects.
	c.Jar = nil
	previous := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || len(via) == 0 || !allowedUpstream(req.URL) || req.URL.Hostname() != via[0].URL.Hostname() {
			return errRedirect
		}
		if previous != nil {
			if err := previous(req, via); err != nil {
				return errRedirect
			}
		}
		return nil
	}
	return &fetcher{client: c, active: make(chan struct{}, limit)}
}

func allowedUpstream(u *url.URL) bool {
	if u == nil || !validHTTPS(u.String()) {
		return false
	}
	switch u.Hostname() {
	case "www.bing.com", "duckduckgo.com", "commons.wikimedia.org":
		return true
	}
	return false
}

func (h *fetcher) get(ctx context.Context, raw, language, cookie string) ([]byte, error) {
	return h.read(ctx, raw, language, cookie, maxBody, nil)
}

// read returns at most limit bytes. When found is set it is called with
// everything received so far, and reading stops as soon as it reports true.
func (h *fetcher) read(ctx context.Context, raw, language, cookie string, limit int, found func([]byte) bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	select {
	case h.active <- struct{}{}:
		defer func() { <-h.active }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil || !allowedUpstream(req.URL) {
		return nil, errUpstream
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json,text/html;q=0.9,*/*;q=0.5")
	req.Header.Set("Accept-Language", language)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if req.URL.Hostname() == "duckduckgo.com" {
		req.Header.Set("Referer", "https://duckduckgo.com/")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, errRedirect) {
			return nil, errRedirect
		}
		return nil, errUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError{code: resp.StatusCode, retryAfter: retryAfter(resp.Header, time.Now())}
	}
	if resp.ContentLength > int64(limit) {
		return nil, errTooLarge
	}
	body := make([]byte, 0, 32<<10)
	for {
		body = slices.Grow(body, 8<<10)
		n, err := resp.Body.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if len(body) > limit {
			return nil, errTooLarge
		}
		if n > 0 && found != nil && found(body) {
			return body, nil
		}
		if err == io.EOF {
			return body, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errUpstream
		}
	}
}

func numericCursor(raw string, initial int) (int, error) {
	if raw == "" {
		return initial, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < initial || n > maxOffset || strconv.Itoa(n) != raw {
		return 0, search.ErrInvalidCursor
	}
	return n, nil
}

type locale struct {
	language string
	country  string
	market   string
	duck     string
}

var locales = map[string]locale{
	"en": {"en", "US", "en-US", "us-en"},
	"ru": {"ru", "RU", "ru-RU", "ru-ru"},
	"uk": {"uk", "UA", "uk-UA", "ua-uk"},
	"es": {"es", "ES", "es-ES", "es-es"},
	"fr": {"fr", "FR", "fr-FR", "fr-fr"},
	"de": {"de", "DE", "de-DE", "de-de"},
	"it": {"it", "IT", "it-IT", "it-it"},
	"pl": {"pl", "PL", "pl-PL", "pl-pl"},
	"cs": {"cs", "CZ", "cs-CZ", "cz-cs"},
	"tr": {"tr", "TR", "tr-TR", "tr-tr"},
	"sv": {"sv", "SE", "sv-SE", "se-sv"},
	"be": {"be", "BY", "be-BY", "wt-wt"},
	"ca": {"ca", "ES", "ca-ES", "es-ca"},
	"zh": {"zh", "CN", "zh-CN", "cn-zh"},
	"ja": {"ja", "JP", "ja-JP", "jp-jp"},
	"ar": {"ar", "SA", "ar-SA", "xa-ar"},
}

func resolveLocale(raw string) locale {
	raw = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
	if raw == "all" {
		return locale{duck: "wt-wt"}
	}
	parts := strings.Split(raw, "-")
	l, ok := locales[parts[0]]
	if !ok {
		return locales["en"]
	}
	// Preserve an operator's region override, including script-qualified Chinese.
	for _, part := range parts[1:] {
		if len(part) == 2 && part[0] >= 'a' && part[0] <= 'z' && part[1] >= 'a' && part[1] <= 'z' {
			l.country = strings.ToUpper(part)
			l.market = l.language + "-" + l.country
			l.duck = part + "-" + l.language
			if part == "gb" {
				l.duck = "uk-" + l.language // DuckDuckGo's own code for Britain
			}
			if l.language == "ja" {
				l.duck = "jp-jp"
			}
			if l.language == "zh" && (part == "tw" || part == "hk") {
				l.duck = part + "-tzh"
			}
			if l.language == "ar" {
				l.duck = "xa-ar"
			}
			if l.language == "be" {
				l.duck = "wt-wt"
			}
		}
	}
	return l
}

func (l locale) acceptLanguage() string {
	if l.market == "" {
		return "*"
	}
	return l.market + "," + l.language + ";q=0.9"
}
