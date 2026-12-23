package stream

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
)

func hang(ctx context.Context, _ search.SourceRequest) (search.SourcePage, error) {
	<-ctx.Done()
	return search.SourcePage{}, ctx.Err()
}

func (e *Engine) settled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.jobs == 0 && e.ahead.jobs == 0 && e.ahead.suggesting == 0
}

// 1
func TestGuessThatMetFullCacheIsNotServedAsWholeSearch(t *testing.T) {
	src := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		return search.SourcePage{Results: media(0, 30)}, nil
	})
	e := newEngine(t, Options{CacheSize: 93, MaxResults: 30, Suggester: suggests("blue whale"), Sources: []search.Source{src}})
	for i := range 3 { // idle searches hold 90 of 93 results
		_, _ = e.SearchPage(context.Background(), typed(fmt.Sprint("other ", i)))
	}
	eventually(t, e.settled)
	e.SearchAhead(typed("blue w"))
	eventually(t, e.settled)
	p, err := e.SearchPage(context.Background(), typed("blue whale"))
	if err != nil || len(p.Results) != 24 {
		t.Fatalf("%d of 24 results, degraded=%v, %v", len(p.Results), p.Degraded, err)
	}
}

// 2
func TestSourceThatFailedForGuessIsAskedForUser(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("guess finished=%v", finished), func(t *testing.T) {
			var calls atomic.Int32
			gate := make(chan struct{})
			images := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
				if calls.Add(1) == 1 {
					return search.SourcePage{}, errors.New("HTTP 500")
				}
				return search.SourcePage{Results: media(0, 35)}, nil
			})
			video := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
				<-gate
				out := media(100, 35)
				for i := range out {
					out[i].Category = search.CatVideo
				}
				return search.SourcePage{Results: out}, nil
			})
			video.cat = search.CatVideo
			e := newEngine(t, Options{FirstPageWait: 200 * time.Millisecond, Suggester: suggests("blue whale"), Sources: []search.Source{images, video, sourceFunc("slow", hang)}})
			typing, full := typed("blue w"), typed("blue whale")
			typing.Categories, full.Categories = nil, nil
			e.SearchAhead(typing)
			eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return calls.Load() == 1 && e.sources[0].guessing == 0 })
			if finished {
				close(gate)
				eventually(t, e.guessesReady(1))
			} else {
				time.AfterFunc(20*time.Millisecond, func() { close(gate) })
			}
			start := time.Now()
			p, err := e.SearchPage(context.Background(), full)
			n := 0
			for _, r := range p.Results {
				if r.Category == search.CatImage {
					n++
				}
			}
			if n == 0 || time.Since(start) > 150*time.Millisecond {
				t.Fatalf("%d images in %v, image source asked %d times, degraded=%v, %v", n, time.Since(start), calls.Load(), p.Degraded, err)
			}
		})
	}
}

// 3a
func TestJoiningHungGuessKeepsNativeTimeout(t *testing.T) {
	e := newEngine(t, Options{NativeTimeout: 500 * time.Millisecond, Timeout: 8 * time.Second, Suggester: suggests("blue whale"), Sources: []search.Source{tolerantSource(hang)}})
	e.SearchAhead(typed("blue w"))
	eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.ahead.calls == 1 })
	start := time.Now()
	_, err := e.SearchPage(context.Background(), typed("blue whale"))
	if took := time.Since(start); took > 700*time.Millisecond {
		t.Fatalf("waited %v with NativeTimeout 500ms: %v", took, err)
	}
}

// 3b
func TestHungGuessDoesNotHoldUpHealthySource(t *testing.T) {
	var calls atomic.Int32
	src := tolerantSource(func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
		if calls.Add(1) == 1 {
			return hang(ctx, r)
		}
		return fullPage(ctx, r)
	})
	e := newEngine(t, Options{NativeTimeout: 3500 * time.Millisecond, Timeout: 8 * time.Second, FirstPageWait: 800 * time.Millisecond, Suggester: suggests("blue whale"), Sources: []search.Source{src}})
	e.SearchAhead(typed("blue w"))
	eventually(t, func() bool { return calls.Load() == 1 })
	start := time.Now()
	p, err := e.SearchPage(context.Background(), typed("blue whale"))
	if took := time.Since(start); took > time.Second {
		t.Fatalf("%d results after %v, %v", len(p.Results), took, err)
	}
}

// 4
func TestPreparedSearchGetsFullLifetimeWhenRequested(t *testing.T) {
	for name, results := range map[string]int{"cursor": 100, "first page": 10} {
		t.Run(name, func(t *testing.T) {
			src := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
				return search.SourcePage{Results: media(0, results)}, nil
			})
			e := newEngine(t, Options{CacheTTL: 400 * time.Millisecond, FirstPageWait: 150 * time.Millisecond, MaxResults: 100, Suggester: suggests("blue whale"), Sources: []search.Source{src, sourceFunc("slow", hang)}})
			e.SearchAhead(typed("blue w"))
			eventually(t, e.guessesReady(1))
			time.Sleep(330 * time.Millisecond)
			r := typed("blue whale")
			p, err := e.SearchPage(context.Background(), r)
			if err != nil {
				t.Fatalf("first page: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
			r.Offset = p.NextOffset
			if _, err := e.SearchPage(context.Background(), r); errors.Is(err, search.ErrExpiredCursor) {
				t.Fatalf("second page 100ms later, CacheTTL 400ms: %v", err)
			}
		})
	}
}

