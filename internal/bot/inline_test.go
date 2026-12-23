package bot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/search"
)

// logBuffer collects JSON log lines; background work may write to it too.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

// lines returns the logged records with this message.
func (b *logBuffer) lines(t *testing.T, message string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(b.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if record["msg"] == message {
			out = append(out, record)
		}
	}
	return out
}

func videoResults(n int) []search.MediaResult {
	out := make([]search.MediaResult, n)
	for i := range out {
		out[i] = search.MediaResult{
			ID: fmt.Sprintf("video-%d", i), Category: search.CatVideo, Title: "Video",
			ThumbURL: "https://media.example.com/cover.jpg", PageURL: fmt.Sprintf("https://video.example.com/%d", i),
		}
	}
	return out
}

type aheadBackend struct {
	backendFunc
	ahead func(search.PageRequest)
}

func (b aheadBackend) SearchAhead(req search.PageRequest) { b.ahead(req) }

func TestInlineSearchesAheadOnlyForAFirstPage(t *testing.T) {
	var ahead, searched []search.PageRequest
	aheadCalled := make(chan struct{}, 1)
	backend := aheadBackend{
		ahead: func(req search.PageRequest) {
			ahead = append(ahead, req)
			aheadCalled <- struct{}{}
		},
		backendFunc: func(_ context.Context, req search.PageRequest) (search.Page, error) {
			if req.Query != "" && req.Offset == "" && !req.WaitAll {
				select {
				case <-aheadCalled:
				case <-time.After(2 * time.Second):
					t.Error("the ahead search waited for the real one")
				}
			}
			searched = append(searched, req)
			return search.Page{}, nil
		},
	}
	h, _ := newSearchTestHandlers(t, Options{Backend: backend})
	user := tg.User{ID: 42, LanguageCode: "pl"}
	h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "1", Query: "i: cat", From: user})
	if len(ahead) != 1 || !reflect.DeepEqual(ahead, searched) {
		t.Fatalf("ahead = %+v, searched = %+v; want the same single request", ahead, searched)
	}
	h.onInline(context.Background(), 2, &tg.InlineQuery{ID: "2", Query: "i: cat", Offset: "more", From: user})
	h.onInline(context.Background(), 3, &tg.InlineQuery{ID: "3", Query: "i:", From: user})
	h.runGridSearch(context.Background(), 42, 0, &user, "cat", "dm")
	if len(ahead) != 1 {
		t.Fatalf("searched ahead for a continuation, an empty query or a grid: %+v", ahead[1:])
	}
	if len(searched) != 4 {
		t.Fatalf("backend saw %d requests, want 4", len(searched))
	}
}

func TestInlineLogSeparatesWhereTheTimeWent(t *testing.T) {
	var logs logBuffer
	db := newFakePostgres(t, func(string) ([]string, error) {
		time.Sleep(60 * time.Millisecond)
		return []string{"1"}, nil
	})
	h, calls := newSearchTestHandlers(t, Options{
		Logger: logs.logger(), Vido: db.bridge(t), VidoBotUsername: "vidobot",
		Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
			time.Sleep(120 * time.Millisecond)
			dropped := search.MediaResult{ID: "bad", Category: search.CatImage, MediaURL: "http://x"}
			return search.Page{Results: append(videoResults(1), dropped), Ahead: true}, nil
		}),
	})
	h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "1", Query: "private words", From: tg.User{ID: 42}})
	if answer := receiveTelegramCall(t, calls, "answerInlineQuery"); !strings.Contains(answer["results"], "https://t.me/vidobot?start=ia_") {
		t.Fatalf("card has no download link: %s", answer["results"])
	}
	lines := logs.lines(t, "inline")
	if len(lines) != 1 {
		t.Fatalf("inline log lines = %v", lines)
	}
	line := lines[0]
	number := func(key string) float64 {
		value, ok := line[key].(float64)
		if !ok {
			t.Fatalf("log line has no %s: %v", key, line)
		}
		return value
	}
	if line["ahead"] != true || line["continuation"] != false || number("results") != 1 || number("dropped") != 1 {
		t.Errorf("inline log = %v", line)
	}
	if number("search_ms") < 120 || number("links_ms") < 60 || number("ms") < number("search_ms")+number("links_ms") || number("answer_ms") > number("ms") {
		t.Errorf("inline timings = %v", line)
	}
	if strings.Contains(logs.String(), "private") {
		t.Error("the query was logged")
	}
}

func TestInlineLogNamesAFailureWithoutQuotingIt(t *testing.T) {
	for want, failure := range map[string]error{
		"expired":     fmt.Errorf("private words: %w", search.ErrExpiredCursor),
		"cursor":      search.ErrInvalidCursor,
		"busy":        search.ErrBusy,
		"unavailable": search.ErrUnavailable,
		"timeout":     context.DeadlineExceeded,
		"unknown":     errors.New("private words"),
	} {
		var logs logBuffer
		h, _ := newSearchTestHandlers(t, Options{Logger: logs.logger(), Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
			return search.Page{}, failure
		})})
		h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "1", Query: "private words", From: tg.User{ID: 42}})
		lines := logs.lines(t, "inline")
		if len(lines) != 1 || lines[0]["failed"] != want || strings.Contains(logs.String(), "private") {
			t.Errorf("failure %q logged as %s", want, logs.String())
		}
	}
}

