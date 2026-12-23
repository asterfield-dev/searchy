package stream

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"searchy/internal/search"
)

// Ahead search starts the query a user is probably still typing. Telegram
// sends an inline query after every 400ms pause, so the finished one usually
// follows an unfinished one. Its likely completions are searched meanwhile and
// wait in ordinary sessions; the finished query then finds its page ready.
//
// Guesses must never cost a real search anything: they have their own job and
// request limits, are evicted first, and stop for a while when a source objects.
const (
	maxGuesses       = 2 // completions searched per typed query
	maxAheadJobs     = 4
	maxAheadCalls    = 4
	maxAheadSessions = 8
	maxSuggestCalls  = 8
	minAheadRunes    = 3
	maxAheadRunes    = 64
	suggestTimeout   = time.Second
	aheadTimeout     = 2 * time.Second
	aheadPause       = 5 * time.Minute
	// Sustained rate and burst of guessed searches, across all users. Somebody
	// typing without a break uses about one a second; a guess is two requests.
	aheadInterval = time.Second
	aheadBurst    = 20
)

type aheadState struct {
	jobs        int
	calls       int
	sessions    int
	suggesting  int
	photoChecks int
	tokens      float64
	refilled    time.Time
	pausedUntil time.Time
	owners      map[[32]byte]*guess
}

// guess is one owner's current round. It holds no query text.
type guess struct {
	cancel   context.CancelFunc
	asking   bool // suggestions are on their way
	sessions []*session
}

// SearchAhead prepares the likely completions of a typed query and returns at
// once. A newer call from the same owner replaces the round in progress.
func (e *Engine) SearchAhead(r search.PageRequest) {
	r = e.normalize(r)
	if e.options.Suggester == nil || r.Offset != "" || r.WaitAll {
		return
	}
	if n := utf8.RuneCountInString(foldQuery(r.Query)); n < minAheadRunes || n > maxAheadRunes {
		return
	}
	owner := e.ownerKey(r.UserID, r.Scope)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.ahead.suggesting >= maxSuggestCalls || !e.mayGuessLocked(time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, suggestTimeout)
	g := &guess{cancel: cancel, asking: true}
	if old := e.ahead.owners[owner]; old != nil {
		old.cancel()
		g.sessions = old.sessions
	}
	e.ahead.owners[owner] = g
	e.ahead.suggesting++
	go e.guess(ctx, g, owner, r)
}

func (e *Engine) guess(ctx context.Context, g *guess, owner [32]byte, r search.PageRequest) {
	defer g.cancel()
	start := time.Now()
	suggestions, err := e.options.Suggester.Suggest(ctx, r.Query, r.Language)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	e.diagnose("suggestions", start, len(suggestions), false, err)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ahead.suggesting--
	g.asking = false
	if err != nil || e.closed || e.ahead.owners[owner] != g {
		return
	}
	var sessions []*session
	for _, query := range completions(r.Query, suggestions) {
		r.Query = query
		if s := e.prepareLocked(r); s != nil {
			sessions = append(sessions, s)
		}
	}
	previous := g.sessions
	g.sessions = sessions
	for _, s := range previous {
		e.abandonLocked(s, sessions)
	}
}

// mayGuessLocked refills the shared allowance and reports whether one more
// guessed search fits it.
func (e *Engine) mayGuessLocked(now time.Time) bool {
	if !e.ahead.refilled.IsZero() {
		e.ahead.tokens = min(aheadBurst, e.ahead.tokens+float64(now.Sub(e.ahead.refilled))/float64(aheadInterval))
	}
	e.ahead.refilled = now
	return e.ahead.tokens >= 1 && !now.Before(e.ahead.pausedUntil)
}

// completions keeps the suggestions that continue what was typed.
func completions(typed string, suggestions []string) []string {
	base := foldQuery(typed)
	out := make([]string, 0, maxGuesses)
	for _, suggestion := range suggestions {
		text := foldQuery(suggestion)
		if text == base || !strings.HasPrefix(text, base) || utf8.RuneCountInString(text) > maxAheadRunes || len(out) > 0 && out[0] == text {
			continue
		}
		out = append(out, text)
		if len(out) == maxGuesses {
			break
		}
	}
	return out
}

