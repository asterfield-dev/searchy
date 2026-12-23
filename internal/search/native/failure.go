package native

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"searchy/internal/search"
)

// failure is a source error with a fixed text and a fixed reason, so neither
// can carry a request URL or a provider message into a log.
type failure struct{ text, reason string }

func (f *failure) Error() string  { return f.text }
func (f *failure) Reason() string { return f.reason }

var (
	errUpstream     = &failure{"search upstream unavailable", "transport"}
	errRedirect     = &failure{"search upstream redirected elsewhere", "redirect"}
	errResponse     = &failure{"invalid search response", "bad_response"}
	errTooLarge     = &failure{"search response too large", "too_large"}
	errQueryTooLong = &failure{"search query exceeds provider limit", "query_too_long"}
	errThrottled    = &failure{"search upstream is too busy", "throttled"}
)

// statusError is a non-200 upstream answer. It carries only the status code
// and how long the provider asked callers to stay away.
type statusError struct {
	code       int
	retryAfter time.Duration
}

func (e statusError) Error() string { return fmt.Sprintf("search upstream HTTP %d", e.code) }

func (e statusError) Reason() string {
	if e.code < 100 || e.code > 599 {
		return "http_other"
	}
	return "http_" + strconv.Itoa(e.code)
}

func retryAfter(header http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.Atoi(raw); err == nil {
		// The bound only prevents overflow; pause applies the real limits.
		return time.Duration(min(max(seconds, 0), 86400)) * time.Second
	}
	if at, err := http.ParseTime(raw); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

// shortestPause keeps a provider's "Retry-After: 0" from meaning no pause.
const shortestPause = 5 * time.Second

// pause switches one source off for a while after its provider refuses work.
// Asking again at once only adds a failed call to every search.
type pause struct {
	usual   time.Duration // when the provider names no time
	longest time.Duration // the most a provider's Retry-After can ask for

	mu    sync.Mutex
	until time.Time
}

func (p *pause) active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.until)
}

// after turns a refusal into ErrSourcePaused and starts the pause. Any other
// error passes through. HTTP 429 and a 503 with Retry-After are refusals
// everywhere; refusals lists the codes one provider uses for the same purpose.
func (p *pause) after(err error, refusals ...int) error {
	wait := p.usual
	var status statusError
	if errors.As(err, &status) {
		if status.code != http.StatusTooManyRequests &&
			(status.code != http.StatusServiceUnavailable || status.retryAfter == 0) &&
			!slices.Contains(refusals, status.code) {
			return err
		}
		if status.retryAfter > 0 {
			wait = min(max(status.retryAfter, shortestPause), p.longest)
		}
	} else if !errors.Is(err, errThrottled) {
		return err
	}
	p.mu.Lock()
	// A slower answer to an earlier request must not shorten a longer pause.
	if until := time.Now().Add(wait); until.After(p.until) {
		p.until = until
	}
	p.mu.Unlock()
	return search.ErrSourcePaused
}
