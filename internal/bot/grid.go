package bot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"image"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/i18n"
	"searchy/internal/search"
)

// The DM/group search surface renders results as a single numbered grid image
// (one upload, not a flood of photos), with inline buttons to page through 10 at
// a time and to pull any single item full. Pagination is purely local over a
// fetched pool — the query text is NEVER retained (privacy): a session holds the
// already-normalized results (media URLs), not what was typed.

const (
	gridPageSize = 10
	gridPrefix   = "g"

	// maxEchoedQuery keeps "nothing found for ..." under Telegram's limit for a
	// message, which a pasted wall of text would exceed.
	maxEchoedQuery = 200

	// pickDeadline bounds the downloads behind one picked item, all of them
	// together. originalDeadline is the part an unchecked original may use.
	//
	// The previews are downloaded alongside, so when the original's time is up
	// one of them goes out at once: a dead host costs four seconds, not eight.
	// Four seconds carry five megabytes at 10 Mbit/s, which is most originals. A
	// host slower than that leaves the user looking at nothing for a gain they
	// may not notice. The rest is for the preview of a slow connection.
	pickDeadline     = 8 * time.Second
	originalDeadline = 4 * time.Second
	// photoSendTimeout bounds one photo on its way to Telegram, the wait of a
	// rate limit included. The client's own limit for a call with a file is ten
	// minutes, meant for videos: a photo that takes that long has failed, and
	// somebody is looking at the chat.
	photoSendTimeout = 30 * time.Second
	// bindTimeout bounds tying a download button to the message that carries it.
	bindTimeout = 5 * time.Second
)

