package bot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/db"
)

func openTestStore(t *testing.T, postgres *fakePostgres) *db.Store {
	t.Helper()
	store, err := db.Open(context.Background(), postgres.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// A user who types on cancels the first query while core is still being asked
// for their language. The Telegram hint used to be cached at that moment, and
// their saved language was gone until the next restart.
func TestLanguageLookupCutShortIsNotRemembered(t *testing.T) {
	var ready atomic.Bool
	asked := make(chan struct{}, 1)
	postgres := newFakePostgres(t, func(sql string) ([]string, error) {
		if !strings.Contains(sql, "effective_language") {
			return nil, nil
		}
		if ready.Load() {
			return []string{"uk"}, nil
		}
		asked <- struct{}{}
		return nil, errHang
	})
	h := &Handlers{langCache: newLangCache(), core: postgres.core(t)}
	user := &tg.User{ID: 42, LanguageCode: "en"}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.langResolve(ctx, user)
	}()
	<-asked
	cancel()
	<-done

	ready.Store(true)
	if got := h.langResolve(context.Background(), user); got != "uk" {
		t.Fatalf("language after an interrupted lookup = %q, want the saved uk", got)
	}
}

// Core keeps one claim per bot and user, and the detected language is written to
// the same place as the picked one.
func TestStartDoesNotOverwriteALanguageItCouldNotRead(t *testing.T) {
	for name, answer := range map[string]error{"hangs": errHang, "fails at once": errors.New("too many connections"), "has none": nil} {
		postgres := newFakePostgres(t, func(sql string) ([]string, error) {
			if strings.Contains(sql, "effective_language") {
				return nil, answer
			}
			return nil, nil
		})
		h := &Handlers{langCache: newLangCache(), core: postgres.core(t)}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		if answer != errHang {
			ctx = context.Background()
		}
		if got := h.onStart(ctx, &tg.User{ID: 42, LanguageCode: "de"}); got != "de" {
			t.Errorf("%s: language = %q, want the Telegram hint", name, got)
		}
		cancel()
		if answer != nil {
			time.Sleep(50 * time.Millisecond)
			if postgres.count("set_language") != 0 {
				t.Errorf("%s: wrote a detected language without knowing the saved one", name)
			}
			continue
		}
		eventually(t, "a new user's language to be saved", func() bool { return postgres.count("set_language") == 1 })
	}
}

func TestPerUserCachesAreBounded(t *testing.T) {
	languages := newLangCache()
	stats := newStatsCache(time.Minute)
	for id := int64(1); id <= 20000; id++ {
		languages.Add(id, "en")
		stats.put(id, db.Stats{}, time.Now())
	}
	if n := languages.Len(); n > 8192 {
		t.Errorf("language cache grew to %d users", n)
	}
	if n := stats.snaps.Len(); n > maxStatsSnaps {
		t.Errorf("stats cache grew to %d snapshots", n)
	}
	if _, ok := stats.get(20000); !ok {
		t.Error("the latest snapshot was evicted")
	}
}

// Zeros from a read that never finished must not be shown as fresh numbers for
// the next ten minutes.
func TestUnfinishedStatsReadIsNotCached(t *testing.T) {
	postgres := newFakePostgres(t, func(sql string) ([]string, error) {
		if strings.Contains(sql, "count(") {
			return nil, errHang
		}
		return nil, nil
	})
	h := &Handlers{store: openTestStore(t, postgres), statsCache: newStatsCache(time.Minute)}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if _, updated := h.statsView(ctx, 7, false); updated != "" {
		t.Errorf("an unfinished read claims to be updated at %q", updated)
	}
	if _, ok := h.statsCache.get(7); ok {
		t.Error("an unfinished read was cached")
	}
}

func newWatchHandlers(t *testing.T, stage func() ([]string, error), telegram http.HandlerFunc) (*Handlers, *logBuffer) {
	t.Helper()
	postgres := newFakePostgres(t, func(sql string) ([]string, error) {
		if strings.Contains(sql, "get_searchy_job_stage") {
			return stage()
		}
		return nil, nil
	})
	api := httptest.NewServer(telegram)
	t.Cleanup(api.Close)
	logs := &logBuffer{}
	return &Handlers{
		api: newTestClient(t, api.URL), vido: postgres.bridge(t),
		log: logs.logger(), watchInterval: 2 * time.Millisecond,
	}, logs
}

func (w *jobWatches) len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.jobs)
}

func waitForNoWatches(t *testing.T, h *Handlers) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); h.watches.len() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the watch never ended")
		}
	}
}

// Each watch used to poll a broken bridge for two hours and warn every four
// seconds.
func TestWatchGivesUpOnABrokenBridge(t *testing.T) {
	h, logs := newWatchHandlers(t,
		func() ([]string, error) { return nil, errors.New("down") },
		func(http.ResponseWriter, *http.Request) { t.Error("announced a job of unknown state") })
	h.watchDownload(context.Background(), 1, 42, 0)
	waitForNoWatches(t, h)
	if n := len(logs.lines(t, "vido job stage unavailable")); n != 1 {
		t.Fatalf("logged %d times, want once", n)
	}
}

func TestWatchStopsWhenTelegramRefusesTheChat(t *testing.T) {
	var actions atomic.Int32
	h, _ := newWatchHandlers(t,
		func() ([]string, error) { return []string{"processing", "uploading_video", "-", "-", "false"}, nil },
		func(w http.ResponseWriter, _ *http.Request) {
			actions.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked"}`))
		})
	h.watchDownload(context.Background(), 1, 42, 0)
	waitForNoWatches(t, h)
	if n := actions.Load(); n != 1 {
		t.Fatalf("sent %d chat actions to a chat that refused the first", n)
	}
}

func TestWatchesEndWithTheBotAndAreBounded(t *testing.T) {
	h, _ := newWatchHandlers(t,
		func() ([]string, error) { return []string{"processing", "-", "-", "-", "false"}, nil },
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"ok":true,"result":true}`)) })
	h.watchInterval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for id := int64(0); id < 2*maxJobWatches; id++ {
		h.watchDownload(ctx, id, 42, 0)
	}
	if n := h.watches.len(); n != maxJobWatches {
		t.Errorf("%d watches run at once, want %d", n, maxJobWatches)
	}
	cancel()
	waitForNoWatches(t, h)
}
