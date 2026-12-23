package bot

import (
	"context"
	"sync"
	"time"
)

// debouncer keeps one user's stream of inline queries down to the ones that
// still matter. A new search cancels the user's older one, and an optional delay
// lets a burst of keystrokes settle before any work starts. The delay is zero by
// default: Telegram's own clients already wait 400ms after the last keystroke.
type debouncer struct {
	mu    sync.Mutex
	calls map[int64]*userCalls
	delay time.Duration
}

// userCalls holds a user's requests in flight: the search for what is typed now,
// and the page a scroll asked for.
type userCalls struct {
	search *inflight
	scroll *inflight
}

// inflight is one admitted request. order is its Telegram update id: updates run
// on parallel workers, so they can get here in a different order than they were
// sent, and an older keystroke must not cancel a newer one.
type inflight struct {
	cancel context.CancelFunc
	order  int64
}

func newDebouncer(delay time.Duration) *debouncer {
	return &debouncer{calls: make(map[int64]*userCalls), delay: delay}
}

// admit cancels what a request arriving now makes obsolete and reports whether
// the request is still wanted itself.
//
// A new search ends everything older. A continuation ends only an older
// continuation: it asks for more of a list the user already sees, so the worst
// it could do is take the results of a search the user is waiting for.
func (c *userCalls) admit(order int64, continuation bool) bool {
	if c.search != nil && c.search.order > order {
		return false
	}
	if continuation {
		if c.scroll != nil {
			if c.scroll.order > order {
				return false
			}
			c.scroll.cancel()
		}
		return true
	}
	if c.search != nil {
		c.search.cancel()
	}
	if c.scroll != nil && c.scroll.order <= order {
		c.scroll.cancel()
	}
	return true
}

// supersede cancels the user's obsolete requests as soon as a newer one is
// received, before it has a worker of its own. With every worker busy, that is
// what frees one.
func (d *debouncer) supersede(userID, order int64, continuation bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if calls := d.calls[userID]; calls != nil {
		calls.admit(order, continuation)
	}
}

// gate admits a request and returns its context, a release func and whether to
// go on. ok=false means a newer request has replaced this one. The caller must
// defer release in both cases: it frees the context and the user's map entry.
//
// A continuation never waits for the delay: nobody types while scrolling.
func (d *debouncer) gate(parent context.Context, userID, order int64, continuation bool) (ctx context.Context, release func(), ok bool) {
	ctx, cancel := context.WithCancel(parent)
	call := &inflight{cancel: cancel, order: order}

	d.mu.Lock()
	calls := d.calls[userID]
	if calls == nil {
		calls = &userCalls{}
		d.calls[userID] = calls
	}
	admitted := calls.admit(order, continuation)
	switch {
	case !admitted:
		cancel()
	case continuation:
		calls.scroll = call
	default:
		calls.search = call
	}
	d.mu.Unlock()

	release = func() {
		cancel()
		d.mu.Lock()
		defer d.mu.Unlock()
		if calls.search == call {
			calls.search = nil
		}
		if calls.scroll == call {
			calls.scroll = nil
		}
		if calls.search == nil && calls.scroll == nil && d.calls[userID] == calls {
			delete(d.calls, userID)
		}
	}
	if !continuation && d.delay > 0 && ctx.Err() == nil {
		settled := time.NewTimer(d.delay)
		defer settled.Stop()
		select {
		case <-settled.C:
		case <-ctx.Done():
		}
	}
	return ctx, release, ctx.Err() == nil
}
