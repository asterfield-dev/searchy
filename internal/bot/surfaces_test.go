package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"
	lru "github.com/hashicorp/golang-lru/v2/expirable"

	"searchy/internal/i18n"
	"searchy/internal/search"
)

func TestParseCommand(t *testing.T) {
	for _, tt := range []struct {
		text, cmd, arg string
		forUs          bool
	}{
		{"/start", "start", "", true},
		{"/search cats and dogs", "search", "cats and dogs", true},
		{"/SEARCH@MyBot x", "search", "x", true},
		{"/search@otherbot x", "search", "x", false},
		{"/starting", "starting", "", true}, // the whole name counts, not a prefix
		{"/cmd\targ1  arg2", "cmd", "arg1  arg2", true},
		{"/cmd\n", "cmd", "", true},
	} {
		if cmd, arg, forUs := parseCommand(tt.text, "mybot"); cmd != tt.cmd || arg != tt.arg || forUs != tt.forUs {
			t.Errorf("parseCommand(%q) = %q, %q, %v", tt.text, cmd, arg, forUs)
		}
	}
}

func TestCategoryStr(t *testing.T) {
	for want, cats := range map[string][]search.Category{
		"": nil, "images": {search.CatImage}, "videos": {search.CatVideo}, "mixed": {search.CatImage, search.CatVideo},
	} {
		if got := categoryStr(cats); got != want {
			t.Errorf("categoryStr(%v) = %q, want %q", cats, got, want)
		}
	}
}

func TestKyivFmtFollowsSummerTime(t *testing.T) {
	for want, at := range map[string]time.Time{
		"00:00 16.01.2026": time.Date(2026, 1, 15, 22, 0, 0, 0, time.UTC),
		"00:30 16.06.2026": time.Date(2026, 6, 15, 21, 30, 0, 0, time.UTC),
	} {
		if got := kyivFmt(at); got != want {
			t.Errorf("kyivFmt(%v) = %q, want %q", at, got, want)
		}
	}
}

func TestStartKeepsTheFirstLanguage(t *testing.T) {
	h, _ := newGridHandlers(t)
	user := &tg.User{ID: 77, LanguageCode: "uk-UA"}
	if got := h.onStart(context.Background(), user); got != "uk" {
		t.Fatalf("onStart = %q, want uk", got)
	}
	user.LanguageCode = "en"
	if got := h.onStart(context.Background(), user); got != "uk" {
		t.Fatalf("second onStart = %q, want uk", got)
	}
	if got := h.onStart(context.Background(), nil); got != i18n.DefaultLang {
		t.Fatalf("onStart without a user = %q", got)
	}
}

func message(text string, chat tg.Chat) *tg.Update {
	return &tg.Update{Message: &tg.Message{Text: text, Chat: chat, From: &tg.User{ID: 42, LanguageCode: "en"}}}
}

func TestMessagesThatAreNotForTheBotAreIgnored(t *testing.T) {
	h, calls := newSearchTestHandlers(t, Options{BotUsername: "mybot", Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		t.Error("searched")
		return search.Page{}, nil
	})})
	private, group := tg.Chat{ID: 1, Type: tg.ChatPrivate}, tg.Chat{ID: -100, Type: tg.ChatSupergroup}
	h.Route(context.Background(), &tg.Update{Message: &tg.Message{Text: "no sender", Chat: private}})
	for _, update := range []*tg.Update{
		message("no chat", tg.Chat{}), message("  ", private), message("chatter", group),
		message("/frobnicate", group), message("/search@otherbot cats", group),
	} {
		h.Route(context.Background(), update)
	}
	expectNoCall(t, calls)
}

