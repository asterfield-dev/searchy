package stream

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"searchy/internal/search"
)

// Only this bounded coordinator and its active calls retain query text. There
// is no queued closure or idle session containing it between Telegram requests.
func (e *Engine) run(s *session, j *job, query, language string, cats []search.Category, limit int, waitAll bool) {
	defer e.wg.Done()
	defer func() {
		e.mu.Lock()
		cancel, cancelNative := j.cancel, j.cancelNative
		e.mu.Unlock()
		cancelNative()
		cancel()
	}()
	e.mu.Lock()
	window, nativeC := j.start, j.native.Done()
	e.mu.Unlock()
	quality := time.NewTimer(e.options.FirstPageWait)
	defer quality.Stop()
	qualityC := quality.C
	for {
		e.mu.Lock()
		if e.closed || s.evicted || s.job != j || j.ctx.Err() != nil {
			e.finishLocked(s, j)
			e.mu.Unlock()
			return
		}
		if !window.Equal(j.start) {
			// The user asked for this guess: the window counts from that moment.
			window = j.start
			quality.Reset(e.options.FirstPageWait)
			qualityC = quality.C
			nativeC = j.native.Done()
		}
		nativePending := e.startSourcesLocked(s, j, query, language)
		windowPassed := time.Since(j.start) >= e.options.FirstPageWait
		weak := s.count == 0 && clearlyWeak(query, s.pool)
		// A healthy single provider does not pay the fallback's latency. Once a
		// fallback has supplied results its own exact continuation is preserved.
		wantFallback := e.options.Fallback != nil && !s.ahead && !s.limited && !s.fallback.done && !s.fallback.failed && !s.fallback.pending && s.fallback.calls < maxPages && s.count+len(s.pool) < s.budget && (s.fallback.calls > 0 && len(s.pool) < j.target || weak && (windowPassed || !nativePending))
		if wantFallback && e.active < e.options.MaxConcurrent && e.fallbacks < min(2, e.options.MaxConcurrent) {
			cursor := e.openCursor(s.fallback.cursor)
			s.fallback.pending = true
			s.fallback.calls++
			e.active++
			e.fallbacks++
			go e.callFallback(s, j, query, language, cats, cursor, limit, waitAll)
		}
		// Whoever waits for this job must see it end in the same step that found
		// nothing left to do, or a late request could join a job that is over.
		// A spent budget ends it early: no page could take another result.
		if !nativePending && !s.fallback.pending && !wantFallback || s.count >= s.budget {
			e.finishLocked(s, j)
			e.mu.Unlock()
			return
		}
		changed, done := e.changed, j.ctx.Done()
		e.mu.Unlock()
		select {
		case <-done:
		case <-nativeC:
			nativeC = nil
		case <-qualityC:
			qualityC = nil
			e.mu.Lock()
			// The tick may still be that of the guess's own window.
			if j.cancelGuess != nil && time.Since(j.start) >= e.options.FirstPageWait {
				j.cancelGuess() // a hung guess is asked again on the request's terms
			}
			e.notifyLocked()
			e.mu.Unlock()
		case <-changed:
		}
	}
}

