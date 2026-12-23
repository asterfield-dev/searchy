package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/i18n"
	"searchy/internal/search"
)

// coverServer serves a JPEG under every path and counts the requests. serve may
// take over a request by returning true.
type coverServer struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newCoverServer(t *testing.T, serve func(w http.ResponseWriter, r *http.Request) bool) *coverServer {
	t.Helper()
	picture := testJPEG(t)
	s := &coverServer{hits: make(map[string]int)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.mu.Unlock()
		if serve != nil && serve(w, r) {
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(picture)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *coverServer) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *coverServer) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, hits := range s.hits {
		n += hits
	}
	return n
}

// images returns n results with a picture of every size.
func (s *coverServer) images(n int) []search.MediaResult {
	out := make([]search.MediaResult, n)
	for i := range out {
		out[i] = search.MediaResult{
			ID: fmt.Sprint(i), Category: search.CatImage,
			TileURL:  fmt.Sprintf("%s/tile/%d", s.URL, i),
			ThumbURL: fmt.Sprintf("%s/thumb/%d", s.URL, i),
			MediaURL: fmt.Sprintf("%s/media/%d", s.URL, i),

			OriginalURL: fmt.Sprintf("%s/original/%d", s.URL, i), OriginalWidth: 4000, OriginalHeight: 3000,
		}
	}
	return out
}

func newGridHandlers(t *testing.T) (*Handlers, <-chan telegramCall) {
	t.Helper()
	return newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{}, nil
	})})
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (s *gridSession) kept(page int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pages[page] != nil
}

// An original can be a hundred times the size of its tile: ten of them behind
// one page would be tens of megabytes for a picture of 256-pixel cells.
func TestGridNeverDownloadsOriginalsItCanAvoid(t *testing.T) {
	covers := newCoverServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/tile/1" {
			http.NotFound(w, r)
			return true
		}
		return false
	})
	results := covers.images(3)
	results[2].TileURL, results[2].ThumbURL = "", ""
	h, _ := newGridHandlers(t)
	sess := newGridSession(context.Background(), results, "en")

	if _, picture := h.awaitPage(context.Background(), sess, 0); picture == nil {
		t.Fatal("no page")
	}
	for path, want := range map[string]int{
		"/tile/0": 1, "/thumb/0": 0, "/media/0": 0, "/original/0": 0,
		"/tile/1": 1, "/thumb/1": 1, "/media/1": 0, "/original/1": 0, // a dead tile has a thumbnail behind it
		"/media/2": 1, "/original/2": 0, // nothing else to show
	} {
		if got := covers.count(path); got != want {
			t.Errorf("%s was fetched %d times, want %d", path, got, want)
		}
	}
}

func TestConcurrentRequestsForAPageShareOneRender(t *testing.T) {
	covers := newCoverServer(t, func(http.ResponseWriter, *http.Request) bool {
		time.Sleep(20 * time.Millisecond)
		return false
	})
	h, _ := newGridHandlers(t)
	sess := newGridSession(context.Background(), covers.images(gridPageSize), "en")

	leaving, leave := context.WithCancel(context.Background())
	leave()
	if _, picture := h.awaitPage(leaving, sess, 0); picture != nil {
		t.Error("a caller that left got a picture")
	}
	var waiters sync.WaitGroup
	for range 8 {
		waiters.Go(func() {
			if _, picture := h.awaitPage(context.Background(), sess, 0); picture == nil {
				t.Error("no page: the first caller took the render with it")
			}
		})
	}
	waiters.Wait()
	if n := covers.total(); n != gridPageSize {
		t.Fatalf("%d covers downloaded, want each of %d once", n, gridPageSize)
	}
}