// Every answer belongs in the topic of the question. Panels used to land in
// General. A reply chain in an ordinary supergroup carries a thread id as well,
// and Telegram refuses messages addressed to it.
func TestAnswersStayInTheTopicTheyWereAskedIn(t *testing.T) {
	h, calls := newSearchTestHandlers(t, Options{BotUsername: "mybot", Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{}, nil
	})})
	for _, command := range []string{"/start", "/help", "/stats", "/about", "/search", "/search cats"} {
		for _, topic := range []bool{true, false} {
			update := message(command, tg.Chat{ID: -100, Type: tg.ChatSupergroup})
			update.Message.MessageThreadID, update.Message.IsTopicMessage = 7, topic
			h.Route(context.Background(), update)
			fields := receiveTelegramCall(t, calls, "sendMessage")
			if fields["text"] == "" || fields["reply_markup"] == "" {
				t.Errorf("%s: incomplete answer %v", command, fields)
			}
			if inTopic := fields["message_thread_id"] == "7"; inTopic != topic {
				t.Errorf("%s: message_thread_id %q, topic %v", command, fields["message_thread_id"], topic)
			}
		}
	}
	h.Route(context.Background(), message("/frobnicate", tg.Chat{ID: 1, Type: tg.ChatPrivate}))
	if text := receiveTelegramCall(t, calls, "sendMessage")["text"]; text != i18n.T("en", "cmd.unknown") {
		t.Errorf("unknown command: %q", text)
	}
}

func TestMenuCallbacks(t *testing.T) {
	h, calls := newGridHandlers(t)
	press := func(data string, from int64, withMessage bool) {
		cq := &tg.CallbackQuery{ID: "cb", Data: data, From: tg.User{ID: from, LanguageCode: "en"}}
		if withMessage {
			cq.Message = &tg.Message{MessageID: 10, Chat: tg.Chat{ID: 42, Type: tg.ChatPrivate}}
		}
		h.onCallback(context.Background(), cq)
	}
	for _, tt := range []struct {
		data    string
		from    int64
		message bool
		first   string // the call besides the answer, if any
		text    string
		alert   bool
	}{
		{data: "m:42:home", from: 42, message: true, first: "editMessageText"},
		{data: "m:42:statsp", from: 42, message: true, first: "editMessageText"},
		{data: "m:42:help", from: 42, message: true, first: "editMessageText"},
		{data: "m:42:close", from: 42, message: true, first: "deleteMessage"},
		{data: "m:42:lfollow", from: 42, message: true, first: "editMessageText", text: "English"},
		{data: "m:42:home", from: 7, message: true, text: i18n.T("en", "menu.notyours"), alert: true},
		{data: "m:42:home", from: 42}, // the message is too old for Telegram to name it
		{data: "m:42:l|xx", from: 42, message: true},
		{data: "zz:whatever", from: 42, message: true},
		{data: "g:gone:p:0", from: 42, message: true, text: i18n.T("en", "grid.expired"), alert: true},
		{data: "g:gone:x:0", from: 42, message: true, first: "deleteMessage"},
		{data: "g:gone:x:0", from: 42},
		{data: "vd:" + strings.Repeat("a", 32), from: 42, message: true, text: i18n.T("en", "download.unavailable"), alert: true},
	} {
		press(tt.data, tt.from, tt.message)
		if tt.first != "" {
			if call := <-calls; call.method != tt.first {
				t.Errorf("%s: %s, want %s", tt.data, call.method, tt.first)
			}
		}
		call := <-calls
		if call.method != "answerCallbackQuery" || !strings.Contains(call.fields["text"], tt.text) || (call.fields["show_alert"] == "true") != tt.alert {
			t.Errorf("%s from %d: %+v", tt.data, tt.from, call)
		}
		expectNoCall(t, calls)
	}
}

