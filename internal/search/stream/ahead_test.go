package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
)

type fakeSuggester func(context.Context, string, string) ([]string, error)

func (f fakeSuggester) Suggest(ctx context.Context, query, language string) ([]string, error) {
	return f(ctx, query, language)
}

func suggests(list ...string) search.Suggester {
	return fakeSuggester(func(context.Context, string, string) ([]string, error) { return list, nil })
}

// tolerant is a source that accepts guesses and counts the queries it gets.
type tolerant struct {
	fakeSource
	mu      sync.Mutex
	queries []string
}

func (s *tolerant) SearchesAhead() bool { return true }
func (s *tolerant) SearchSource(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
	s.mu.Lock()
	s.queries = append(s.queries, r.Query)
	s.mu.Unlock()
	return s.fn(ctx, r)
}
func (s *tolerant) count(query string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, q := range s.queries {
		if q == query {
			n++
		}
	}
	return n
}

func tolerantSource(fn func(context.Context, search.SourceRequest) (search.SourcePage, error)) *tolerant {
	return &tolerant{fakeSource: fakeSource{name: "tolerant", cat: search.CatImage, fn: fn}}
}

func fullPage(context.Context, search.SourceRequest) (search.SourcePage, error) {
	return search.SourcePage{Results: media(0, 35)}, nil
}

func typed(query string) search.PageRequest {
	r := request()
	r.Query = query
	return r
}

func (e *Engine) guessesReady(n int) func() bool {
	return func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		ready := 0
		for _, s := range e.byID {
			if s.ahead && s.job == nil && len(s.pool) > 0 {
				ready++
			}
		}
		return ready == n
	}
}

func TestGuessedQueryIsReadyAndOtherSourcesJoinLater(t *testing.T) {
	fast := tolerantSource(fullPage)
	var strict atomic.Int32
	e := newEngine(t, Options{Suggester: suggests("Steam Locomotive", "steam locomotives", "steam loco video"), Sources: []search.Source{fast,
		sourceFunc("strict", func(context.Context, search.SourceRequest) (search.SourcePage, error) {
			strict.Add(1)
			return search.SourcePage{Results: media(100, 20)}, nil
		}),
	}})
	e.SearchAhead(typed("steam loc"))
	eventually(t, e.guessesReady(maxGuesses))
	if strict.Load() != 0 || fast.count("steam loco video") != 0 {
		t.Fatalf("guess went too far: strict=%d queries=%v", strict.Load(), fast.queries)
	}
	p, err := e.SearchPage(context.Background(), typed("steam locomotive"))
	if err != nil || len(p.Results) != 24 || !p.Ahead || p.Degraded || p.NextOffset == "" {
		t.Fatalf("prepared page: %d results ahead=%v, %v", len(p.Results), p.Ahead, err)
	}
	eventually(t, func() bool { return strict.Load() == 1 })
	if fast.count("steam locomotive") != 1 {
		t.Fatalf("prepared search was repeated: %v", fast.queries)
	}
	eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.jobs == 0 && e.ahead.jobs == 0 })
	r := typed("steam locomotive")
	r.Offset = p.NextOffset
	next, err := e.SearchPage(context.Background(), r)
	if err != nil || len(next.Results) != 24 {
		t.Fatalf("second page misses the later source: %d, %v", len(next.Results), err)
	}
	other, err := e.SearchPage(context.Background(), typed("unrelated"))
	if err != nil || other.Ahead {
		t.Fatalf("unguessed search claims to be prepared: %v", err)
	}
}