func TestOneSlowHostDoesNotHoldThePage(t *testing.T) {
	covers := newCoverServer(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/tile/3" {
			return false
		}
		<-r.Context().Done() // a download given up on has to be dropped, too
		return true
	})
	h, _ := newGridHandlers(t)
	sess := newGridSession(context.Background(), covers.images(gridPageSize), "en")

	start := time.Now()
	_, picture := h.awaitPage(context.Background(), sess, 0)
	if took := time.Since(start); picture == nil || took > 3*time.Second {
		t.Fatalf("picture %v after %v", picture != nil, took)
	}
	if sess.kept(0) {
		t.Error("a page with a cover missing was kept for good")
	}
}

// Nobody waits for a page that is rendered ahead, so it can wait for its covers.
func TestAWarmedPageIsComplete(t *testing.T) {
	covers := newCoverServer(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/tile/13" {
			time.Sleep(coverGrace + 200*time.Millisecond)
		}
		return false
	})
	h, _ := newGridHandlers(t)
	sess := newGridSession(context.Background(), covers.images(2*gridPageSize), "en")

	h.warmPage(sess, 1)
	h.warmPage(sess, 2) // there is none
	<-h.openPage(sess, 1).done
	if !sess.kept(1) {
		t.Fatal("the warmed page was not kept")
	}
	if _, picture := h.awaitPage(context.Background(), sess, 1); picture == nil || covers.total() != gridPageSize {
		t.Fatalf("picture %v after %d downloads, want the warmed one", picture != nil, covers.total())
	}
}

func TestGridPagesAreRenderedAheadAndUploadedOnce(t *testing.T) {
	covers := newCoverServer(t, nil)
	h, calls := newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{Results: covers.images(gridPageSize + 1)}, nil
	})})
	h.runGridSearch(context.Background(), 42, 0, &tg.User{ID: 7}, "cats", "dm")
	sent := receiveTelegramCall(t, calls, "sendPhoto")
	if sent["file:photo"] == "" {
		t.Fatalf("the first page was not uploaded: %v", sent)
	}
	eventually(t, "the next page to be rendered ahead", func() bool { return covers.count("/tile/10") == 1 })

	turn := func(page int) map[string]string {
		t.Helper()
		h.onGridCallback(context.Background(), &tg.CallbackQuery{
			ID: "page", From: tg.User{ID: 7}, Message: &tg.Message{MessageID: 10, Chat: tg.Chat{ID: 42}},
		}, gridToken(t, sent), "p", page)
		return receiveTelegramCall(t, calls, "editMessageMedia")
	}
	if fields := turn(1); !strings.Contains(fields["media"], "attach://") {
		t.Errorf("the second page was not uploaded: %s", fields["media"])
	}
	for _, page := range []int{0, 1} {
		if fields := turn(page); !strings.Contains(fields["media"], `"large-file"`) {
			t.Errorf("page %d was uploaded again: %s", page, fields["media"])
		}
	}
	if n := covers.total(); n != gridPageSize+1 {
		t.Errorf("%d covers downloaded, want each of %d once", n, gridPageSize+1)
	}
}

func gridToken(t *testing.T, fields map[string]string) string {
	t.Helper()
	var keyboard tg.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(fields["reply_markup"]), &keyboard); err != nil {
		t.Fatal(err)
	}
	tok, _, _, ok := parseGridCB(keyboard.InlineKeyboard[0][0].CallbackData)
	if !ok {
		t.Fatalf("no grid buttons in %s", fields["reply_markup"])
	}
	return tok
}

func TestAFileTelegramLostIsUploadedAgain(t *testing.T) {
	covers := newCoverServer(t, nil)
	h, _ := newGridHandlers(t)
	var edits []string
	api := telegramReplyServer(t, func(method string, fields map[string]string) (int, string) {
		if method != "editMessageMedia" {
			return http.StatusOK, ""
		}
		edits = append(edits, fields["media"])
		if strings.Contains(fields["media"], "lost-file") {
			return http.StatusBadRequest, "Bad Request: wrong file identifier/HTTP URL specified"
		}
		return http.StatusOK, ""
	})
	defer api.Close()
	h.api = newTestClient(t, api.URL)
	sess := newGridSession(context.Background(), covers.images(3), "en")
	page, _ := h.awaitPage(context.Background(), sess, 0)
	sess.pageShown(0, page, []tg.Photo{{FileID: "lost-file"}})

	h.editGridPage(context.Background(), 42, 10, 0, "tok", sess, 0)
	if len(edits) != 2 || !strings.Contains(edits[1], "attach://") {
		t.Fatalf("edits = %q, want the file id and then an upload", edits)
	}
}

