package bot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/search"
)

func TestDebouncerWaitsOnlyForASearchWithADelay(t *testing.T) {
	for _, tt := range []struct {
		name         string
		delay        time.Duration
		continuation bool
		want         time.Duration
	}{
		{"no delay configured", 0, false, 0},
		{"delay configured", 150 * time.Millisecond, false, 150 * time.Millisecond},
		{"continuation with a delay", 150 * time.Millisecond, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				_, release, ok := newDebouncer(tt.delay).gate(context.Background(), 7, 1, tt.continuation)
				defer release()
				if waited := time.Since(start); !ok || waited != tt.want {
					t.Fatalf("gate = %v after %v, want true after %v", ok, waited, tt.want)
				}
			})
		})
	}
}

// Which request cancels which, by kind and by the order Telegram sent them in.
// Update workers run in parallel, so arrival order proves nothing.
func TestDebouncerSupersedesByKindAndOrder(t *testing.T) {
	const search, scroll = false, true
	for _, tt := range []struct {
		name                   string
		firstKind              bool
		firstOrder             int64
		secondKind             bool
		secondOrder            int64
		firstLives, secondRuns bool
	}{
		{"newer search ends older search", search, 1, search, 2, false, true},
		{"late older search yields to newer search", search, 2, search, 1, true, false},
		{"newer search ends older scroll", scroll, 1, search, 2, false, true},
		{"late older search leaves newer scroll alone", scroll, 2, search, 1, true, true},
		{"scroll leaves the search it arrived after alone", search, 1, scroll, 2, true, true},
		{"late older scroll yields to newer search", search, 2, scroll, 1, true, false},
		{"newer scroll ends older scroll", scroll, 1, scroll, 2, false, true},
		{"late older scroll yields to newer scroll", scroll, 2, scroll, 1, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newDebouncer(0)
			first, releaseFirst, ok := d.gate(context.Background(), 7, tt.firstOrder, tt.firstKind)
			if !ok {
				t.Fatal("first request was not admitted")
			}
			_, releaseSecond, ok := d.gate(context.Background(), 7, tt.secondOrder, tt.secondKind)
			if ok != tt.secondRuns || (first.Err() == nil) != tt.firstLives {
				t.Fatalf("second runs = %v, first lives = %v; want %v, %v", ok, first.Err() == nil, tt.secondRuns, tt.firstLives)
			}
			other, releaseOther, ok := d.gate(context.Background(), 8, 0, search)
			if !ok || other.Err() != nil {
				t.Fatal("another user's request was affected")
			}
			releaseOther()
			releaseSecond()
			releaseFirst()
			if len(d.calls) != 0 {
				t.Fatalf("finished requests left %d map entries", len(d.calls))
			}
		})
	}
}

// Rapid typing leaves exactly one search running, whatever order the workers
// reach the gate in.
func TestDebouncerOnlyTheNewestSearchSurvives(t *testing.T) {
	for _, delay := range []time.Duration{0, 20 * time.Millisecond} {
		d := newDebouncer(delay)
		const n = 32
		contexts := make([]context.Context, n)
		releases := make([]func(), n)
		var admitted atomic.Int32
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				var ok bool
				contexts[i], releases[i], ok = d.gate(context.Background(), 7, int64(i+1), false)
				if ok {
					admitted.Add(1)
				}
			})
		}
		wg.Wait()
		for i, ctx := range contexts {
			if alive := ctx.Err() == nil; alive != (i == n-1) {
				t.Errorf("delay %v: request %d alive = %v", delay, i+1, alive)
			}
		}
		if got := admitted.Load(); delay > 0 && got != 1 {
			t.Errorf("delay %v let %d searches through, want 1", delay, got)
		}
		for _, release := range releases {
			release()
		}
		if len(d.calls) != 0 {
			t.Fatalf("calls map kept %d entries", len(d.calls))
		}
	}
}

func TestDebouncerCancelledParent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, release, ok := newDebouncer(time.Hour).gate(ctx, 1, 1, false)
	defer release()
	if ok || time.Since(start) > time.Second {
		t.Fatalf("gate on a cancelled parent = %v after %v", ok, time.Since(start))
	}
}

func TestConcurrentInlineQueriesAreIndependent(t *testing.T) {
	h, calls := newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{}, nil
	})})
	const users = 8
	var wg sync.WaitGroup
	for u := range users {
		wg.Go(func() {
			h.onInline(context.Background(), int64(u), &tg.InlineQuery{
				ID: fmt.Sprint(u), Query: "cats", From: tg.User{ID: int64(u + 1), LanguageCode: "en"},
			})
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for range users {
		seen[receiveTelegramCall(t, calls, "answerInlineQuery")["inline_query_id"]] = true
	}
	if len(seen) != users {
		t.Fatalf("answered %d distinct queries, want %d", len(seen), users)
	}
}

// With every worker busy the newest keystroke has no worker to cancel the older
// search from. The poll loop does it, or the user waits for a search they have
// already typed past.
func TestRunFreesAWorkerHeldByASupersededSearch(t *testing.T) {
	started := make(chan struct{})
	answered := make(chan string, 4)
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		update := func(id int, query string) string {
			return fmt.Sprintf(`{"ok":true,"result":[{"update_id":%d,"inline_query":{"id":"q%d","from":{"id":7,"language_code":"en"},"query":%q,"offset":""}}]}`, id, id, query)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/answerInlineQuery"):
			answered <- telegramRequestFields(t, r)["inline_query_id"]
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case !strings.HasSuffix(r.URL.Path, "/getUpdates"):
			_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
		case polls.Add(1) == 1:
			_, _ = fmt.Fprint(w, update(1, "slow"))
		case polls.Load() == 2:
			<-started
			_, _ = fmt.Fprint(w, update(2, "slow and"))
		default:
			select {
			case <-r.Context().Done():
			case <-time.After(50 * time.Millisecond):
			}
			_, _ = fmt.Fprint(w, `{"ok":true,"result":[]}`)
		}
	}))
	defer server.Close()

	h := NewHandlers(Options{
		Telegram: newTestClient(t, server.URL), Logger: discardLogger(), Workers: 1,
		MaxResults: 24, RequestTimeout: time.Minute,
		Backend: backendFunc(func(ctx context.Context, req search.PageRequest) (search.Page, error) {
			if req.Query == "slow" {
				close(started)
				<-ctx.Done()
				return search.Page{}, ctx.Err()
			}
			return search.Page{}, nil
		}),
	})
	ctx, cancel := context.WithCancel(context.Background())
	finished := runInBackground(t, h, ctx)
	select {
	case id := <-answered:
		if id != "q2" {
			t.Errorf("answered %q, want the newest query", id)
		}
	case <-time.After(5 * time.Second):
		t.Error("the only worker stayed with the superseded search")
	}
	cancel()
	<-finished
}