// prepareLocked returns the session that answers r, starting it if needed, or
// nil when a search already covers it or the ahead limits are reached.
func (e *Engine) prepareLocked(r search.PageRequest) *session {
	key := e.requestKey(r)
	if s := e.byKey[key]; s != nil && time.Since(s.created) < e.options.CacheTTL && !s.retry {
		if s.ahead {
			return s
		}
		return nil
	}
	now := time.Now()
	if !e.mayGuessLocked(now) || e.ahead.jobs >= maxAheadJobs {
		return nil
	}
	for e.ahead.sessions >= maxAheadSessions {
		victim := e.victimLocked(nil, true)
		if victim == nil {
			return nil
		}
		e.removeLocked(victim)
	}
	if !e.makeSessionRoomLocked(true) {
		return nil
	}
	e.ahead.tokens--
	s := e.newSessionLocked(key, r)
	s.ahead = true
	e.ahead.sessions++
	// Whoever asks for this search while it runs gets a budget of their own, see
	// promoteLocked.
	ctx, cancel := context.WithTimeout(e.ctx, aheadTimeout)
	native, cancelNative := context.WithCancel(ctx)
	s.job = &job{ctx: ctx, cancel: cancel, native: native, cancelNative: cancelNative, start: now, target: min(2*r.Limit, s.budget), ahead: true}
	e.ahead.jobs++
	e.wg.Add(1)
	go e.run(s, s.job, r.Query, r.Language, r.Categories, r.Limit, false)
	return s
}

// promoteLocked turns a guess into the search somebody asked for. From here on
// it is subject to the ordinary limits, and the remaining sources join in.
func (e *Engine) promoteLocked(s *session) {
	s.ahead = false
	s.touched = time.Now()
	e.ahead.sessions--
	// What failed for a guess gets its first request for the user.
	// The same goes for a source that was switched off: it may be back.
	retried, partial := false, s.limited
	for i := range s.states {
		state := &s.states[i]
		partial = partial || state.partial
		if state.failed || state.paused {
			retried = retried || state.failed
			state.done = state.done && !state.paused
			state.failed, state.paused, state.calls = false, false, 0
		}
	}
	if retried {
		s.failed = partial
	}
	if j := s.job; j != nil {
		j.ahead = false
		j.start = time.Now()
		// The request gets a full budget of its own; the guessed call keeps the
		// old contexts and ends with them.
		cancelGuess := j.cancel
		j.cancelGuess = cancelGuess
		var cancel context.CancelFunc
		j.ctx, cancel = context.WithTimeout(e.ctx, e.options.Timeout)
		j.native, j.cancelNative = context.WithTimeout(j.ctx, e.options.NativeTimeout)
		j.cancel = func() { cancelGuess(); cancel() }
		e.ahead.jobs--
		e.jobs++
	}
	e.notifyLocked()
}

// abandonLocked stops a guess that no longer matches what the user types.
// A finished one stays available until it is evicted.
func (e *Engine) abandonLocked(s *session, keep []*session) {
	if slices.Contains(keep, s) {
		return
	}
	for _, g := range e.ahead.owners {
		if slices.Contains(g.sessions, s) {
			return // somebody else is typing towards it
		}
	}
	if s.ahead && s.job != nil {
		e.removeLocked(s)
	}
}

func (e *Engine) revokeGuessLocked(owner [32]byte) {
	g := e.ahead.owners[owner]
	if g == nil {
		return
	}
	g.cancel()
	delete(e.ahead.owners, owner)
	for _, s := range g.sessions {
		e.abandonLocked(s, nil)
	}
}

// forgetGuessesLocked drops owners whose round is over, so the map holds only
// people who are typing right now.
func (e *Engine) forgetGuessesLocked() {
	for owner, g := range e.ahead.owners {
		running := g.asking
		for _, s := range g.sessions {
			running = running || s.ahead && s.job != nil && !s.evicted
		}
		if !running {
			delete(e.ahead.owners, owner)
		}
	}
}

var _ search.AheadBackend = (*Engine)(nil)