// The prompt and the error cards can be sent like any result. They are the bot's
// own words, and used to be counted as sent pictures.
func TestOnlyFoundMediaCountsAsAPick(t *testing.T) {
	postgres := newFakePostgres(t, func(string) ([]string, error) { return nil, nil })
	h := &Handlers{store: openTestStore(t, postgres), resultMeta: lru.NewLRU[string, resultMeta](8, nil, 0)}
	picks := func() int { return postgres.count("INSERT INTO selections") }
	notices := append(promptResult("en", "mybot"), emptyResult("en", "cats")...)
	for _, err := range []error{search.ErrBusy, search.ErrExpiredCursor, search.ErrInvalidCursor, context.DeadlineExceeded} {
		notices = append(notices, searchErrorResult("en", err)...)
	}
	for _, notice := range notices {
		h.onChosen(&tg.ChosenInlineResult{ResultID: notice.(tg.InlineQueryResultArticle).ID, From: tg.User{ID: 7}})
	}
	h.onChosen(&tg.ChosenInlineResult{ResultID: "found", Query: "secret", From: tg.User{ID: 7}})
	eventually(t, "the pick to be recorded", func() bool { return picks() >= 1 })
	time.Sleep(20 * time.Millisecond) // the notices were chosen first
	if n := picks(); n != 1 {
		t.Errorf("%d picks recorded, want 1", n)
	}
	if postgres.count("secret") != 0 {
		t.Error("the query reached the database")
	}
	(&Handlers{}).onChosen(&tg.ChosenInlineResult{ResultID: "found", From: tg.User{ID: 7}}) // no store, no panic
}

func TestGridCallbackData(t *testing.T) {
	for _, action := range []string{"p", "i", "x"} {
		if tok, got, arg, ok := parseGridCB(gcb("tok123", action, 7)); !ok || tok != "tok123" || got != action || arg != 7 {
			t.Errorf("round trip of %q = %q, %q, %d, %v", action, tok, got, arg, ok)
		}
	}
	for _, bad := range []string{"", "g:tok:p", "x:tok:p:1", "g:tok:p:abc", "g:tok:p:1:extra"} {
		if _, _, _, ok := parseGridCB(bad); ok {
			t.Errorf("parseGridCB(%q) accepted it", bad)
		}
	}
	seen := map[string]bool{}
	for range 100 {
		tok := newToken()
		if len(tok) != 8 || strings.ContainsAny(tok, ":+/=") || seen[tok] {
			t.Fatalf("token %q", tok)
		}
		seen[tok] = true
	}
}

func TestGridKeyboardLayout(t *testing.T) {
	for _, tt := range []struct {
		page, total int
		want        string // the callbacks, a space between buttons and a slash between rows
	}{
		{0, 7, "i0 i1 i2 i3 i4 / i5 i6 / x0"},
		{0, 11, "i0 i1 i2 i3 i4 / i5 i6 i7 i8 i9 / p1 / x0"},
		{1, 25, "i10 i11 i12 i13 i14 / i15 i16 i17 i18 i19 / p0 p2 / x0"},
		{2, 25, "i20 i21 i22 i23 i24 / p1 / x0"},
	} {
		var rows []string
		for _, row := range gridKeyboard("en", "tok", tt.page, tt.total).InlineKeyboard {
			var buttons []string
			for _, button := range row {
				buttons = append(buttons, strings.Replace(strings.TrimPrefix(button.CallbackData, "g:tok:"), ":", "", 1))
			}
			rows = append(rows, strings.Join(buttons, " "))
		}
		if got := strings.Join(rows, " / "); got != tt.want {
			t.Errorf("page %d of %d results:\n got %s\nwant %s", tt.page, tt.total, got, tt.want)
		}
	}
	if caption := gridCaption("en", 2, 25); !strings.Contains(caption, "3/3") {
		t.Errorf("caption of the last page = %q", caption)
	}
}

func TestVideoButtonsLayout(t *testing.T) {
	const page = "https://youtube.com/watch?v=x"
	for _, tt := range []struct {
		page     string
		download downloadButton
		want     []string
	}{
		{page, downloadButton{URL: "https://t.me/vidobot?start=ia_x"}, []string{page, "https://t.me/vidobot?start=ia_x"}},
		{page, downloadButton{}, []string{page}},
		{"", downloadButton{CallbackData: "vd:token"}, []string{"vd:token"}},
		{"", downloadButton{}, nil},
	} {
		var got []string
		for _, row := range videoButtons(search.MediaResult{PageURL: tt.page}, "en", tt.download).InlineKeyboard {
			got = append(got, row[0].URL+row[0].CallbackData)
		}
		if strings.Join(got, " ") != strings.Join(tt.want, " ") {
			t.Errorf("buttons = %v, want %v", got, tt.want)
		}
	}
}