func TestClosingAGridEndsItsRenders(t *testing.T) {
	covers := newCoverServer(t, func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	})
	h, _ := newGridHandlers(t)
	sess := newGridSession(context.Background(), covers.images(3), "en")
	h.grids.Add("tok", sess)
	page := h.openPage(sess, 0)
	eventually(t, "the downloads to start", func() bool { return covers.total() == 3 })

	h.onGridCallback(context.Background(), &tg.CallbackQuery{
		ID: "close", From: tg.User{ID: 7}, Message: &tg.Message{MessageID: 10, Chat: tg.Chat{ID: 42}},
	}, "tok", "x", 0)
	select {
	case <-page.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the render outlived its grid")
	}
	if _, ok := h.grids.Get("tok"); ok || sess.kept(0) {
		t.Error("the closed grid left something behind")
	}
}

// Callback data comes from the client. A page below zero used to slice out of
// range, and with nothing to recover the panic it took the whole bot down.
func TestGridCallbackIgnoresPagesThatDoNotExist(t *testing.T) {
	covers := newCoverServer(t, nil)
	h, calls := newGridHandlers(t)
	logs := &logBuffer{}
	h.log = logs.logger()
	h.grids.Add("tok", newGridSession(context.Background(), covers.images(11), "en"))
	for _, page := range []int{-1, 2, math.MinInt, math.MaxInt} {
		for _, action := range []string{"p", "i"} {
			if action == "i" && page == 2 {
				continue // the third result
			}
			h.onGridCallback(context.Background(), &tg.CallbackQuery{
				ID: "odd", From: tg.User{ID: 7}, Message: &tg.Message{MessageID: 10, Chat: tg.Chat{ID: 42}},
			}, "tok", action, page)
			if call := <-calls; call.method != "answerCallbackQuery" {
				t.Errorf("%s %d: %s", action, page, call.method)
			}
		}
	}
	expectNoCall(t, calls)
	if text := logs.String(); text != "" {
		t.Errorf("logged %s", text)
	}
}

