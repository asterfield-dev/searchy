package bot

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/core"
	"searchy/internal/search"
	"searchy/internal/search/stream"
)

// The picker still shows "cat" when the user types on, and a last scroll of
// that list arrives after the new query. The debouncer lets both live on purpose.
func TestScrollOfTheOldListLeavesTheNewSearchAlone(t *testing.T) {
	release := make(chan struct{})
	waiting := make(chan struct{}, 1)
	engine := stream.New(stream.Options{
		FirstPageWait: 10 * time.Millisecond, NativeTimeout: 5 * time.Second, Timeout: 6 * time.Second, Logger: discardLogger(),
		Sources: []search.Source{inlineLeaseSource{name: "s", fn: func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
			if r.Query == "cats" {
				waiting <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return search.SourcePage{}, ctx.Err()
				}
			}
			results := make([]search.MediaResult, 48)
			for i := range results {
				url := fmt.Sprintf("https://media.example.com/%s-%d.jpg", r.Query, i)
				results[i] = search.MediaResult{ID: fmt.Sprintf("%s-%d", r.Query, i), Category: search.CatImage, MediaURL: url, ThumbURL: url}
			}
			return search.SourcePage{Results: results}, nil
		}}},
	})
	t.Cleanup(engine.Close)
	h, calls := newSearchTestHandlers(t, Options{Backend: engine})
	from := tg.User{ID: 7, LanguageCode: "en"}

	h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "first", Query: "cat", From: from})
	offset := receiveTelegramCall(t, calls, "answerInlineQuery")["next_offset"]
	if offset == "" {
		t.Fatal("no second page")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.onInline(context.Background(), 2, &tg.InlineQuery{ID: "newest", Query: "cats", From: from})
	}()
	<-waiting
	h.onInline(context.Background(), 3, &tg.InlineQuery{ID: "scroll", Query: "cat", Offset: offset, From: from})
	if id := receiveTelegramCall(t, calls, "answerInlineQuery")["inline_query_id"]; id != "scroll" {
		t.Fatalf("answered %q", id)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	<-done
	select {
	case call := <-calls:
		if call.fields["inline_query_id"] != "newest" {
			t.Fatalf("unexpected %v", call)
		}
	default:
		t.Fatal("the newest query got no answer at all")
	}
}

// Two different messages from one person in one chat, a moment apart. Both
// were sent on purpose, so both need a reply of some kind.
func TestEveryChatMessageGetsAReply(t *testing.T) {
	covers := newCoverServer(t, nil)
	release := make(chan struct{})
	started := make(chan string, 8)
	engine := stream.New(stream.Options{
		FirstPageWait: 10 * time.Millisecond, NativeTimeout: 5 * time.Second, Timeout: 6 * time.Second, Logger: discardLogger(),
		Sources: []search.Source{inlineLeaseSource{name: "s", fn: func(ctx context.Context, r search.SourceRequest) (search.SourcePage, error) {
			started <- r.Query
			select {
			case <-release:
			case <-ctx.Done():
				return search.SourcePage{}, ctx.Err()
			}
			results := covers.images(3)
			for i := range results {
				results[i].ID = r.Query + results[i].ID
				results[i].MediaURL += "?" + r.Query
			}
			return search.SourcePage{Results: results}, nil
		}}},
	})
	t.Cleanup(engine.Close)
	h, calls := newSearchTestHandlers(t, Options{Backend: engine})
	private := tg.Chat{ID: 42, Type: tg.ChatPrivate}
	done := make(chan struct{}, 2)
	send := func(text string) {
		go func() {
			h.Route(context.Background(), message(text, private))
			done <- struct{}{}
		}()
		if got := <-started; got != text {
			t.Fatalf("started %q", got)
		}
	}
	send("cats")
	send("dogs")
	close(release)
	<-done
	<-done
	replies := 0
	for len(calls) > 0 {
		if c := <-calls; c.method == "sendPhoto" || c.method == "sendMessage" {
			replies++
		}
	}
	if replies != 2 {
		t.Fatalf("%d replies to 2 messages", replies)
	}
}

// Without core the picked language lives in the cache alone, so the cache
// must not forget it. The time is read off the cache: its cleanup goroutine
// never ends, which a synctest bubble does not allow.
func TestPickedLanguageWithoutCoreIsKept(t *testing.T) {
	h := NewHandlers(Options{Logger: discardLogger()})
	h.setLanguage(42, "uk", core.SourceManual)
	ttl := time.Duration(reflect.ValueOf(h.langCache).Elem().FieldByName("ttl").Int())
	if ttl > 0 && ttl < 24*time.Hour {
		t.Errorf("no core to ask again, and the picked language is dropped after %v", ttl)
	}
}

// A page warmed while one cover hangs gets the whole deadline, because nobody
// waits for it. The first viewer sees it, the second visit tries the cover again.
func TestIncompleteWarmedPageServesItsFirstViewer(t *testing.T) {
	t.Parallel() // waits for the whole cover deadline
	covers := newCoverServer(t, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/tile/13" {
			return false
		}
		<-r.Context().Done()
		return true
	})
	h, _ := newGridHandlers(t)
	sess := newGridSession(context.Background(), covers.images(20), "en")
	h.warmPage(sess, 1)
	<-h.openPage(sess, 1).done
	before := covers.total()
	h.awaitPage(context.Background(), sess, 1)
	if covers.total() != before {
		t.Error("the page rendered ahead was thrown away")
	}
	h.awaitPage(context.Background(), sess, 1)
	if covers.total() == before {
		t.Error("the missing cover was never asked for again")
	}
}
