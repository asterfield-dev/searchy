package stream

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
)

type fakePhotos func(context.Context, string) (int, int, bool)

func (f fakePhotos) CheckPhoto(ctx context.Context, url string) (int, int, bool) { return f(ctx, url) }

func previews(start, count int) []search.MediaResult {
	out := media(start, count)
	for i := range out {
		out[i].OriginalURL = strings.Replace(out[i].MediaURL, "media.test", "original.test", 1)
		out[i].OriginalWidth, out[i].OriginalHeight = 1, 1
	}
	return out
}

func (e *Engine) photosChecked() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.photoChecks == 0 && e.ahead.photoChecks == 0 && e.jobs == 0 && e.ahead.jobs == 0
}

func TestCheckedOriginalsReplacePreviewsOnLaterPages(t *testing.T) {
	gate := make(chan struct{})
	var active, peak, calls atomic.Int32
	e := newEngine(t, Options{Sources: []search.Source{constantSource("photos", previews(0, 50))}, Photos: fakePhotos(func(_ context.Context, url string) (int, int, bool) {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		<-gate
		return 3000, 2000, !strings.HasSuffix(url, "/30.jpg")
	})})
	r := request()
	first, err := e.SearchPage(context.Background(), r)
	if err != nil || len(first.Results) != 24 {
		t.Fatalf("first page waited for originals: %d, %v", len(first.Results), err)
	}
	close(gate)
	eventually(t, e.photosChecked)
	again, _ := e.SearchPage(context.Background(), r)
	if !reflect.DeepEqual(first, again) || strings.Contains(first.Results[0].MediaURL, "original") {
		t.Fatal("a returned page changed after its originals were checked")
	}
	r.Offset = first.NextOffset
	second, err := e.SearchPage(context.Background(), r)
	if err != nil || len(second.Results) != 24 {
		t.Fatalf("second page: %d, %v", len(second.Results), err)
	}
	for _, result := range second.Results {
		upgraded := strings.HasPrefix(result.MediaURL, "https://original.test/")
		if result.ID == "0030" {
			if upgraded || result.Width != 800 {
				t.Fatalf("broken original was sent: %+v", result)
			}
		} else if !upgraded || result.Width != 3000 || result.Height != 2000 {
			t.Fatalf("checked original was not used: %+v", result)
		}
	}
	eventually(t, e.photosChecked)
	if peak.Load() > maxPhotoChecks || calls.Load() != 50 {
		t.Fatalf("checks: %d in total, %d at once", calls.Load(), peak.Load())
	}
}

func TestPreparedPageCarriesCheckedOriginalsAndGridSkipsThem(t *testing.T) {
	var calls atomic.Int32
	e := newEngine(t, Options{Suggester: suggests("blue whale"), Sources: []search.Source{tolerantSource(func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		return search.SourcePage{Results: previews(0, 35)}, nil
	})}, Photos: fakePhotos(func(context.Context, string) (int, int, bool) { calls.Add(1); return 3000, 2000, true })})
	grid := typed("grid")
	grid.WaitAll = true
	if p, err := e.SearchPage(context.Background(), grid); err != nil || p.Results[0].OriginalURL == "" || calls.Load() != 0 {
		t.Fatalf("grid must get unchecked originals: calls=%d, %v", calls.Load(), err)
	}
	e.SearchAhead(typed("blue w"))
	eventually(t, func() bool { return calls.Load() == maxAheadPhotos && e.photosChecked() })
	p, err := e.SearchPage(context.Background(), typed("blue whale"))
	if err != nil || !p.Ahead || len(p.Results) != 24 {
		t.Fatalf("prepared page: %d ahead=%v, %v", len(p.Results), p.Ahead, err)
	}
	for i, result := range p.Results {
		if strings.HasPrefix(result.MediaURL, "https://original.test/") != (i < maxAheadPhotos) {
			t.Fatalf("prepared page, result %d: %+v", i, result)
		}
	}
}

func TestStuckPhotoCheckEndsWithTheEngine(t *testing.T) {
	started, ended := make(chan struct{}, 64), make(chan struct{}, 64)
	e := newEngine(t, Options{Sources: []search.Source{constantSource("photos", previews(0, 30))}, Photos: fakePhotos(func(ctx context.Context, _ string) (int, int, bool) {
		started <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		return 0, 0, false
	})})
	if _, err := e.SearchPage(context.Background(), request()); err != nil {
		t.Fatal(err)
	}
	receive(t, started)
	e.Close()
	receive(t, ended)
}

func TestOnlyPausedSourcesAreNotAnEmptyResult(t *testing.T) {
	paused := sourceFunc("paused", func(context.Context, search.SourceRequest) (search.SourcePage, error) {
		return search.SourcePage{}, search.ErrSourcePaused
	})
	e := newEngine(t, Options{Sources: []search.Source{paused}})
	if _, err := e.SearchPage(context.Background(), request()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nobody was asked, yet the search looks empty: %v", err)
	}
	e = newEngine(t, Options{Sources: []search.Source{paused, constantSource("empty", nil)}})
	start := time.Now()
	if p, err := e.SearchPage(context.Background(), request()); err != nil || len(p.Results) != 0 || time.Since(start) > time.Second {
		t.Fatalf("honest empty answer: %+v, %v", p, err)
	}
}

func TestGuessedPhotosDoNotWaitForTheSearchOnScreen(t *testing.T) {
	gate, calls := make(chan struct{}), make(chan struct{}, 128)
	e := newEngine(t, Options{Suggester: suggests("blue whale"), Sources: []search.Source{tolerantSource(func(_ context.Context, r search.SourceRequest) (search.SourcePage, error) {
		if r.Query == "blue whale" {
			return search.SourcePage{Results: previews(100, 35)}, nil
		}
		return search.SourcePage{Results: previews(0, 60)}, nil
	})}, Photos: fakePhotos(func(ctx context.Context, url string) (int, int, bool) {
		if !strings.Contains(url, "/1") || len(url) < len("https://original.test/100.jpg") {
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return 0, 0, false
		}
		calls <- struct{}{}
		return 3000, 2000, true
	})})
	defer close(gate)
	if _, err := e.SearchPage(context.Background(), typed("blue w")); err != nil {
		t.Fatal(err)
	}
	e.SearchAhead(typed("blue w"))
	for range maxAheadPhotos {
		receive(t, calls)
	}
}