func TestPickSendsTheBestPictureThereIs(t *testing.T) {
	const tooBig = "Bad Request: PHOTO_INVALID_DIMENSIONS"
	missing := func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }
	refuse := func(kinds ...string) func(string) (int, string) {
		return func(photo string) (int, string) {
			if slices.Contains(kinds, photo) {
				return http.StatusBadRequest, tooBig
			}
			return http.StatusOK, ""
		}
	}
	for _, tt := range []struct {
		name     string
		change   func(r *search.MediaResult)
		serve    map[string]func(w http.ResponseWriter) // by path, a picture otherwise
		telegram func(photo string) (int, string)
		want     []string // the pictures handed to Telegram, in order
		failed   bool
	}{
		{name: "original", want: []string{"original"}},
		{name: "no original", change: func(r *search.MediaResult) { r.OriginalURL = "" }, want: []string{"media"}},
		{name: "dead original", serve: map[string]func(http.ResponseWriter){"original": missing}, want: []string{"media"}},
		{name: "only the thumbnail lives", serve: map[string]func(http.ResponseWriter){"original": missing, "media": missing}, want: []string{"thumb"}},
		{
			name:   "original Telegram has no room for",
			change: func(r *search.MediaResult) { r.OriginalWidth, r.OriginalHeight = 9000, 6000 },
			want:   []string{"media"},
		},
		{
			name: "original over the size limit",
			serve: map[string]func(http.ResponseWriter){"original": func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", fmt.Sprint(maxPhotoBytes+1))
				w.WriteHeader(http.StatusOK)
			}},
			want: []string{"media"},
		},
		{
			name: "original that is no picture",
			serve: map[string]func(http.ResponseWriter){"original": func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write([]byte("<html>hotlinking is not allowed</html>"))
			}},
			want: []string{"media"},
		},
		{name: "original refused by Telegram", telegram: refuse("original"), want: []string{"original", "media"}},
		{name: "everything refused", telegram: refuse("original", "media", "thumb"), want: []string{"original", "media", "thumb"}, failed: true},
		{
			name:     "the same picture everywhere",
			change:   func(r *search.MediaResult) { r.OriginalURL, r.ThumbURL = r.MediaURL, r.MediaURL },
			telegram: refuse("media"), want: []string{"media"}, failed: true,
		},
		{
			// The photo may have arrived: a second one would be a duplicate.
			name:     "no word from Telegram",
			telegram: func(string) (int, string) { return http.StatusBadGateway, "Bad Gateway" },
			want:     []string{"original"}, failed: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			picture := string(testJPEG(t))
			covers := newCoverServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				kind := strings.Split(r.URL.Path, "/")[1]
				if serve := tt.serve[kind]; serve != nil {
					serve(w)
					return true
				}
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write([]byte(picture + kind)) // decoders stop at the end marker
				return true
			})
			var sent []string
			var text string
			api := telegramReplyServer(t, func(method string, fields map[string]string) (int, string) {
				switch method {
				case "sendPhoto":
					kind := strings.TrimPrefix(fields["file:photo"], picture)
					sent = append(sent, kind)
					if tt.telegram != nil {
						return tt.telegram(kind)
					}
				case "sendMessage":
					text = fields["text"]
				}
				return http.StatusOK, ""
			})
			defer api.Close()
			h := &Handlers{api: newTestClient(t, api.URL), media: loopbackMedia(), log: discardLogger()}
			results := covers.images(1)
			if tt.change != nil {
				tt.change(&results[0])
			}
			h.sendGridPick(context.Background(), 42, 0, newGridSession(context.Background(), results, "en"), 0, &tg.User{ID: 7})

			if !slices.Equal(sent, tt.want) {
				t.Errorf("sent %v, want %v", sent, tt.want)
			}
			if failed := text == i18n.T("en", "load.failed"); failed != tt.failed {
				t.Errorf("told the user it failed: %v, want %v", failed, tt.failed)
			}
		})
	}
}

// A host that accepts the connection and then says nothing is the worst case.
// Its preview is downloaded by then and has to leave as soon as the time of the
// original is up.
func TestSilentOriginalCostsOnlyItsShareOfTheDeadline(t *testing.T) {
	covers := newCoverServer(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.HasPrefix(r.URL.Path, "/original/") {
			return false
		}
		<-r.Context().Done()
		return true
	})
	h, calls := newGridHandlers(t)
	start := time.Now()
	h.sendGridPick(context.Background(), 42, 0, newGridSession(context.Background(), covers.images(1), "en"), 0, &tg.User{ID: 7})
	took := time.Since(start)
	if fields := receiveTelegramCall(t, calls, "sendPhoto"); fields["file:photo"] == "" {
		t.Fatal("no preview was sent")
	}
	if took < originalDeadline || took > originalDeadline+2*time.Second {
		t.Errorf("the preview left after %v, want about %v", took, originalDeadline)
	}
	if n := covers.count("/media/0"); n != 1 {
		t.Errorf("the preview was downloaded %d times", n)
	}
}

// A chat action is a courtesy. Telegram answering it slowly used to delay the
// search, the render and the pick by as much.
func TestGridDoesNotWaitForTheChatAction(t *testing.T) {
	covers := newCoverServer(t, nil)
	release := make(chan struct{})
	h, _ := newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{Results: covers.images(3)}, nil
	})})
	photo := make(chan struct{}, 1)
	api := telegramTestServer(t, func(method string, _ map[string]string) {
		switch method {
		case "sendChatAction":
			<-release
		case "sendPhoto":
			photo <- struct{}{}
		}
	})
	defer api.Close()
	defer close(release)
	h.api = newTestClient(t, api.URL)
	go h.runGridSearch(context.Background(), 42, 0, &tg.User{ID: 7}, "cats", "dm")
	select {
	case <-photo:
	case <-time.After(3 * time.Second):
		t.Fatal("the grid waits for the chat action")
	}
}