// newToken returns a short, URL-safe id for a grid session (used in callback
// data, so it must stay well under Telegram's 64-byte limit).
func newToken() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to a time-derived token; collisions are harmless (worst case a
		// stale session is reused and the user just re-searches).
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// gcb / parseGridCB encode grid callbacks as "g:<token>:<action>:<arg>" where
// action ∈ {p (page), i (item index), x (close)}. The token is base64url, which
// never contains ':', so a 4-way split is safe.
func gcb(tok, action string, arg int) string {
	return gridPrefix + ":" + tok + ":" + action + ":" + strconv.Itoa(arg)
}

func parseGridCB(data string) (tok, action string, arg int, ok bool) {
	p := strings.Split(data, ":")
	if len(p) != 4 || p[0] != gridPrefix {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(p[3])
	if err != nil {
		return "", "", 0, false
	}
	return p[1], p[2], n, true
}

// runGridSearch performs a search and posts the first page as a grid. Works in
// both DM and groups; `source` is "dm" or "group" for analytics only. threadID
// is the forum topic the request came from (0 outside topic groups), so replies
// land in the right place.
func (h *Handlers) runGridSearch(ctx context.Context, chatID int64, threadID int, user *tg.User, raw, source string) {
	lang := h.langResolve(ctx, user)
	cats, q := parseQuery(raw)
	if strings.TrimSpace(q) == "" {
		return
	}

	defer h.announce(ctx, chatID, threadID, tg.ChatActionUploadPhoto)()

	sctx, cancel := context.WithTimeout(ctx, h.requestTimeout)
	start := time.Now()
	var userID int64
	if user != nil {
		userID = user.ID
	}
	page, err := h.backend.SearchPage(sctx, search.PageRequest{
		Query: q, Categories: cats, Language: search.SearchLanguage(lang),
		UserID: userID, Scope: "grid:" + strconv.FormatInt(chatID, 10) + ":" + strconv.Itoa(threadID),
		Limit: h.maxResults, WaitAll: true,
	})
	cancel()
	if ctx.Err() != nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		// The same person's next message in this chat took the search over. This
		// one was sent on purpose too, unlike a keystroke, so it gets a reply.
		h.replyRetry(ctx, chatID, threadID, lang, i18n.T(lang, "search.busy"))
		return
	}
	results := page.Results
	h.recordSearch(user, categoryStr(cats), len(results), int(time.Since(start).Milliseconds()), source)
	if err != nil {
		h.replyRetry(ctx, chatID, threadID, lang, i18n.T(lang, searchErrorKey(err)))
		return
	}

	if len(results) == 0 {
		h.replyRetry(ctx, chatID, threadID, lang, i18n.T(lang, "search.nothing", "query", escapeHTML(clipRunes(q, maxEchoedQuery))))
		return
	}

	tok := newToken()
	sess := newGridSession(ctx, results, lang)
	h.grids.Add(tok, sess)
	h.sendGrid(ctx, chatID, threadID, tok, sess)
}

// sendGrid posts the first page of a session as a new photo.
func (h *Handlers) sendGrid(ctx context.Context, chatID int64, threadID int, tok string, sess *gridSession) {
	page, picture := h.awaitPage(ctx, sess, 0)
	err := errNoPicture
	if picture != nil {
		var sent tg.Message
		sent, err = h.sendPhoto(ctx, chatID, picture, tg.CaptionOptions{
			ThreadID: threadID,
			Caption:  gridCaption(sess.lang, 0, len(sess.results)),
			Markup:   gridKeyboard(sess.lang, tok, 0, len(sess.results)),
		})
		if err == nil {
			sess.pageShown(0, page, sent.Photo)
			h.warmPage(sess, 1)
			return
		}
	}
	h.grids.Remove(tok) // no message carries its buttons
	if ctx.Err() == nil {
		h.log.Warn("sendPhoto (grid) failed", "err", err)
		h.replyRetry(ctx, chatID, threadID, sess.lang, i18n.T(sess.lang, "load.failed"))
	}
}

func (h *Handlers) sendPhoto(ctx context.Context, chatID int64, photo tg.InputFile, opts tg.CaptionOptions) (tg.Message, error) {
	ctx, cancel := context.WithTimeout(ctx, photoSendTimeout)
	defer cancel()
	return h.api.SendPhoto(ctx, chatID, photo, opts)
}

// editGridPage swaps another page into the existing photo message (the ◀ / Next
// buttons). The message keeps its topic, so only the chat action needs threadID.
func (h *Handlers) editGridPage(ctx context.Context, chatID, msgID int64, threadID int, tok string, sess *gridSession, page int) {
	defer h.announce(ctx, chatID, threadID, tg.ChatActionUploadPhoto)()
	for retried := false; ; retried = true {
		rendered, picture := h.awaitPage(ctx, sess, page)
		if picture == nil {
			return
		}
		editCtx, cancel := context.WithTimeout(ctx, photoSendTimeout)
		edited, err := h.api.EditMessageMediaMessage(editCtx, chatID, msgID, tg.InputMediaPhoto{
			Media:   picture,
			Caption: gridCaption(sess.lang, page, len(sess.results)),
		}, gridKeyboard(sess.lang, tok, page, len(sess.results)))
		cancel()
		switch {
		case err == nil:
			sess.pageShown(page, rendered, edited.Photo)
			h.warmPage(sess, page+1)
		case tg.IsMessageNotModified(err): // a double tap: the page is already there
		case tg.IsInvalidFileID(err) && !retried:
			sess.forgetPage(page, rendered) // Telegram lost the file: upload it anew
			continue
		case ctx.Err() == nil && !tg.IsMessageGone(err):
			h.log.Warn("editMessageMedia (grid) failed", "err", err)
		}
		return
	}
}

// announce shows a chat action until the returned stop is called. It never makes
// the work wait: the action is a courtesy, and Telegram can take its time.
func (h *Handlers) announce(ctx context.Context, chatID int64, threadID int, action string) (stop func()) {
	ctx, stop = context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(4 * time.Second) // Telegram shows an action for five
		defer ticker.Stop()
		for {
			if err := h.api.SendChatAction(ctx, chatID, threadID, action); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return stop
}

var errNoPicture = errors.New("no picture could be downloaded")

// photoSource is one place to get a picked picture from, and how long the
// download may take.
type photoSource struct {
	url      string
	within   time.Duration
	original bool // may weigh as much as Telegram takes, so it needs a slot
}

// originalSlots bounds the originals held in memory at once. A pick that finds
// no slot in time sends the preview.
var originalSlots = make(chan struct{}, 8)

// imageSources lists where a picked image can come from, the best first. The
// original is unchecked: its host may be dead, slow or serve something else.
func imageSources(r search.MediaResult) []photoSource {
	original := r.OriginalURL
	if r.OriginalWidth > 0 && r.OriginalHeight > 0 && !photoFits(r.OriginalWidth, r.OriginalHeight) {
		original = "" // Telegram would refuse it after a download of megabytes
	}
	var sources []photoSource
	for _, url := range distinctURLs(original, r.MediaURL, r.ThumbURL) {
		within := pickDeadline
		if url == original {
			within = originalDeadline
		}
		sources = append(sources, photoSource{url, within, url == original})
	}
	return sources
}

// sendBestPhoto sends the first of the pictures that can be downloaded and that
// Telegram takes. All of them are fetched at once: the later ones are light, and
// a dead original should not cost its time and then another download.
func (h *Handlers) sendBestPhoto(ctx context.Context, chatID int64, sources []photoSource, opts tg.CaptionOptions) (tg.Message, error) {
	allCtx, cancel := context.WithTimeout(ctx, pickDeadline)
	defer cancel()
	over := make(chan struct{})
	defer close(over)
	pictures := make([]chan []byte, len(sources))
	for i, source := range sources {
		pictures[i] = make(chan []byte, 1)
		go func() {
			fetchCtx, cancel := context.WithTimeout(allCtx, source.within)
			defer cancel()
			if source.original {
				// An original is held in memory until Telegram has it, twice.
				select {
				case originalSlots <- struct{}{}:
					defer func() { <-originalSlots }()
				case <-fetchCtx.Done():
					pictures[i] <- nil
					return
				}
			}
			data, _ := h.media.fetch(fetchCtx, source.url, maxPhotoBytes)
			pictures[i] <- data
			if data != nil && source.original {
				<-over
			}
		}()
	}
	err := errNoPicture
	for _, picture := range pictures {
		data := <-picture
		if !telegramPhoto(data) {
			continue
		}
		var sent tg.Message
		sent, err = h.sendPhoto(ctx, chatID, tg.InputFileUpload{Filename: "photo.jpg", Data: bytes.NewReader(data)}, opts)
		if err == nil || !refusedRequest(err) {
			// After a timeout the photo may be in the chat already. Sending the
			// next one could post it twice.
			return sent, err
		}
	}
	return tg.Message{}, err
}

// telegramPhoto reports whether data is a picture sendPhoto takes. A look at the
// header is cheaper than an upload of megabytes that comes back refused. The
// collage package registers the decoders.
func telegramPhoto(data []byte) bool {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && photoFits(config.Width, config.Height)
}

// refusedRequest reports that Telegram turned a request down for what is in it,
// so the same request with another picture may pass.
func refusedRequest(err error) bool {
	var apiErr *tg.APIError
	return errors.As(err, &apiErr) &&
		(apiErr.HTTPStatus() == http.StatusBadRequest || apiErr.HTTPStatus() == http.StatusRequestEntityTooLarge)
}

// sendGridPick sends one chosen item: an image in full quality, a video as a
// cover card with Open/Download buttons (the same card as inline).
func (h *Handlers) sendGridPick(ctx context.Context, chatID int64, threadID int, sess *gridSession, index int, user *tg.User) {
	if index < 0 || index >= len(sess.results) {
		return
	}
	r := sess.results[index]
	defer h.announce(ctx, chatID, threadID, tg.ChatActionUploadPhoto)()

	var err error
	if r.Category == search.CatVideo {
		err = h.sendVideoCard(ctx, chatID, threadID, sess.lang, r, user)
	} else {
		_, err = h.sendBestPhoto(ctx, chatID, imageSources(r), tg.CaptionOptions{ThreadID: threadID})
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		h.log.Warn("grid pick failed", "category", r.Category, "engine", r.Engine, "pool", r.Pool, "host", hostOf(r.ThumbURL), "err", err)
		h.replyRetry(ctx, chatID, threadID, sess.lang, i18n.T(sess.lang, "load.failed"))
		return
	}
	h.recordPick(user, r)
}

func (h *Handlers) sendVideoCard(ctx context.Context, chatID int64, threadID int, lang string, r search.MediaResult, user *tg.User) error {
	token, err := h.mintChatDownload(ctx, user, r, chatID)
	download := downloadButton{}
	if err == nil {
		download.CallbackData = videoCallbackPrefix + token
	} else if h.vido != nil && ctx.Err() == nil {
		h.log.Warn("vido card intent unavailable", "err", err)
	}
	var covers []photoSource
	for _, url := range distinctURLs(r.ThumbURL, r.TileURL) {
		covers = append(covers, photoSource{url: url, within: pickDeadline})
	}
	sent, err := h.sendBestPhoto(ctx, chatID, covers, tg.CaptionOptions{
		ThreadID: threadID, Caption: videoCaption(r), Markup: videoButtons(r, lang, download),
	})
	if err != nil {
		return err
	}
	if token == "" || sent.MessageID == 0 {
		return nil
	}
	bindCtx, cancel := context.WithTimeout(ctx, bindTimeout)
	defer cancel()
	if err := h.vido.BindIntentMessage(bindCtx, token, user.ID, chatID, int(sent.MessageID)); err != nil {
		h.log.Warn("bind vido card failed", "err", err)
		// An unbound token is only chat-bound and must not remain on the
		// card. Keep the source button while removing the unsafe callback.
		if err := h.api.EditMessageReplyMarkup(ctx, chatID, sent.MessageID, videoButtons(r, lang, downloadButton{})); err != nil {
			h.log.Warn("remove unbound vido action failed", "err", err)
		}
	}
	return nil
}

// onGridCallback routes the grid buttons. Anyone in a group may use them (the
// results are shared), so there's no owner check here.
func (h *Handlers) onGridCallback(ctx context.Context, cq *tg.CallbackQuery, tok, action string, arg int) {
	if cq.Message == nil || cq.Message.MessageID == 0 {
		h.answerCB(ctx, cq.ID, "", false)
		return
	}
	chatID := cq.Message.Chat.ID
	msgID := cq.Message.MessageID
	threadID := topicOf(cq.Message)

	// Close must work even after the session expired/was evicted: it needs only
	// chatID/msgID from the callback, not the session.
	if action == "x" {
		if err := h.api.DeleteMessage(ctx, chatID, msgID); err == nil {
			h.grids.Remove(tok)
		}
		h.answerCB(ctx, cq.ID, "", false)
		return
	}

	sess, ok := h.grids.Get(tok)
	if !ok {
		h.answerCB(ctx, cq.ID, i18n.T(h.langCached(&cq.From), "grid.expired"), true)
		return
	}

	// The answer only stops the button's spinner, so the work does not wait for it.
	var answered sync.WaitGroup
	answered.Go(func() { h.answerCB(ctx, cq.ID, "", false) })
	defer answered.Wait()
	switch action {
	case "p":
		// A modified client can send any number here.
		if sess.hasPage(arg) {
			h.editGridPage(ctx, chatID, msgID, threadID, tok, sess, arg)
		}
	case "i":
		h.sendGridPick(ctx, chatID, threadID, sess, arg, &cq.From)
	}
}

// gridCaption is the vido-style header above the grid. The page counter has to
// be interpolated, so it goes through titleCard rather than header, but it is
// the same title card every panel in this bot draws.
func gridCaption(lang string, page, total int) string {
	totalPages := pageCount(total)
	return titleCard(
		i18n.T(lang, "grid.title"),
		i18n.T(lang, "grid.hint", "page", strconv.Itoa(page+1), "total", strconv.Itoa(totalPages)),
		"\n",
	)
}

// gridKeyboard builds: rows of numbered buttons (one per item on the page), a
// nav row (◀ / Next 10), and a Close button.
func gridKeyboard(lang, tok string, page, total int) *tg.InlineKeyboardMarkup {
	totalPages := pageCount(total)
	startIdx := page * gridPageSize
	endIdx := startIdx + gridPageSize
	if endIdx > total {
		endIdx = total
	}

	var nums []tg.InlineKeyboardButton
	for i := startIdx; i < endIdx; i++ {
		nums = append(nums, tg.InlineKeyboardButton{Text: strconv.Itoa(i + 1), CallbackData: gcb(tok, "i", i)})
	}
	var rows [][]tg.InlineKeyboardButton
	for i := 0; i < len(nums); i += 5 {
		end := i + 5
		if end > len(nums) {
			end = len(nums)
		}
		rows = append(rows, nums[i:end])
	}

	var nav []tg.InlineKeyboardButton
	if page > 0 {
		nav = append(nav, tg.InlineKeyboardButton{Text: i18n.T(lang, "grid.prev"), CallbackData: gcb(tok, "p", page-1)})
	}
	if page+1 < totalPages {
		nav = append(nav, tg.InlineKeyboardButton{Text: i18n.T(lang, "grid.next"), CallbackData: gcb(tok, "p", page+1)})
	}
	if len(nav) > 0 {
		rows = append(rows, nav)
	}
	rows = append(rows, []tg.InlineKeyboardButton{closeButton(lang, gcb(tok, "x", 0))})
	return &tg.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// replyRetry sends an info message with a one-tap inline-search button, so an
// empty or failed result isn't a dead-end (the button matters most in groups,
// where there's no plain-text search). The prior query is intentionally not
// pre-filled — it's never stored (privacy).
func (h *Handlers) replyRetry(ctx context.Context, chatID int64, threadID int, lang, text string) {
	kb := &tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{
		{{Text: i18n.T(lang, "btn.search"), SwitchInlineQueryCurrentChat: strptr("")}},
	}}
	if _, err := h.api.SendReply(ctx, chatID, 0, threadID, text, kb); err != nil {
		h.log.Warn("sendMessage (retry) failed", "err", err)
	}
}

// recordPick logs a sent item (type + engine only — never the query/title/url).
func (h *Handlers) recordPick(u *tg.User, r search.MediaResult) {
	if h.store == nil || u == nil {
		return
	}
	rtype := "photo"
	if r.Category == search.CatVideo {
		rtype = "video"
	}
	uid, eng := u.ID, r.Engine
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.store.RecordSelection(ctx, uid, rtype, eng)
	}()
}