func TestRequestJoinsRunningGuess(t *testing.T) {
	gate, started := make(chan struct{}), make(chan struct{}, 4)
	fast := tolerantSource(func(ctx context.Context, _ search.SourceRequest) (search.SourcePage, error) {
		started <- struct{}{}
		select {
		case <-gate:
			return search.SourcePage{Results: media(0, 35)}, nil
		case <-ctx.Done():
			return search.SourcePage{}, ctx.Err()
		}
	})
	e := newEngine(t, Options{FirstPageWait: time.Second, Suggester: suggests("blue whale"), Sources: []search.Source{fast}})
	e.SearchAhead(typed("blue w"))
	receive(t, started)
	// Older than the quality window, yet the user has only just asked.
	time.Sleep(40 * time.Millisecond)
	ch := asyncPage(e, context.Background(), typed("blue whale"))
	assertPending(t, ch)
	close(gate)
	out := receive(t, ch)
	if out.err != nil || len(out.page.Results) != 24 || !out.page.Ahead || fast.count("blue whale") != 1 {
		t.Fatalf("joined guess: %d results ahead=%v, %v, %v", len(out.page.Results), out.page.Ahead, fast.queries, out.err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ahead.jobs != 0 || e.ahead.sessions != 0 || e.ahead.calls != 0 {
		t.Fatalf("promoted guess still counted: %+v", e.ahead)
	}
}

func TestFailedGuessIsRetriedForTheUserAndPausesGuessing(t *testing.T) {
	gate, started := make(chan struct{}), make(chan struct{}, 4)
	var calls atomic.Int32
	fast := tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-gate
			return search.SourcePage{}, errors.New("upstream rejected private query")
		}
		return search.SourcePage{Results: media(0, 35)}, nil
	})
	var asked atomic.Int32
	e := newEngine(t, Options{FirstPageWait: time.Second, Sources: []search.Source{fast}, Suggester: fakeSuggester(func(context.Context, string, string) ([]string, error) {
		asked.Add(1)
		return []string{"blue whale"}, nil
	})})
	e.SearchAhead(typed("blue w"))
	receive(t, started)
	ch := asyncPage(e, context.Background(), typed("blue whale"))
	eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.jobs == 1 })
	close(gate)
	out := receive(t, ch)
	if out.err != nil || len(out.page.Results) != 24 || out.page.Degraded || calls.Load() != 2 {
		t.Fatalf("user paid for a failed guess: %d results calls=%d, %v", len(out.page.Results), calls.Load(), out.err)
	}
	e.SearchAhead(typed("red pan"))
	time.Sleep(10 * time.Millisecond)
	if asked.Load() != 1 {
		t.Fatal("guessing continued after the source objected")
	}
}

func TestGuessesDoNotTakeCapacityFromSearches(t *testing.T) {
	fast := tolerantSource(func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
		if strings.HasPrefix(r.Query, "guess") {
			<-ctx.Done()
			return search.SourcePage{}, ctx.Err()
		}
		return search.SourcePage{Results: media(0, 35)}, nil
	})
	e := newEngine(t, Options{MaxConcurrent: 1, Sources: []search.Source{fast}, Suggester: fakeSuggester(func(_ context.Context, query, _ string) ([]string, error) {
		return []string{query + " one", query + " two", query + " three"}, nil
	})})
	for i := range 6 {
		r := typed(fmt.Sprintf("guess %d", i))
		r.UserID = int64(i)
		e.SearchAhead(r)
	}
	eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.ahead.suggesting == 0 && e.ahead.calls > 0 })
	e.mu.Lock()
	if e.ahead.jobs > maxAheadJobs || e.ahead.calls > maxAheadCalls || e.sources[0].guessing > maxGuesses || e.jobs != 0 || e.active != 0 {
		t.Errorf("guess limits: %+v jobs=%d active=%d", e.ahead, e.jobs, e.active)
	}
	e.mu.Unlock()
	start := time.Now()
	p, err := e.SearchPage(context.Background(), typed("real search"))
	if err != nil || len(p.Results) != 24 || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("search beside guesses: %d results in %v, %v", len(p.Results), time.Since(start), err)
	}
}

func TestTypingOnReplacesGuessAndEmptyQueryRevokesIt(t *testing.T) {
	ended := make(chan string, 8)
	fast := tolerantSource(func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
		<-ctx.Done()
		ended <- r.Query
		return search.SourcePage{}, ctx.Err()
	})
	e := newEngine(t, Options{Sources: []search.Source{fast}, Suggester: fakeSuggester(func(_ context.Context, query, _ string) ([]string, error) {
		return []string{query + " done"}, nil
	})})
	running := func(query string) func() bool { return func() bool { return fast.count(query) == 1 } }
	e.SearchAhead(typed("first"))
	eventually(t, running("first done"))
	e.SearchAhead(typed("second"))
	if got := receive(t, ended); got != "first done" {
		t.Fatalf("typing on stopped %q", got)
	}
	eventually(t, running("second done"))
	if _, err := e.SearchPage(context.Background(), search.PageRequest{UserID: 1, Scope: "inline"}); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, ended); got != "second done" {
		t.Fatalf("empty query stopped %q", got)
	}
	eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.byID) == 0 && len(e.ahead.owners) == 0 && e.ahead.jobs == 0 && e.ahead.calls == 0 && e.ahead.sessions == 0
	})
}