func TestInlineVidoFailuresShareOneWarning(t *testing.T) {
	var logs logBuffer
	db := newFakePostgres(t, func(string) ([]string, error) { return nil, errors.New("core is down") })
	h, calls := newSearchTestHandlers(t, Options{
		Logger: logs.logger(), Vido: db.bridge(t), VidoBotUsername: "vidobot",
		Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
			return search.Page{Results: videoResults(12)}, nil
		}),
	})
	h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "1", Query: "cats", From: tg.User{ID: 42}})
	if cards := inlineResults(t, receiveTelegramCall(t, calls, "answerInlineQuery")); len(cards) != 12 {
		t.Fatalf("answered %d cards without links, want all 12", len(cards))
	}
	lines := logs.lines(t, "vido inline links unavailable")
	if len(lines) != 1 || lines[0]["failed"] != 12.0 || lines[0]["wanted"] != 12.0 {
		t.Fatalf("vido warnings = %s", logs.String())
	}
}

// Typing on while the links are being made, or while the answer is on its way,
// is normal: the handler has to go at once and leave nothing in the log.
// One commit for a page instead of one for each video. The tokens come back in
// the order of the intents, and a link on the wrong card would download another
// video.
func TestInlineLinksAreMintedTogether(t *testing.T) {
	const create = "create_download_intent"
	for _, refused := range []int{-1, 3} {
		var logs logBuffer
		db := newFakePostgres(t, func(sql string) ([]string, error) {
			if strings.Contains(sql, fmt.Sprintf("'https://video.example.com/%d'", refused)) {
				return nil, errors.New("intent refused")
			}
			return []string{"1"}, nil
		})
		h, calls := newSearchTestHandlers(t, Options{
			Logger: logs.logger(), Vido: db.bridge(t), VidoBotUsername: "vidobot",
			Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
				image := search.MediaResult{ID: "image", Category: search.CatImage, MediaURL: "https://media.example.com/a.jpg", ThumbURL: "https://media.example.com/a.jpg"}
				return search.Page{Results: append([]search.MediaResult{image}, videoResults(12)...)}, nil
			}),
		})
		h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "1", Query: "cats", From: tg.User{ID: 42}})
		answer := receiveTelegramCall(t, calls, "answerInlineQuery")
		if refused < 0 && db.roundTrips(create) != 1 {
			t.Errorf("12 links took %d round trips", db.roundTrips(create))
		}
		for i, card := range inlineResults(t, answer)[1:] {
			encoded, _ := json.Marshal(card["reply_markup"])
			_, rest, found := strings.Cut(string(encoded), "?start=ia_")
			if found != (i != refused) {
				t.Errorf("refused %d: card %d has a link: %v", refused, i, found)
			}
			if !found {
				continue
			}
			token, _, _ := strings.Cut(rest, `"`)
			minted := db.find(fmt.Sprintf("%x", sha256.Sum256([]byte(token))))
			if !strings.Contains(minted, fmt.Sprintf("'https://video.example.com/%d'", i)) {
				t.Errorf("card %d got the link of another video: %s", i, minted)
			}
		}
		warnings := logs.lines(t, "vido inline links unavailable")
		if refused < 0 && len(warnings) != 0 || refused >= 0 && (len(warnings) != 1 || warnings[0]["failed"] != 1.0 || warnings[0]["wanted"] != 12.0) {
			t.Errorf("refused %d: warnings = %v", refused, warnings)
		}
	}
}

func TestAbandonedInlineHandlerLeavesQuietlyAndAtOnce(t *testing.T) {
	for _, stage := range []string{"language", "links"} {
		t.Run(stage, func(t *testing.T) {
			var logs logBuffer
			hanging := make(chan struct{}, 64)
			db := newFakePostgres(t, func(sql string) ([]string, error) {
				hanging <- struct{}{}
				return nil, errHang
			})
			o := Options{Logger: logs.logger(), VidoBotUsername: "vidobot", Backend: backendFunc(func(_ context.Context, req search.PageRequest) (search.Page, error) {
				if req.Query == "new" {
					return search.Page{}, nil
				}
				return search.Page{Results: videoResults(12)}, nil
			})}
			if stage == "language" {
				o.Core = db.core(t)
			} else {
				o.Vido = db.bridge(t)
			}
			h, calls := newSearchTestHandlers(t, o)
			left := make(chan struct{})
			go func() {
				defer close(left)
				h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "old", Query: "old", From: tg.User{ID: 42}})
			}()
			<-hanging
			h.deb.supersede(42, 2, false)
			select {
			case <-left:
			case <-time.After(time.Second):
				t.Fatal("the abandoned handler kept its worker")
			}
			if logs.String() != "" {
				t.Errorf("an abandoned handler logged %s", logs.String())
			}
			expectNoCall(t, calls)
		})
	}
}

func expectNoCall(t *testing.T, calls <-chan telegramCall) {
	t.Helper()
	select {
	case call := <-calls:
		t.Fatalf("unexpected Telegram %s: %v", call.method, call.fields)
	case <-time.After(50 * time.Millisecond):
	}
}
