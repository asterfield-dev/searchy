package stream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
)

// check verifies what must hold at any moment the lock is free.
func (e *Engine) check() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	ahead, total, refs := 0, 0, 0
	for id, s := range e.byID {
		if s.evicted || s.id != id {
			return fmt.Errorf("evicted session indexed")
		}
		if s.ahead {
			ahead++
			if s.refs != 0 || len(s.leases) != 0 || len(s.pages) != 0 {
				return fmt.Errorf("guess in use: refs=%d leases=%d", s.refs, len(s.leases))
			}
			if s.job != nil && !s.job.ahead {
				return fmt.Errorf("guess on a user job")
			}
		} else if s.job != nil && s.job.ahead {
			return fmt.Errorf("user search on an ahead job")
		}
		refs += s.refs
		total += s.count + len(s.pool)
		if s.job == nil {
			for _, st := range s.states {
				if st.pending {
					return fmt.Errorf("pending without job")
				}
			}
			if len(s.leases) != 0 {
				return fmt.Errorf("lease without job")
			}
		}
	}
	for _, s := range e.byKey {
		if s.evicted {
			return fmt.Errorf("evicted session reusable")
		}
		if s.job != nil && s.job.ctx.Err() != nil && len(s.pages) == 0 && !errors.Is(s.job.ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("canceled pageless session reusable")
		}
	}
	g := 0
	for i := range e.sources {
		if e.sources[i].active < 0 || e.sources[i].guessing < 0 || e.sources[i].guessing > maxGuesses || e.sources[i].active > 2 {
			return fmt.Errorf("source counters %d/%d", e.sources[i].active, e.sources[i].guessing)
		}
		g += e.sources[i].guessing
	}
	switch {
	case ahead != e.ahead.sessions:
		return fmt.Errorf("ahead.sessions=%d actual=%d", e.ahead.sessions, ahead)
	case total != e.used || e.used > e.options.CacheSize:
		return fmt.Errorf("used=%d actual=%d cap=%d", e.used, total, e.options.CacheSize)
	case g != e.ahead.calls || g > maxAheadCalls:
		return fmt.Errorf("ahead.calls=%d actual=%d", e.ahead.calls, g)
	case e.jobs < 0 || e.active < 0 || e.active > e.options.MaxConcurrent || e.fallbacks < 0 || e.subscribers < 0 || e.ahead.jobs < 0 || e.ahead.jobs > maxAheadJobs || e.ahead.suggesting < 0 || e.ahead.suggesting > maxSuggestCalls || e.ahead.sessions > maxAheadSessions || e.ahead.tokens < 0:
		return fmt.Errorf("jobs=%d active=%d fb=%d subs=%d ahead=%+v", e.jobs, e.active, e.fallbacks, e.subscribers, e.ahead)
	case e.photoChecks < 0 || e.photoChecks > maxPhotoChecks || e.ahead.photoChecks < 0 || e.ahead.photoChecks > maxAheadPhotoChecks:
		return fmt.Errorf("photo checks: %d and %d", e.photoChecks, e.ahead.photoChecks)
	case e.lru.Len() != len(e.byID) || e.leaseLRU.Len() != len(e.leases):
		return fmt.Errorf("lists drifted")
	}
	return nil
}

// stressTime is per run; raise it when changing how sessions and jobs end.
const stressTime = time.Second

func TestStressInvariants(t *testing.T) {
	for seed := range 4 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { t.Parallel(); stress(t, int64(seed)) })
	}
}