func TestGuessesAreEvictedBeforeSearches(t *testing.T) {
	fast := tolerantSource(func(_ context.Context, r search.SourceRequest) (search.SourcePage, error) {
		return search.SourcePage{Results: media(0, 30)}, nil
	})
	e := newEngine(t, Options{CacheSize: 90, MaxResults: 30, Sources: []search.Source{fast}, Suggester: fakeSuggester(func(_ context.Context, query, _ string) ([]string, error) {
		return []string{query + " done"}, nil
	})})
	first, err := e.SearchPage(context.Background(), typed("mine"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		e.SearchAhead(typed(fmt.Sprintf("guess %d", i)))
		eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.ahead.suggesting == 0 && e.ahead.jobs == 0 })
	}
	if _, err := e.SearchPage(context.Background(), typed("another")); err != nil {
		t.Fatal(err)
	}
	r := typed("mine")
	r.Offset = first.NextOffset
	if _, err := e.SearchPage(context.Background(), r); err != nil {
		t.Fatalf("a guess pushed out a real search: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0
	for _, s := range e.byID {
		total += len(s.pool) + s.count
	}
	if e.used > 90 || total != e.used {
		t.Fatalf("result budget: %d accounted, %d actual", e.used, total)
	}
}

func TestSearchAheadIgnoresUnsuitableRequests(t *testing.T) {
	var asked atomic.Int32
	e := newEngine(t, Options{Sources: []search.Source{tolerantSource(fullPage)}, Suggester: fakeSuggester(func(context.Context, string, string) ([]string, error) {
		asked.Add(1)
		return nil, nil
	})})
	continuation, grid := typed("steam"), typed("steam")
	continuation.Offset, grid.WaitAll = "cursor", true
	for _, r := range []search.PageRequest{typed(""), typed("ab"), typed(strings.Repeat("long ", 40)), continuation, grid} {
		e.SearchAhead(r)
	}
	newEngine(t, Options{Sources: []search.Source{tolerantSource(fullPage)}}).SearchAhead(typed("steam"))
	time.Sleep(10 * time.Millisecond)
	if asked.Load() != 0 {
		t.Fatalf("unsuitable requests asked for suggestions %d times", asked.Load())
	}
}

func TestAheadOwnersAreForgottenAndQueryStaysOutOfLogs(t *testing.T) {
	var log bytes.Buffer
	var mu sync.Mutex
	e := newEngine(t, Options{CacheTTL: 40 * time.Millisecond, Sources: []search.Source{tolerantSource(fullPage)},
		Logger: slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Suggester: fakeSuggester(func(_ context.Context, query, _ string) ([]string, error) {
			if strings.Contains(query, "bad") {
				return nil, errors.New("no answer for " + query)
			}
			return []string{query + " secret"}, nil
		})})
	for i, query := range []string{"private one", "private bad"} {
		r := typed(query)
		r.UserID = int64(i)
		e.SearchAhead(r)
	}
	eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.ahead.suggesting == 0 && len(e.ahead.owners) == 0 && len(e.byID) == 0 && e.ahead.sessions == 0
	})
	mu.Lock()
	defer mu.Unlock()
	if text := log.String(); strings.Contains(text, "private") || strings.Contains(text, "secret") || !strings.Contains(text, "suggestions") {
		t.Fatalf("unexpected diagnostics: %s", text)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

func TestCompletionsKeepOnlyContinuations(t *testing.T) {
	got := completions("Кот в", []string{"кот в", "Кот в  сапогах", "кот в сапогах", "котик", "кот в шляпе", "кот в космосе"})
	if len(got) != 2 || got[0] != "кот в сапогах" || got[1] != "кот в шляпе" {
		t.Fatalf("completions: %q", got)
	}
}