// startSourcesLocked launches what the job may ask for now and reports whether
// it still waits for a native source. Every provider receives an initial
// opportunity. Continuations are fetched only to fill a bounded lookahead,
// preserving their leftovers. A guess asks only the sources that tolerate it,
// once each, inside limits of its own.
func (e *Engine) startSourcesLocked(s *session, j *job, query, language string) bool {
	if j.native.Err() != nil || s.limited {
		return false
	}
	initial := false
	for i, state := range s.states {
		if !state.done && !state.failed && state.calls == 0 && (!s.ahead || e.sources[i].guesses) {
			initial = true
			break
		}
	}
	pending := false
	for i := range s.states {
		state, src := &s.states[i], &e.sources[i]
		if state.pending {
			pending = true
			continue
		}
		if state.done || state.failed || state.calls >= maxPages || s.ahead && (!src.guesses || state.calls > 0) {
			continue
		}
		if state.calls > 0 && (len(s.pool) >= j.target || s.count+len(s.pool) >= s.budget) {
			continue
		}
		pending = true
		// A fast provider's continuation must not take the last slot before
		// another provider has made its first request.
		if initial && state.calls > 0 {
			continue
		}
		if s.ahead {
			if e.ahead.calls >= maxAheadCalls || src.guessing >= maxGuesses {
				continue
			}
			e.ahead.calls++
			src.guessing++
		} else {
			if e.active >= e.options.MaxConcurrent || src.active >= min(2, e.options.MaxConcurrent) {
				continue
			}
			e.active++
			src.active++
		}
		cursor := e.openCursor(state.cursor)
		state.pending = true
		state.calls++
		go e.callSource(j.native, s, j, i, query, language, cursor, s.ahead)
	}
	return pending
}

// finishLocked detaches the job. Sources it never heard back from count as
// failed, unless nobody was waiting for them any more.
func (e *Engine) finishLocked(s *session, j *job) {
	if s.job == j {
		if s.count < s.budget && (j.ctx.Err() != nil || j.native.Err() != nil) {
			for i := range s.states {
				state := &s.states[i]
				if state.pending || !state.done && !state.failed && state.calls == 0 {
					state.failed = true
					s.failed = true
				}
			}
			if s.fallback.pending {
				s.fallback.failed = true
				s.failed = true
			}
		}
		for i := range s.states {
			s.states[i].pending = false
		}
		s.fallback.pending = false
		s.job = nil
		e.clearLeasesLocked(s)
		// A short page plus a failure is not worth keeping for the next person.
		if s.failed && s.thin {
			s.retry = true
		}
		if s.retry {
			e.unlinkKeyLocked(s)
		}
	}
	if j.ahead {
		e.ahead.jobs--
		if s.ahead && len(s.pool) == 0 {
			e.removeLocked(s)
		}
	} else {
		e.jobs--
	}
	e.notifyLocked()
}

func (e *Engine) callSource(ctx context.Context, s *session, j *job, index int, query, language, cursor string, guessed bool) {
	start := time.Now()
	page, err := e.sources[index].backend.SearchSource(ctx, search.SourceRequest{Query: query, Language: language, Cursor: cursor})
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	// Clone while the provider still owns the returned slice; session storage
	// never aliases a provider's reusable response or the caller's results.
	page.Results = boundedResults(page.Results, s.budget)
	e.diagnose(e.sources[index].name, start, len(page.Results), page.Degraded, err)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil && !errors.Is(err, context.Canceled) && e.sources[index].guesses {
		// Whatever the trouble is, the source has no capacity to spare.
		e.ahead.pausedUntil = time.Now().Add(aheadPause)
	}
	if guessed {
		e.ahead.calls--
		e.sources[index].guessing--
	} else {
		e.active--
		e.sources[index].active--
	}
	if !s.evicted && s.job == j {
		state := &s.states[index]
		state.pending = false
		if guessed && !s.ahead && err != nil && !errors.Is(err, search.ErrSourcePaused) {
			// Someone is waiting for this search now, and a guess gets less time
			// than a request: let the source try again on the request's terms.
			state.calls = 0
		} else {
			e.acceptLocked(s, state, query, cursor, page.NextCursor, page.Results, page.Degraded, err, e.sources[index].category)
		}
	}
	e.notifyLocked()
}

