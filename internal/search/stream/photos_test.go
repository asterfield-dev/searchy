package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/httpx"
	"searchy/internal/search"
	"searchy/internal/search/native"
)

type fakePhotos func(context.Context, string) (int, int, bool)

func (f fakePhotos) CheckPhoto(ctx context.Context, url string) (int, int, bool) { return f(ctx, url) }

func previews(start, count int) []search.MediaResult {
	out := media(start, count)
	for i := range out {
		out[i].OriginalURL = strings.Replace(out[i].MediaURL, "media.test", "original.test", 1)
		out[i].OriginalWidth, out[i].OriginalHeight = 3000, 2000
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

func bingImages(count int) []search.MediaResult {
	out := media(0, count)
	for i := range out {
		out[i].Title = "unrelated"
		out[i].PageURL = fmt.Sprintf("https://pages.example.com/%d", i)
		out[i].ThumbURL = fmt.Sprintf("https://ts1.mm.bing.net/th?id=OIP.%d&pid=15.1", i)
		out[i].MediaURL, out[i].Width, out[i].Height = out[i].ThumbURL, 474, 316
		out[i].OriginalURL = fmt.Sprintf("https://photos.example.com/%d.jpg", i)
		out[i].OriginalWidth, out[i].OriginalHeight = 3000, 2000
	}
	return out
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Some sites answer a foreign request with a pixel or a "no hotlinking" picture:
// a valid JPEG with status 200. It must not replace a good preview.
func TestStandInPictureDoesNotReplaceThePreview(t *testing.T) {
	var pixel bytes.Buffer
	if err := jpeg.Encode(&pixel, image.NewGray(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(pixel.Bytes())
	}))
	defer server.Close()
	client := httpx.NewGuarded(func(string) bool { return true }, netip.Addr.IsLoopback)
	base := client.Transport
	client.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(server.URL, "http://")
		return base.RoundTrip(r)
	})
	e := newEngine(t, Options{Sources: []search.Source{constantSource("bing", bingImages(48))}, Photos: native.NewPhotoChecker(client), Rank: native.Rank})
	r := request()
	first, err := e.SearchPage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, e.photosChecked)
	r.Offset = first.NextOffset
	second, err := e.SearchPage(context.Background(), r)
	if err != nil || len(second.Results) == 0 {
		t.Fatalf("second page: %d, %v", len(second.Results), err)
	}
	if got := second.Results[0]; got.Width*got.Height < 474*316 {
		t.Fatalf("a %dx%d picture replaced the 474x316 preview of a 3000x2000 one: %s", got.Width, got.Height, got.MediaURL)
	}
}

// Two rare pictures come from Bing directly and, as the search is weak, once
// more from the fallback, which knows them only by the preview.
func TestFallbackDoesNotRepeatAPictureWhoseOriginalWasChecked(t *testing.T) {
	for _, checked := range []bool{false, true} {
		t.Run(fmt.Sprintf("originals checked=%v", checked), func(t *testing.T) {
			var checks atomic.Int32
			legacy := fakeBackend(func(context.Context, search.PageRequest) (search.Page, error) {
				if checked {
					eventually(t, func() bool { return checks.Load() == 2 })
					time.Sleep(20 * time.Millisecond)
				}
				var out []search.MediaResult
				for _, r := range bingImages(2) {
					out = append(out, search.MediaResult{Category: r.Category, Title: r.Title, MediaURL: r.ThumbURL, ThumbURL: r.ThumbURL, PageURL: r.PageURL, Engine: "bing images"})
				}
				return search.Page{Results: out}, nil
			})
			e := newEngine(t, Options{Sources: []search.Source{constantSource("bing", bingImages(2))}, Rank: native.Rank, Fallback: native.NewFallback(legacy),
				Photos: fakePhotos(func(context.Context, string) (int, int, bool) { checks.Add(1); return 3000, 2000, checked })})
			p, err := e.SearchPage(context.Background(), request())
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range p.Results {
				t.Log(r.PageURL, r.MediaURL)
			}
			if len(p.Results) != 2 {
				t.Fatalf("%d cards for 2 pictures", len(p.Results))
			}
		})
	}
}

// One user's page takes all 24 slots. When they come free, the other search
// that found none is never looked at again.
func TestFreedPhotoSlotsReachTheSearchThatWaited(t *testing.T) {
	gate := make(chan struct{})
	var second atomic.Int32
	e := newEngine(t, Options{Sources: []search.Source{sourceFunc("bing", func(_ context.Context, r search.SourceRequest) (search.SourcePage, error) {
		if r.Query == "second" {
			return search.SourcePage{Results: previews(1000, 48)}, nil
		}
		return search.SourcePage{Results: previews(0, 48)}, nil
	})}, Photos: fakePhotos(func(ctx context.Context, url string) (int, int, bool) {
		if len(url) == len("https://original.test/1000.jpg") {
			second.Add(1)
			return 3000, 2000, true
		}
		<-gate
		return 3000, 2000, true
	})})
	if _, err := e.SearchPage(context.Background(), typed("first")); err != nil {
		t.Fatal(err)
	}
	r := typed("second")
	r.UserID = 2
	p, err := e.SearchPage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	close(gate)
	eventually(t, e.photosChecked)
	r.Offset = p.NextOffset
	next, err := e.SearchPage(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if n := second.Load(); n == 0 || !strings.Contains(next.Results[0].MediaURL, "original") {
		t.Fatalf("all slots are free, yet %d originals of the second search were checked", n)
	}
}

// The check found the original dead. Another source then names the same address
// as its photo, without a preview, and the dead address must not win.
func TestRefusedOriginalDoesNotReturnWithADuplicate(t *testing.T) {
	refused := make(chan struct{})
	bing := bingImages(1)
	later := bing[0]
	later.MediaURL, later.Width, later.Height = later.OriginalURL, later.OriginalWidth, later.OriginalHeight
	later.ThumbURL, later.Engine = later.OriginalURL, "other"
	later.OriginalURL, later.OriginalWidth, later.OriginalHeight = "", 0, 0
	e := newEngine(t, Options{FirstPageWait: 300 * time.Millisecond, Rank: native.Rank, Sources: []search.Source{constantSource("bing", bing),
		sourceFunc("other", func(context.Context, search.SourceRequest) (search.SourcePage, error) {
			<-refused
			time.Sleep(20 * time.Millisecond)
			return search.SourcePage{Results: []search.MediaResult{later}}, nil
		})},
		Photos: fakePhotos(func(context.Context, string) (int, int, bool) { close(refused); return 0, 0, false })})
	p, err := e.SearchPage(context.Background(), request())
	if err != nil || len(p.Results) != 1 {
		t.Fatalf("%d results, %v", len(p.Results), err)
	}
	if got := p.Results[0]; got.MediaURL != bing[0].ThumbURL {
		t.Fatalf("the refused address is sent: %s", got.MediaURL)
	}
}

func TestPreviewIDIgnoresTheHostAndTheParameters(t *testing.T) {
	for thumb, want := range map[string]string{
		"https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1":        "OIP.x",
		"https://tse4.mm.bing.net/th/id/OIP.x?pid=Api&w=474":  "OIP.x",
		"https://ts4.explicit.bing.net/th?id=OIP.x&pid=15.1":  "OIP.x",
		"https://images.example.com/th?id=OIP.x":              "",
		"https://mm.bing.net.example.com/th/id/OIP.x?pid=Api": "",
	} {
		if got := previewID(thumb); got != want {
			t.Errorf("%s: %q, want %q", thumb, got, want)
		}
	}
}