func TestARefusedGridIsReported(t *testing.T) {
	covers := newCoverServer(t, nil)
	h, _ := newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{Results: covers.images(3)}, nil
	})})
	var text string
	api := telegramReplyServer(t, func(method string, fields map[string]string) (int, string) {
		switch method {
		case "sendPhoto":
			return http.StatusBadRequest, "Bad Request: not enough rights to send photos to the chat"
		case "sendMessage":
			text = fields["text"]
		}
		return http.StatusOK, ""
	})
	defer api.Close()
	h.api = newTestClient(t, api.URL)
	h.runGridSearch(context.Background(), 42, 0, &tg.User{ID: 7}, "cats", "dm")
	if text != i18n.T("en", "load.failed") {
		t.Errorf("reply = %q", text)
	}
	if h.grids.Len() != 0 {
		t.Error("a grid nobody can see was kept")
	}
}

// Telegram refuses a message over 4096 characters, so a pasted wall of text that
// found nothing used to get no reply.
func TestNothingFoundFitsAMessageWhateverWasTyped(t *testing.T) {
	h, calls := newGridHandlers(t)
	h.runGridSearch(context.Background(), 42, 0, &tg.User{ID: 7}, strings.Repeat("<щ&", 1300), "dm")
	text := receiveTelegramCall(t, calls, "sendMessage")["text"]
	if n := len([]rune(text)); n == 0 || n > 1500 {
		t.Fatalf("reply has %d characters", n)
	}
}

// deadlines records how long each call to Telegram was given.
type deadlines struct {
	mu    sync.Mutex
	given map[string]time.Duration
}

func (d *deadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	if deadline, ok := r.Context().Deadline(); ok {
		d.mu.Lock()
		d.given[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] = time.Until(deadline)
		d.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(r)
}

// cmd/bot gives calls with a file ten minutes, which a large video needs. A
// photo that hung used to hold its worker, and the user, for as long.
func TestPhotosHaveATimeLimitOfTheirOwn(t *testing.T) {
	covers := newCoverServer(t, nil)
	h, _ := newGridHandlers(t)
	api := telegramTestServer(t, func(string, map[string]string) {})
	defer api.Close()
	seen := &deadlines{given: make(map[string]time.Duration)}
	h.api = tg.New(testToken, tg.WithAPIBase(api.URL), tg.WithUploadTimeout(10*time.Minute), tg.WithHTTPClient(&http.Client{Transport: seen}))
	check := func(step, method string) {
		t.Helper()
		seen.mu.Lock()
		defer seen.mu.Unlock()
		if given := seen.given[method]; given <= 0 || given > 30*time.Second {
			t.Errorf("%s: %s may take %v, want at most 30s", step, method, given)
		}
		delete(seen.given, method)
	}

	sess := newGridSession(context.Background(), covers.images(gridPageSize+1), "en")
	h.grids.Add("tok", sess)
	h.sendGrid(context.Background(), 42, 0, "tok", sess)
	check("first page", "sendPhoto")
	h.editGridPage(context.Background(), 42, 10, 0, "tok", sess, 1)
	check("next page", "editMessageMedia")
	h.sendGridPick(context.Background(), 42, 0, sess, 0, &tg.User{ID: 7})
	check("picked image", "sendPhoto")
	video := search.MediaResult{Category: search.CatVideo, ThumbURL: covers.URL + "/cover", PageURL: "https://video.example.com/1"}
	h.sendGridPick(context.Background(), 42, 0, newGridSession(context.Background(), []search.MediaResult{video}, "en"), 0, &tg.User{ID: 7})
	check("video card", "sendPhoto")
}