func stress(t *testing.T, seed int64) {
	flaky := func(base int, cat search.Category) func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		return func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
			x := rand.Intn(100)
			d := time.Duration(rand.Intn(4000)) * time.Microsecond
			if x < 10 { // ignores its context
				time.Sleep(d * 5)
			} else {
				select {
				case <-ctx.Done():
					return search.SourcePage{}, ctx.Err()
				case <-time.After(d):
				}
			}
			if x > 92 {
				return search.SourcePage{}, errors.New("boom")
			}
			if x == 88 {
				return search.SourcePage{}, search.ErrSourcePaused
			}
			if x > 88 {
				return search.SourcePage{}, nil
			}
			off := 0
			fmt.Sscan(r.Cursor, &off)
			res := previews(base+off, 10+rand.Intn(25))
			for i := range res {
				res[i].Category = cat
			}
			p := search.SourcePage{Results: res}
			if off < 150 {
				p.NextCursor = fmt.Sprint(off + len(res))
			}
			return p, nil
		}
	}
	e := New(Options{Logger: slog.New(slog.DiscardHandler), FirstPageWait: 3 * time.Millisecond, NativeTimeout: 120 * time.Millisecond, Timeout: 200 * time.Millisecond, CacheTTL: 900 * time.Millisecond, CacheSize: []int{1500, 20000}[seed%2], MaxResults: 240, MaxConcurrent: 24,
		Sources: []search.Source{tol("a", search.CatImage, flaky(0, search.CatImage)), tol("b", search.CatVideo, flaky(1000, search.CatVideo)), fakeSource{name: "c", cat: search.CatImage, fn: flaky(100, search.CatImage)}},
		Fallback: fakeBackend(func(ctx context.Context, r search.PageRequest) (search.Page, error) {
			time.Sleep(time.Millisecond)
			return search.Page{Results: media(5000, 10)}, nil
		}),
		Photos: fakePhotos(func(ctx context.Context, _ string) (int, int, bool) {
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(rand.Intn(2000)) * time.Microsecond):
			}
			return 3000, 2000, rand.Intn(4) > 0
		}),
		Suggester: fakeSuggester(func(ctx context.Context, q, _ string) ([]string, error) {
			time.Sleep(time.Duration(rand.Intn(500)) * time.Microsecond)
			if rand.Intn(20) == 0 {
				return nil, errors.New("no")
			}
			return []string{q + "a", q + "b"}, nil
		})})
	stop := time.Now().Add(stressTime)
	var wg sync.WaitGroup
	var ops, warm, expired, busy, unavailable, hung, first, firstExpired atomic.Int64
	for u := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed*100 + int64(u)))
			next := ""
			for time.Now().Before(stop) {
				ops.Add(1)
				q := fmt.Sprintf("que%d", rng.Intn(3000))
				if next != "" && rng.Intn(5) > 0 {
					q, next = next, ""
				}
				r := search.PageRequest{Query: q, UserID: int64(u * (1 - rng.Intn(8)/7)), Scope: "inline", Limit: 24}
				if rng.Intn(12) == 0 {
					r.WaitAll = true
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				if rng.Intn(6) == 0 {
					ctx, cancel = context.WithTimeout(context.Background(), time.Duration(rng.Intn(3000))*time.Microsecond)
				}
				if rng.Intn(10) == 0 {
					_, _ = e.SearchPage(ctx, search.PageRequest{UserID: r.UserID, Scope: "inline"})
				}
				e.mu.Lock() // no clock here: pauses would stop guessing
				e.ahead.pausedUntil = time.Time{}
				e.ahead.tokens = aheadBurst
				e.mu.Unlock()
				began := time.Now()
				p, err := e.SearchPage(ctx, r)
				if d := time.Since(began); d > 700*time.Millisecond {
					t.Errorf("first page took %v: %v", d, err)
				}
				if errors.Is(err, ErrUnavailable) {
					first.Add(1)
				}
				if errors.Is(err, search.ErrExpiredCursor) {
					firstExpired.Add(1)
				}
				if err == nil && !r.WaitAll {
					e.SearchAhead(r)
					next = r.Query + string("ab"[rng.Intn(2)])
					time.Sleep(time.Duration(rng.Intn(4000)) * time.Microsecond)
				}
				if p.Ahead {
					warm.Add(1)
				}
				seen := map[string]bool{}
				for depth := 0; err == nil; depth++ {
					for _, x := range p.Results {
						k := string(x.Category) + x.ID
						if seen[k] {
							t.Errorf("result repeated across pages: %s", k)
						}
						seen[k] = true
					}
					if p.NextOffset == "" || rng.Intn(2) == 0 {
						break
					}
					r.Offset = p.NextOffset
					p, err = e.SearchPage(ctx, r)
					if err == nil && rng.Intn(3) == 0 {
						again, err2 := e.SearchPage(ctx, r)
						if err2 == nil && !reflect.DeepEqual(again, p) {
							t.Errorf("frozen page changed")
						}
					}
				}
				switch {
				case errors.Is(err, search.ErrExpiredCursor):
					expired.Add(1)
				case errors.Is(err, search.ErrBusy):
					busy.Add(1)
				case errors.Is(err, ErrUnavailable):
					unavailable.Add(1)
				case errors.Is(err, context.DeadlineExceeded) && time.Until(stop) > 0:
					if d, _ := ctx.Deadline(); time.Since(d) >= 0 {
						hung.Add(1)
					}
				}
				cancel()
				if err := e.check(); err != nil {
					t.Errorf("invariant: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.forgetGuessesLocked()
		return e.jobs == 0 && e.active == 0 && e.fallbacks == 0 && e.ahead.jobs == 0 && e.ahead.calls == 0 && e.ahead.suggesting == 0 && e.subscribers == 0 && len(e.ahead.owners) == 0 && len(e.owners) == 0 && len(e.leases) == 0
	})
	eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.used == 0 && e.ahead.sessions == 0 && len(e.byID) == 0 && len(e.byKey) == 0
	})
	e.Close()
	t.Logf("ops=%d warm=%d expired=%d busy=%d unavailable=%d deadline=%d first-page: unavailable=%d expired=%d", ops.Load(), warm.Load(), expired.Load(), busy.Load(), unavailable.Load(), hung.Load(), first.Load(), firstExpired.Load())
}

// Close in the middle of everything.
func TestStressClose(t *testing.T) {
	for i := range 100 {
		src := tol("a", search.CatImage, func(ctx context.Context, _ search.SourceRequest) (search.SourcePage, error) {
			time.Sleep(time.Duration(rand.Intn(300)) * time.Microsecond)
			return search.SourcePage{Results: media(0, 30), NextCursor: fmt.Sprint(rand.Int())}, nil
		})
		e := New(Options{Logger: slog.New(slog.DiscardHandler), Sources: []search.Source{src}, FirstPageWait: time.Millisecond, Suggester: fakeSuggester(func(_ context.Context, q, _ string) ([]string, error) { return []string{q + "a", q + "b"}, nil })})
		var wg sync.WaitGroup
		for u := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := range 4 {
					r := typed(fmt.Sprintf("que%d", k))
					r.UserID = int64(u)
					e.SearchAhead(r)
					r.Query += "a"
					_, _ = e.SearchPage(context.Background(), r)
				}
			}()
		}
		time.Sleep(time.Duration(i%10) * 100 * time.Microsecond)
		e.Close()
		wg.Wait()
		eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.jobs == 0 && e.active == 0 && e.ahead.jobs == 0 && e.ahead.calls == 0 && e.ahead.sessions == 0 && e.ahead.suggesting == 0 && e.used == 0 && e.subscribers == 0 && len(e.leases) == 0
		})
		if err := e.check(); err != nil {
			t.Fatal(err)
		}
	}
}

func tol(name string, cat search.Category, fn func(context.Context, search.SourceRequest) (search.SourcePage, error)) search.Source {
	s := tolerantSource(fn)
	s.name, s.cat = name, cat
	return s
}