// 5
func TestIncompleteAnswerToGuessIsStillDegraded(t *testing.T) {
	src := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		return search.SourcePage{Results: media(0, 5), Degraded: true}, nil
	})
	for _, guess := range []bool{false, true} {
		e := newEngine(t, Options{Suggester: suggests("blue whale"), Sources: []search.Source{src}})
		if guess {
			e.SearchAhead(typed("blue w"))
			eventually(t, e.guessesReady(1))
		}
		if p, err := e.SearchPage(context.Background(), typed("blue whale")); err != nil || !p.Degraded {
			t.Fatalf("guess=%v: degraded=%v, %v", guess, p.Degraded, err)
		}
	}
}

// 6
func TestRevokingSharedGuessKeepsItForOtherUser(t *testing.T) {
	gate := make(chan struct{})
	src := tolerantSource(func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
		select {
		case <-gate:
			return fullPage(ctx, r)
		case <-ctx.Done():
			return search.SourcePage{}, ctx.Err()
		}
	})
	e := newEngine(t, Options{Suggester: suggests("blue whale"), Sources: []search.Source{src}})
	for user := range int64(2) {
		r := typed("blue w")
		r.UserID = user
		e.SearchAhead(r)
		eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.ahead.suggesting == 0 && e.ahead.calls == 1
		})
	}
	_, _ = e.SearchPage(context.Background(), search.PageRequest{UserID: 0, Scope: "inline"})
	close(gate)
	if p, err := e.SearchPage(context.Background(), typed("blue whale")); err != nil || !p.Ahead {
		t.Fatalf("user 1 lost the guess when user 0 cleared the query: ahead=%v, %v", p.Ahead, err)
	}
}

// A guess met a paused image source. The pause is over when the user asks.
func TestPauseMetByAGuessDoesNotOutliveIt(t *testing.T) {
	var calls atomic.Int32
	images := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		if calls.Add(1) == 1 {
			return search.SourcePage{}, search.ErrSourcePaused
		}
		return search.SourcePage{Results: media(0, 35)}, nil
	})
	videos := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		out := media(100, 35)
		for i := range out {
			out[i].Category = search.CatVideo
		}
		return search.SourcePage{Results: out}, nil
	})
	videos.cat = search.CatVideo
	e := newEngine(t, Options{Suggester: suggests("blue whale"), Sources: []search.Source{images, videos}})
	typing, full := typed("blue w"), typed("blue whale")
	typing.Categories, full.Categories = nil, nil
	e.SearchAhead(typing)
	eventually(t, e.guessesReady(1))
	p, err := e.SearchPage(context.Background(), full)
	n := 0
	for _, r := range p.Results {
		if r.Category == search.CatImage {
			n++
		}
	}
	if err != nil || n == 0 {
		t.Fatalf("%d images, image source asked %d times, degraded=%v, %v", n, calls.Load(), p.Degraded, err)
	}
}

// The window of a guess ends at the moment somebody asks for it. The guessed
// call then has the request's own window ahead of it and must go on.
func TestWindowOfAGuessDoesNotCancelThePromotedCall(t *testing.T) {
	cancelled := make(chan struct{}, 1)
	src := tolerantSource(func(ctx context.Context, _ search.SourceRequest) (search.SourcePage, error) {
		<-ctx.Done()
		cancelled <- struct{}{}
		return search.SourcePage{}, ctx.Err()
	})
	const window = 300 * time.Millisecond
	e := newEngine(t, Options{FirstPageWait: window, NativeTimeout: 2 * time.Second, Timeout: 3 * time.Second, Suggester: suggests("blue whale"), Sources: []search.Source{src}})
	e.SearchAhead(typed("blue w"))
	var s *session
	eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, s = range e.byID {
		}
		return s != nil && e.ahead.calls == 1
	})
	e.mu.Lock()
	time.Sleep(window + 50*time.Millisecond) // the timer fires while the request holds the lock
	promoted := time.Now()
	e.promoteLocked(s)
	e.mu.Unlock()
	select {
	case <-cancelled:
		if waited := time.Since(promoted); waited < window/2 {
			t.Fatalf("the guessed call was cancelled %v after the request came, not after %v", waited, window)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("never cancelled")
	}
}

// Videos came back incomplete for the guess and images failed. Asking for the
// images again must not forget that the videos are incomplete.
func TestRetryOfOneSourceKeepsTheOtherIncomplete(t *testing.T) {
	var calls atomic.Int32
	images := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		if calls.Add(1) == 1 {
			return search.SourcePage{}, fmt.Errorf("HTTP 500")
		}
		return search.SourcePage{Results: media(0, 12)}, nil
	})
	videos := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		out := media(100, 3)
		for i := range out {
			out[i].Category = search.CatVideo
		}
		return search.SourcePage{Results: out, Degraded: true}, nil
	})
	videos.cat = search.CatVideo
	e := newEngine(t, Options{Suggester: suggests("blue whale"), Sources: []search.Source{images, videos}})
	typing, full := typed("blue w"), typed("blue whale")
	typing.Categories, full.Categories = nil, nil
	e.SearchAhead(typing)
	eventually(t, e.guessesReady(1))
	p, err := e.SearchPage(context.Background(), full)
	if err != nil || len(p.Results) != 15 || !p.Degraded {
		t.Fatalf("%d results, degraded=%v, %v", len(p.Results), p.Degraded, err)
	}
}