func (e *Engine) callFallback(s *session, j *job, query, language string, cats []search.Category, cursor string, limit int, waitAll bool) {
	start := time.Now()
	// This shared cache receives only anonymous media. User-specific handoff
	// URLs must be created by the delivery layer after search has returned.
	page, err := e.options.Fallback.SearchPage(j.ctx, search.PageRequest{
		Query: query, Categories: append([]search.Category(nil), cats...), Language: language,
		Offset: cursor, Limit: limit, WaitAll: waitAll,
	})
	if j.ctx.Err() != nil {
		err = j.ctx.Err()
	}
	page.Results = boundedResults(page.Results, s.budget)
	filtered := page.Results[:0]
	for _, result := range page.Results {
		if containsCategory(cats, result.Category) {
			filtered = append(filtered, result)
		}
	}
	page.Results = filtered
	e.diagnose("fallback", start, len(page.Results), page.Degraded, err)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active--
	e.fallbacks--
	if !s.evicted && s.job == j {
		s.fallback.pending = false
		e.acceptLocked(s, &s.fallback, query, cursor, page.NextOffset, page.Results, page.Degraded, err, "")
	}
	e.notifyLocked()
}

func (e *Engine) acceptLocked(s *session, state *continuation, query, cursor, next string, results []search.MediaResult, degraded bool, err error, category search.Category) {
	if errors.Is(err, search.ErrSourcePaused) {
		s.paused = true
		if len(state.seen) == 0 {
			state.done, state.paused = true, true
			return
		}
		// It has more results and comes back soon, so a later page asks again.
		state.failed, s.failed = true, true
		state.done = state.calls >= maxPages
		return
	}
	if err != nil {
		state.failed = true
		if state.calls >= maxPages {
			state.done = true
		}
		s.failed = true
		// Errors may contain echoed request URLs. They are deliberately not
		// retained, wrapped or logged, including through an injected logger.
		return
	}
	s.answered = true
	state.seen = append(state.seen, e.cursorDigest(cursor))
	if next == "" {
		state.done = true
		state.cursor = nil
	} else {
		nextKey := e.cursorDigest(next)
		for _, key := range state.seen {
			if key == nextKey {
				state.done = true
				degraded = true
				break
			}
		}
		if state.calls >= maxPages {
			state.done = true
		}
		if !state.done {
			sealed, sealErr := e.sealCursor(next)
			if sealErr != nil {
				state.done = true
				degraded = true
			} else {
				state.cursor = sealed
			}
		}
	}
	if degraded {
		s.failed = true
		state.partial = true
	}
	filtered := results[:0]
	for _, r := range results {
		if category != "" && r.Category != category {
			continue
		}
		filtered = append(filtered, r)
	}
	e.mergeLocked(s, query, filtered)
	e.checkPhotosLocked(s)
}

// diagnose reports a source call without the query or provider text. Routine
// calls stay at debug level; a source changing between working and failing is
// logged once, because that is what an operator has to know.
func (e *Engine) diagnose(name string, start time.Time, count int, degraded bool, err error) {
	status, reason := "ok", search.FailureReason(err)
	switch {
	case errors.Is(err, context.Canceled):
		status = "canceled"
	case errors.Is(err, search.ErrSourcePaused):
		status = "paused"
	case err != nil:
		status = "error"
	case degraded:
		status = "degraded"
	}
	level := slog.LevelDebug
	if status != "canceled" {
		state := status + "/" + reason
		e.mu.Lock()
		before, known := e.reported[name]
		e.reported[name] = state
		e.mu.Unlock()
		if status != "ok" && before != state {
			level = slog.LevelWarn
		} else if status == "ok" && known && before != state {
			level = slog.LevelInfo
		}
	}
	e.options.Logger.Log(context.Background(), level, "search source", "source", name, "status", status, "reason", reason, "results", count, "duration_ms", time.Since(start).Milliseconds())
}

func clearlyWeak(query string, pool []search.MediaResult) bool {
	if len(pool) == 0 {
		return true
	}
	if len(pool) >= 3 {
		return false
	}
	query = strings.ToLower(strings.TrimSpace(query))
	for _, r := range pool {
		if query != "" && strings.Contains(strings.ToLower(r.Title), query) {
			return false
		}
	}
	return true
}

var _ search.Backend = (*Engine)(nil)
