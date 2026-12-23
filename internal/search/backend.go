package search

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

// PageRequest is transient request input. Backends must not retain Query in
// cached sessions or logs; use a process-local digest to identify a search.
// An empty Query revokes this user/scope's interest in background search work
// without starting retrieval. Backends with no background leases do nothing.
type PageRequest struct {
	Query      string
	Categories []Category
	Language   string
	Offset     string
	UserID     int64
	Scope      string
	Limit      int
	WaitAll    bool // the DM/group grid needs one complete bounded result pool
}

type Page struct {
	Results    []MediaResult
	NextOffset string
	Degraded   bool
	Ahead      bool // the search had been started before this request arrived
}

var (
	ErrExpiredCursor = errors.New("search page expired")
	ErrInvalidCursor = errors.New("invalid search cursor")
	ErrBusy          = errors.New("search capacity reached")
	ErrUnavailable   = errors.New("search sources unavailable")
	// ErrSourcePaused means a source is switched off for a while, for example
	// after a provider challenge. It ends that source for the search without
	// marking the page degraded, because retrying it would only fail again.
	ErrSourcePaused = errors.New("search source paused")
)

type Backend interface {
	SearchPage(context.Context, PageRequest) (Page, error)
}

// AheadBackend can prepare the search a user is likely to finish typing. The
// call returns at once. The request is transient like any other: nothing about
// it is stored or logged beyond the bounded result session it may warm up.
type AheadBackend interface {
	SearchAhead(PageRequest)
}

// Suggester completes a partly typed query, best guess first.
type Suggester interface {
	Suggest(ctx context.Context, query, language string) ([]string, error)
}

// PhotoChecker reports whether Telegram could send the JPEG at a URL found on
// the web, and its real size. It downloads only as much as that takes.
type PhotoChecker interface {
	CheckPhoto(ctx context.Context, url string) (width, height int, ok bool)
}

// AheadSource marks a source that tolerates guesses. Sources that rate-limit
// after a handful of requests stay out of speculative work.
type AheadSource interface {
	SearchesAhead() bool
}

// FailureReason names why a source failed in a form that is safe to log.
// Provider errors can echo request URLs, so their text never leaves here: an
// error either implements Reason() with a fixed vocabulary or is "unknown".
func FailureReason(err error) string {
	var reasoned interface{ Reason() string }
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrSourcePaused):
		return "paused"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrBusy):
		return "busy"
	case errors.Is(err, ErrInvalidCursor):
		return "cursor"
	case errors.As(err, &reasoned):
		return reasoned.Reason()
	default:
		return "unknown"
	}
}

// Source cursors contain provider continuation state, never a URL with an
// echoed query. The caller supplies the query again on every Telegram request.
type SourceRequest struct {
	Query    string
	Language string
	Cursor   string
}

type SourcePage struct {
	Results    []MediaResult
	NextCursor string
	Degraded   bool
}

type Source interface {
	Name() string
	Category() Category
	SearchSource(context.Context, SourceRequest) (SourcePage, error)
}

// legacyMaxPages bounds SearXNG paging so scrolling cannot drive it forever.
const legacyMaxPages = 10

// LegacyBackend keeps the existing aggregator available as an explicit backend
// and as a bounded fallback, without changing its ranking or engine pools.
type LegacyBackend struct {
	Aggregator *Aggregator
	Shared     bool // standalone switchback coalesces requests; fallback stays bounded
}

func (b LegacyBackend) SearchPage(ctx context.Context, r PageRequest) (Page, error) {
	page := 0
	if r.Offset != "" {
		n, err := strconv.Atoi(r.Offset)
		if err != nil || n < 0 || n >= legacyMaxPages {
			return Page{}, ErrInvalidCursor
		}
		page = n
	}
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	if strings.TrimSpace(r.Query) == "" {
		return Page{}, nil
	}
	if b.Aggregator == nil {
		return Page{}, nil
	}
	// Fallback must inherit the remaining overall deadline. Aggregator.Search
	// intentionally detaches shared work from its caller, which is unsuitable
	// for a fallback started late in a native search's budget.
	lookup := b.Aggregator.SearchBounded
	if b.Shared {
		lookup = b.Aggregator.SearchShared
	}
	results, more, degraded := lookup(ctx, r.Query, r.Categories, page, r.Language)
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	if degraded && len(results) == 0 {
		return Page{Degraded: true}, ErrUnavailable
	}
	// The legacy aggregator owns its page size. Keep its complete page to
	// avoid dropping the tail between independent upstream pages.
	next := ""
	if more && len(results) > 0 && page+1 < legacyMaxPages {
		next = strconv.Itoa(page + 1)
	}
	return Page{Results: results, NextOffset: next, Degraded: degraded}, nil
}
