package bot

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/asterfield-dev/tg"
)

const (
	// pollSeconds is Telegram's own long-poll duration. The client derives its
	// HTTP deadline from it, so a slow network cannot cut a poll short.
	pollSeconds = 25
	// defaultWorkers bounds how many updates are handled at once.
	defaultWorkers = 32
	// pollBackoffStep is added per consecutive failure, and maxPollBackoff caps
	// the result: a sustained outage should not hammer the network, or the
	// logs, every second.
	pollBackoffStep = time.Second
	maxPollBackoff  = 30 * time.Second
)

func updateWorkers(n int) int {
	if n < 1 {
		return defaultWorkers
	}
	return n
}

// Run long-polls Telegram and dispatches updates until ctx is cancelled.
//
// Updates are handled concurrently rather than in arrival order, because the
// inline path deliberately abandons work: a newer keystroke cancels the search
// for the older one, which only works when both are in flight at once. Handling
// one update at a time would turn every keystroke into a full search.
//
// The offset therefore advances as soon as an update is dispatched, not once
// it is finished. Confirming work that is still running loses an update if the
// process dies mid-flight; the alternative is a poll loop held hostage by the
// slowest search. searchy's work is a stateless search with no bookkeeping to
// reconcile, so a lost update costs a user one retyped query.
func (h *Handlers) Run(ctx context.Context) error {
	backoffStep := h.pollBackoffStep
	if backoffStep <= 0 {
		backoffStep = pollBackoffStep
	}
	slots := make(chan struct{}, updateWorkers(h.workers))
	var inFlight sync.WaitGroup
	// Handlers write to Telegram and to the analytics store; let them finish
	// before the caller tears those down.
	defer inFlight.Wait()

	var offset int64
	var pollFailures int
	for ctx.Err() == nil {
		updates, err := h.api.GetUpdates(ctx, offset, pollSeconds)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			pollFailures++
			delay := min(time.Duration(pollFailures)*backoffStep, maxPollBackoff)
			// The same error repeats for as long as the outage lasts: log the
			// first few, then sample.
			if pollFailures <= 3 || pollFailures%10 == 0 {
				h.log.Error("telegram polling failed", "err", err, "consecutive_failures", pollFailures, "retry_in", delay)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			continue
		}
		if pollFailures > 0 {
			h.log.Info("telegram polling recovered", "after_failures", pollFailures)
			pollFailures = 0
		}
		for _, update := range updates {
			offset = update.UpdateID + 1
			if iq := update.InlineQuery; iq != nil {
				h.deb.supersede(iq.From.ID, update.UpdateID, isContinuation(iq))
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			inFlight.Add(1)
			go func(update tg.Update) {
				defer inFlight.Done()
				defer func() { <-slots }()
				defer h.survive("update")
				h.Route(ctx, &update)
			}(update)
		}
	}
	return nil
}

// survive, deferred, keeps one bad update from taking the bot down: Telegram
// would deliver it again after the restart. The panic value stays out of the log
// unless it comes from the runtime, since it could quote the query.
func (h *Handlers) survive(where string) {
	v := recover()
	if v == nil {
		return
	}
	reason := fmt.Sprintf("%T", v)
	if err, ok := v.(runtime.Error); ok {
		reason = err.Error()
	}
	h.log.Error("panic", "in", where, "reason", reason, "stack", string(debug.Stack()))
}
