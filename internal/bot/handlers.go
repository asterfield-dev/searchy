// Package bot wires Telegram updates to the search backend and the DM shell:
// inline media search (the primary surface), a /start + buttons menu (language,
// stats, help, about — vido style), full i18n, and best-effort Postgres
// analytics (who searched what, what they sent).
package bot

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/asterfield-dev/tg"
	lru "github.com/hashicorp/golang-lru/v2/expirable"

	"searchy/internal/core"
	"searchy/internal/db"
	"searchy/internal/httpx"
	"searchy/internal/i18n"
	"searchy/internal/search"
	vidobridge "searchy/internal/vido"
)

// resultMeta is what we remember about an answered inline result so that, when
// the user picks it, we can record what KIND of thing was sent — never the
// content itself (no title/url/query is ever stored).
type resultMeta struct {
	rtype  string // photo | video
	engine string
}

type Handlers struct {
	backend         search.Backend
	ahead           search.AheadBackend // the same backend, if it can search ahead
	api             *tg.Client
	deb             *debouncer
	log             *slog.Logger
	media           *mediaFetcher
	store           *db.Store
	core            *core.Core
	vido            *vidobridge.Bridge
	botUsername     string
	vidoBotUsername string
	sharedCacheRoot string
	maxResults      int
	inlineCacheTime int
	workers         int
	requestTimeout  time.Duration

	// pollBackoffStep is how much each consecutive poll failure adds to the
	// wait before the next one. It is a field so a test can watch the loop
	// recover without sleeping for whole seconds.
	pollBackoffStep time.Duration
	watchInterval   time.Duration // the same for watchDownload

	langCache  *lru.LRU[int64, string] // user id -> language
	resultMeta *lru.LRU[string, resultMeta]
	grids      *lru.LRU[string, *gridSession] // token -> DM/group grid state
	warming    chan struct{}                  // slots for pages rendered ahead
	statsCache *statsCache                    // snapshot cache for /stats panels
	watches    jobWatches                     // vido jobs that show a chat action
}

// newLangCache keeps the languages of recent users. The entries expire so that
// a language set in another bot, or missed while core was down, is picked up
// without a restart.
func newLangCache() *lru.LRU[int64, string] {
	return lru.NewLRU[int64, string](8192, nil, 30*time.Minute)
}

// newOnlyLangCache is for a bot without core, where nothing else remembers what
// a user picked: a language leaves only to make room.
func newOnlyLangCache() *lru.LRU[int64, string] {
	return lru.NewLRU[int64, string](8192, nil, 0)
}

type Options struct {
	Backend         search.Backend
	Aggregator      *search.Aggregator
	Telegram        *tg.Client
	Logger          *slog.Logger
	Store           *db.Store
	Core            *core.Core
	Vido            *vidobridge.Bridge
	BotUsername     string
	VidoBotUsername string
	SharedCacheRoot string
	MaxResults      int
	InlineCacheTime int
	Workers         int
	DebounceDelay   time.Duration
	RequestTimeout  time.Duration
	StatsCacheTTL   time.Duration
}

func NewHandlers(o Options) *Handlers {
	backend := o.Backend
	if backend == nil {
		backend = search.LegacyBackend{Aggregator: o.Aggregator, Shared: true}
	}
	ahead, _ := backend.(search.AheadBackend)
	languages := newLangCache()
	if o.Core == nil {
		languages = newOnlyLangCache()
	}
	return &Handlers{
		backend:         backend,
		ahead:           ahead,
		api:             o.Telegram,
		deb:             newDebouncer(o.DebounceDelay),
		log:             o.Logger,
		media:           &mediaFetcher{client: httpx.NewPublic()},
		store:           o.Store,
		core:            o.Core,
		vido:            o.Vido,
		botUsername:     o.BotUsername,
		vidoBotUsername: o.VidoBotUsername,
		sharedCacheRoot: o.SharedCacheRoot,
		maxResults:      o.MaxResults,
		inlineCacheTime: o.InlineCacheTime,
		workers:         updateWorkers(o.Workers),
		requestTimeout:  o.RequestTimeout,
		watchInterval:   watchInterval,
		langCache:       languages,
		resultMeta:      lru.NewLRU[string, resultMeta](8192, nil, time.Hour),
		// A session keeps the picture of a page only until Telegram has it.
		grids:      lru.NewLRU(1024, func(_ string, s *gridSession) { s.cancel() }, time.Hour),
		warming:    make(chan struct{}, maxWarming),
		statsCache: newStatsCache(statsTTL(o.StatsCacheTTL)),
	}
}

func statsTTL(d time.Duration) time.Duration {
	if d <= 0 {
		return 10 * time.Minute
	}
	return d
}

// SetBotUsername sets the bot's @username (without @), used in inline prompts and
// the /start text. Called once at startup, before Run.
func (h *Handlers) SetBotUsername(u string) { h.botUsername = u }

// Route is the bot's default handler; it dispatches by update type.
func (h *Handlers) Route(ctx context.Context, update *tg.Update) {
	switch {
	case update.InlineQuery != nil:
		h.onInline(ctx, update.UpdateID, update.InlineQuery)
	case update.ChosenInlineResult != nil:
		h.onChosen(update.ChosenInlineResult)
	case update.Callback != nil:
		h.onCallback(ctx, update.Callback)
	case update.Message != nil:
		h.onMessage(ctx, update.Message)
	}
}

// ---- inline search ----

// isContinuation reports whether an inline query asks for more of a result list
// the user already sees. Clearing the query is a new request even if the client
// sends an old offset with it.
func isContinuation(iq *tg.InlineQuery) bool {
	if iq.Offset == "" {
		return false
	}
	_, q := parseQuery(iq.Query)
	return q != ""
}

// onInline answers one inline query. order is the Telegram update id, which says
// which of a user's queries is the newest.
func (h *Handlers) onInline(ctx context.Context, order int64, iq *tg.InlineQuery) {
	if iq.From.ID == 0 { // malformed update — From is required for debounce/analytics
		return
	}
	start := time.Now()
	continuation := isContinuation(iq)
	dctx, release, ok := h.deb.gate(ctx, iq.From.ID, order, continuation)
	defer release()
	if !ok {
		return // superseded while typing
	}

	// Even an empty/prefix-only query goes through the gate to cancel older work.
	// Resolve core on a cold cache so a saved language also applies after restart.
	lang := h.langResolve(dctx, &iq.From)
	if dctx.Err() != nil {
		return
	}
	cats, q := parseQuery(iq.Query)
	if q == "" {
		// Completed partial searches can keep an owner lease after their handler
		// returns. An empty request revokes it without starting another search.
		_, _ = h.backend.SearchPage(dctx, search.PageRequest{UserID: iq.From.ID, Scope: "inline"})
		if dctx.Err() != nil {
			return
		}
		h.answer(dctx, iq.ID, promptResult(lang, h.botUsername), "", 5)
		return
	}

	request := search.PageRequest{
		Query: q, Categories: cats, Language: search.SearchLanguage(lang),
		Offset: iq.Offset, UserID: iq.From.ID, Scope: "inline", Limit: min(h.maxResults, 24),
	}
	// It takes no context, so a query replaced by a newer one must not get here:
	// it would replace the guesses made for the newer one.
	if h.ahead != nil && !continuation && dctx.Err() == nil {
		h.ahead.SearchAhead(request) // returns at once; the backend decides whether to act
	}
	sctx, cancel := context.WithTimeout(dctx, h.requestTimeout)
	defer cancel()
	searchStart := time.Now()
	page, err := h.backend.SearchPage(sctx, request)
	searchTime := time.Since(searchStart)
	if dctx.Err() != nil || errors.Is(err, context.Canceled) {
		return // superseded by a newer query
	}
	if err != nil {
		total := time.Since(start)
		if !continuation {
			h.recordSearch(&iq.From, categoryStr(cats), 0, int(total.Milliseconds()), "inline")
		}
		answerTime := h.answer(dctx, iq.ID, searchErrorResult(lang, err), "", 1)
		h.log.Info("inline", "continuation", continuation, "failed", searchFailure(err),
			"ms", total.Milliseconds(), "search_ms", searchTime.Milliseconds(), "answer_ms", answerTime.Milliseconds())
		return
	}

	results := inlineReady(page.Results)
	linksStart := time.Now()
	downloadURLs := h.inlineDownloadURLs(dctx, &iq.From, results)
	linksTime := time.Since(linksStart)
	if dctx.Err() != nil {
		return
	}
	inline := buildInlineResults(results, lang, downloadURLs)
	h.cacheMeta(results) // so chosen_inline_result can record what was sent
	total := time.Since(start)

	if !continuation {
		h.recordSearch(&iq.From, categoryStr(cats), len(inline), int(total.Milliseconds()), "inline")
		h.touchCore(&iq.From, nil) // inline has no chat context → DM/0 presence rollup
	}

	next := page.NextOffset
	if len(inline) == 0 && !continuation {
		inline, next = emptyResult(lang, q), "" // "nothing found" has no second page
	}
	cacheTime := h.inlineCacheTime
	if page.Degraded {
		// tg's zero means Telegram's 300s default, so send an explicit short TTL.
		cacheTime = 1
	}
	answerTime := h.answer(dctx, iq.ID, inline, next, cacheTime)
	// ms runs from a worker taking the update to the finished answer. answer_ms,
	// the call that delivers it, comes on top. What search_ms and links_ms leave
	// of ms went to the debounce delay and the language lookup.
	h.log.Info("inline", "continuation", continuation, "results", len(results), "dropped", len(page.Results)-len(results),
		"degraded", page.Degraded, "ahead", page.Ahead, "ms", total.Milliseconds(), "search_ms", searchTime.Milliseconds(),
		"links_ms", linksTime.Milliseconds(), "answer_ms", answerTime.Milliseconds())
}

// searchFailure names a failed search for the log, never quoting the error: a
// backend's message can carry the query.
func searchFailure(err error) string {
	switch {
	case errors.Is(err, search.ErrExpiredCursor):
		return "expired"
	case errors.Is(err, search.ErrUnavailable):
		return "unavailable"
	default:
		return search.FailureReason(err)
	}
}

// inlineAnswerTimeout bounds the answer, retries included. Telegram drops a
// query it got no answer to within seconds, so waiting longer only holds a
// worker.
const inlineAnswerTimeout = 10 * time.Second

// answer sends an inline answer and returns how long that took.
func (h *Handlers) answer(ctx context.Context, id string, results []tg.InlineQueryResult, next string, cacheTime int) time.Duration {
	start := time.Now()
	actx, cancel := context.WithTimeout(ctx, inlineAnswerTimeout)
	defer cancel()
	err := h.api.AnswerInlineQuery(actx, id, tg.InlineAnswer{
		Results:    results,
		NextOffset: next,
		CacheTime:  cacheTime,
		// Results depend on the asker's language and carry download links bound
		// to them, so a shared cache entry would hand one user another's.
		IsPersonal: true,
	})
	if err != nil && ctx.Err() == nil { // not when a newer query cancelled this one
		h.log.Warn("answerInlineQuery failed", "err", err)
	}
	return time.Since(start)
}

// onChosen records which result the user actually sent (needs inline feedback
// enabled in @BotFather). The query comes with the update; the rest from cache.
func (h *Handlers) onChosen(cr *tg.ChosenInlineResult) {
	h.touchCore(&cr.From, nil) // a user sent a result → presence for this bot
	if h.store == nil || strings.HasPrefix(cr.ResultID, noticePrefix) {
		return
	}
	var m resultMeta
	if v, ok := h.resultMeta.Get(cr.ResultID); ok {
		m = v
	}
	userID := cr.From.ID // cr.Query is intentionally NOT recorded
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.store.RecordSelection(ctx, userID, m.rtype, m.engine)
	}()
}

// ---- callbacks (menu + owner-bound vido downloads) ----

func (h *Handlers) onCallback(ctx context.Context, cq *tg.CallbackQuery) {
	if token, kind, ok := parseDownloadCB(cq.Data); ok {
		h.onDownloadCallback(ctx, cq, token, kind)
		return
	}

	// Grid buttons (DM/group result grid): page, pick, close.
	if tok, action, arg, ok := parseGridCB(cq.Data); ok {
		h.onGridCallback(ctx, cq, tok, action, arg)
		return
	}

	owner, action, ok := parseMenuCB(cq.Data)
	if !ok {
		h.answerCB(ctx, cq.ID, "", false)
		return
	}
	if cq.From.ID != owner {
		h.answerCB(ctx, cq.ID, i18n.T(h.langCached(&cq.From), "menu.notyours"), true)
		return
	}
	if cq.Message == nil || cq.Message.MessageID == 0 { // inaccessible (too old)
		h.answerCB(ctx, cq.ID, "", false)
		return
	}
	chatID := cq.Message.Chat.ID
	msgID := cq.Message.MessageID
	inGroup := cq.Message.Chat.Type != tg.ChatPrivate
	h.touchCore(&cq.From, &cq.Message.Chat)
	lang := h.langResolve(ctx, &cq.From)

	switch {
	case action == "close":
		_ = h.api.DeleteMessage(ctx, chatID, msgID)
		h.answerCB(ctx, cq.ID, "", false)
		return
	case action == "home":
		text, kb := homePanel(lang, h.botUsername, h.vidoBotUsername, owner, inGroup)
		h.editPanel(ctx, chatID, msgID, text, kb)
	case action == "language":
		text, kb := languagePanel(lang, owner, inGroup)
		h.editPanel(ctx, chatID, msgID, text, kb)
	case action == "lfollow":
		// Drop this bot's own claim and re-resolve: with nothing of ours left,
		// the Telegram client's language_code hint wins again.
		h.clearLanguage(ctx, cq.From.ID)
		lang = h.langResolve(ctx, &cq.From)
		text, kb := languagePanel(lang, owner, inGroup)
		h.editPanel(ctx, chatID, msgID, text, kb)
		h.answerCB(ctx, cq.ID, i18n.T(lang, "language.updated", "language", i18n.LabelOf(lang)), false)
		return
	case strings.HasPrefix(action, "l|"):
		code := action[2:]
		if i18n.IsSupported(code) {
			h.setLanguage(cq.From.ID, code, core.SourceManual)
			lang = code
			text, kb := languagePanel(lang, owner, inGroup)
			h.editPanel(ctx, chatID, msgID, text, kb)
			h.answerCB(ctx, cq.ID, i18n.T(lang, "language.updated", "language", i18n.LabelOf(code)), false)
			return
		}
	case action == "statsp" || action == "statsg":
		global := action == "statsg"
		st, updated := h.statsView(ctx, cq.From.ID, global)
		text, kb := statsPanel(lang, owner, st, global, updated, inGroup)
		h.editPanel(ctx, chatID, msgID, text, kb)
	case action == "help":
		text, kb := infoPanel(lang, owner, inGroup, "help.title", "help.body", "bot", h.botUsername)
		h.editPanel(ctx, chatID, msgID, text, kb)
	case action == "about":
		text, kb := aboutPanel(lang, owner, inGroup)
		h.editPanel(ctx, chatID, msgID, text, kb)
	}
	h.answerCB(ctx, cq.ID, "", false)
}

func (h *Handlers) editPanel(ctx context.Context, chatID, msgID int64, text string, kb *tg.InlineKeyboardMarkup) {
	if err := h.api.EditMessageText(ctx, chatID, msgID, text, kb); err != nil {
		h.log.Warn("editMessageText failed", "err", err)
	}
}

// callbackAnswerTimeout bounds the answer to a button. Telegram takes none after
// a few seconds, and waiting out a rate limit would only hold a worker.
const callbackAnswerTimeout = 10 * time.Second

func (h *Handlers) answerCB(ctx context.Context, id, text string, alert bool) {
	ctx, cancel := context.WithTimeout(ctx, callbackAnswerTimeout)
	defer cancel()
	if alert {
		_ = h.api.AnswerCallbackQueryAlert(ctx, id, text)
		return
	}
	_ = h.api.AnswerCallbackQuery(ctx, id, text)
}

func (h *Handlers) answerCBURL(ctx context.Context, id, url string) {
	ctx, cancel := context.WithTimeout(ctx, callbackAnswerTimeout)
	defer cancel()
	_ = h.api.AnswerCallbackQueryURL(ctx, id, url)
}

// ---- messages (commands + DM search) ----

func (h *Handlers) onMessage(ctx context.Context, msg *tg.Message) {
	if msg.From == nil || msg.Chat.ID == 0 {
		return
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return
	}
	inGroup := msg.Chat.Type != tg.ChatPrivate
	h.touchCore(msg.From, &msg.Chat) // identity + presence for this bot/chat

	if strings.HasPrefix(text, "/") {
		cmd, arg, forUs := parseCommand(text, h.botUsername)
		if !forUs {
			return // a command explicitly addressed to a different bot (e.g. /x@otherbot)
		}
		switch cmd {
		case "start":
			lang := h.onStart(ctx, msg.From)
			t, kb := homePanel(lang, h.botUsername, h.vidoBotUsername, msg.From.ID, inGroup)
			h.sendPanel(ctx, msg, t, kb)
		case "search":
			// "/search <query>" runs a full grid search right here (the main way to
			// search in groups). With no query, offer a one-tap inline-search button.
			lang := h.langResolve(ctx, msg.From)
			if arg == "" {
				kb := &tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{
					{{Text: i18n.T(lang, "btn.search"), SwitchInlineQueryCurrentChat: strptr("")}},
				}}
				h.sendPanel(ctx, msg, i18n.T(lang, "search.usage", "bot", h.botUsername), kb)
				return
			}
			source := "group"
			if !inGroup {
				source = "dm"
			}
			h.runGridSearch(ctx, msg.Chat.ID, topicOf(msg), msg.From, arg, source)
		case "help":
			lang := h.langResolve(ctx, msg.From)
			t, kb := infoPanel(lang, msg.From.ID, inGroup, "help.title", "help.body", "bot", h.botUsername)
			h.sendPanel(ctx, msg, t, kb)
		case "stats":
			lang := h.langResolve(ctx, msg.From)
			st, updated := h.statsView(ctx, msg.From.ID, false)
			t, kb := statsPanel(lang, msg.From.ID, st, false, updated, inGroup)
			h.sendPanel(ctx, msg, t, kb)
		case "about":
			lang := h.langResolve(ctx, msg.From)
			t, kb := aboutPanel(lang, msg.From.ID, inGroup)
			h.sendPanel(ctx, msg, t, kb)
		default:
			// Unknown command: nudge in private chats only (don't spam groups).
			if !inGroup {
				lang := h.langResolve(ctx, msg.From)
				h.sendPanel(ctx, msg, i18n.T(lang, "cmd.unknown"), nil)
			}
		}
		return
	}

	// Plain text triggers a search only in private chats; in groups, searching is
	// explicit via /search to avoid reacting to every message.
	if inGroup {
		return
	}
	h.runGridSearch(ctx, msg.Chat.ID, topicOf(msg), msg.From, text, "dm")
}

// sendPanel answers msg where it was written, forum topic included.
func (h *Handlers) sendPanel(ctx context.Context, msg *tg.Message, text string, kb *tg.InlineKeyboardMarkup) {
	if _, err := h.api.SendReply(ctx, msg.Chat.ID, 0, topicOf(msg), text, kb); err != nil && ctx.Err() == nil {
		h.log.Warn("sendMessage (panel) failed", "err", err)
	}
}

// topicOf returns the forum topic a message is in, or 0. Telegram also puts a
// thread id on a reply chain in an ordinary supergroup, and refuses anything
// addressed to that.
func topicOf(msg *tg.Message) int {
	if !msg.IsTopicMessage {
		return 0
	}
	return msg.MessageThreadID
}

// ---- language + analytics helpers ----

// langCached returns the user's language from the in-memory cache, falling back
// to the Telegram-reported code (no DB). Used in the inline hot path.
func (h *Handlers) langCached(u *tg.User) string {
	if u == nil {
		return i18n.DefaultLang
	}
	if l, ok := h.langCache.Get(u.ID); ok {
		return l
	}
	return i18n.Resolve(u.LanguageCode)
}

// coreUserLang reads the user's resolved personal language from core on a cache
// miss, memoizing it. ok is false when there is none; answered is false when core
// did not say, which means nothing about what it has saved.
func (h *Handlers) coreUserLang(ctx context.Context, u *tg.User) (lang string, ok, answered bool) {
	if h.core == nil {
		return "", false, true
	}
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	l, err := h.core.EffectiveLanguage(c, u.ID, nil, core.ScopeUser)
	if err != nil || l == "" {
		return "", false, err == nil
	}
	h.langCache.Add(u.ID, l)
	return l, true, true
}

// langResolve returns the user's language, consulting core on a cache miss (used
// on cold DM/menu paths, not the inline hot path). Personal surfaces resolve with
// the user's own language (prefer=user), so a personal manual choice wins even in
// a group.
func (h *Handlers) langResolve(ctx context.Context, u *tg.User) string {
	if u == nil {
		return i18n.DefaultLang
	}
	if l, ok := h.langCache.Get(u.ID); ok {
		return l
	}
	if l, ok, _ := h.coreUserLang(ctx, u); ok {
		return l
	}
	l := i18n.Resolve(u.LanguageCode)
	if ctx.Err() == nil {
		// A lookup cut short by the next keystroke says nothing about the user's
		// choice. Remembering the hint then would hide the saved language.
		h.langCache.Add(u.ID, l)
	}
	return l
}

// onStart resolves the user's language, auto-detecting from the Telegram hint on
// first contact (persisted to core as this bot's 'auto' claim), like vido.
func (h *Handlers) onStart(ctx context.Context, u *tg.User) string {
	if u == nil {
		return i18n.DefaultLang
	}
	if l, ok := h.langCache.Get(u.ID); ok {
		return l
	}
	saved, ok, answered := h.coreUserLang(ctx, u)
	if ok {
		return saved
	}
	l := i18n.Resolve(u.LanguageCode)
	if answered {
		// Core keeps one claim per bot, so a detected language written after a
		// lookup that failed would erase the one the user picked.
		h.setLanguage(u.ID, l, core.SourceAuto)
	}
	return l
}

// setLanguage caches the user's language and records it as this bot's claim in
// core. source distinguishes an explicit pick (SourceManual) from auto-detection
// (SourceAuto) — manual wins cross-bot conflicts.
func (h *Handlers) setLanguage(userID int64, code, source string) {
	h.langCache.Add(userID, code)
	if h.core == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.core.SetLanguage(ctx, core.ScopeUser, userID, code, source)
	}()
}

// clearLanguage deletes this bot's language claim in core and forgets the
// cached value, so the next resolve falls back to whatever core still knows and,
// failing that, to the Telegram client's own language_code hint.
//
// Unlike setLanguage it blocks: the panel is re-rendered from the result, and
// reading core before the delete has landed would redraw the very choice we
// just deleted.
func (h *Handlers) clearLanguage(ctx context.Context, userID int64) {
	if h.core != nil {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		h.core.ClearLanguage(c, core.ScopeUser, userID)
	}
	// Forget the cached value last: dropping it before the delete has landed
	// would let a concurrent lookup re-cache the very choice we are removing.
	h.langCache.Remove(userID)
}

// statsView returns the stats to render plus an "updated HH:MM" label. It serves
// a cached snapshot when one exists (refreshing it in the background once it has
// gone stale), and only blocks on the DB for a cold miss. Repeatedly toggling
// the My/Bot tabs therefore costs zero queries within the TTL window.
func (h *Handlers) statsView(ctx context.Context, userID int64, global bool) (db.Stats, string) {
	if h.store == nil {
		return db.Stats{}, ""
	}
	key := userID
	if global {
		key = 0 // shared global snapshot (real user ids are always > 0)
	}

	if snap, ok := h.statsCache.get(key); ok {
		if time.Now().After(snap.expiresAt) {
			h.refreshStatsAsync(key, global) // stale: serve now, refresh behind the scenes
		}
		return snap.st, kyivFmt(snap.updatedAt)
	}

	// Cold miss: the query is light (a few counts), so fetch synchronously and
	// show data immediately rather than a placeholder.
	c, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	now := time.Now()
	st, ok := h.fetchStats(c, key, global)
	if !ok {
		return st, "" // nothing to show, and nothing worth keeping
	}
	h.statsCache.put(key, st, now)
	return st, kyivFmt(now)
}

// refreshStatsAsync recomputes a snapshot in the background, deduped so
// concurrent viewers don't stampede the DB.
func (h *Handlers) refreshStatsAsync(key int64, global bool) {
	if !h.statsCache.beginRefresh(key) {
		return
	}
	go func() {
		defer h.statsCache.endRefresh(key)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if st, ok := h.fetchStats(ctx, key, global); ok {
			h.statsCache.put(key, st, time.Now())
		}
	}()
}

// fetchStats runs the actual DB queries (key 0 = global). ok is false when they
// did not all finish: the zeros they leave must not replace a good snapshot.
func (h *Handlers) fetchStats(ctx context.Context, key int64, global bool) (st db.Stats, ok bool) {
	if global {
		st, ok = h.store.GlobalStats(ctx)
	} else {
		st, ok = h.store.UserStats(ctx, key)
	}
	return st, ok && ctx.Err() == nil
}

// touchCore records identity + presence (+ the Telegram language hint) in the
// shared core store, best-effort and off the hot path. Private chats pass a nil
// chat so presence rolls up under chat 0 and the chat directory stays group-only.
func (h *Handlers) touchCore(u *tg.User, chat *tg.Chat) {
	if h.core == nil || u == nil {
		return
	}
	a := core.TouchArgs{
		UserID: u.ID, Username: u.Username, FirstName: u.FirstName,
		LastName: u.LastName, TelegramLang: u.LanguageCode, IsBot: u.IsBot,
	}
	if chat != nil && chat.Type != tg.ChatPrivate && chat.ID != 0 {
		id := chat.ID
		a.ChatID = &id
		a.ChatType = string(chat.Type)
		a.ChatTitle = chat.Title
		a.ChatUsername = chat.Username
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.core.Touch(ctx, a)
	}()
}

func (h *Handlers) recordSearch(u *tg.User, category string, count, ms int, source string) {
	if h.store == nil || u == nil {
		return
	}
	uid := u.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.store.RecordSearch(ctx, uid, category, count, ms, source)
	}()
}

func (h *Handlers) cacheMeta(results []search.MediaResult) {
	for _, r := range results {
		rtype := "photo"
		if r.Category == search.CatVideo {
			rtype = "video"
		}
		h.resultMeta.Add(r.ID, resultMeta{rtype: rtype, engine: r.Engine})
	}
}

// ---- small helpers ----

// parseCommand splits "/cmd@bot arg…" into the lowercased command name, the
// trimmed argument, and whether it's addressed to us (no @target, or @ourname).
// Exact-matching the name (vs HasPrefix) stops "/starting" or a sibling bot's
// "/search@otherbot foo" from hijacking our handlers.
func parseCommand(text, botUsername string) (cmd, arg string, forUs bool) {
	first := text
	if i := strings.IndexAny(text, " \t\n"); i >= 0 {
		first = text[:i]
		arg = strings.TrimSpace(text[i+1:])
	}
	name := strings.TrimPrefix(first, "/")
	target := ""
	if at := strings.IndexByte(name, '@'); at >= 0 {
		target, name = name[at+1:], name[:at]
	}
	forUs = target == "" || strings.EqualFold(target, botUsername)
	return strings.ToLower(name), arg, forUs
}

func parseQuery(raw string) ([]search.Category, string) {
	q := strings.TrimSpace(raw)
	cats := []search.Category{search.CatImage, search.CatVideo}
	// Only the leading prefix chain is syntax; the last i:/v: wins.
	for len(q) >= 2 && q[1] == ':' {
		switch q[0] {
		case 'i', 'I':
			cats = []search.Category{search.CatImage}
		case 'v', 'V':
			cats = []search.Category{search.CatVideo}
		default:
			return cats, q
		}
		q = strings.TrimLeftFunc(q[2:], unicode.IsSpace)
	}
	return cats, q
}

func categoryStr(cats []search.Category) string {
	if len(cats) >= 2 {
		return "mixed"
	}
	if len(cats) == 1 {
		if cats[0] == search.CatImage {
			return "images"
		}
		return "videos"
	}
	return ""
}

func decodeOffset(s string) int {
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func encodeOffset(page int) string { return strconv.Itoa(page) }

func emptyResult(lang, q string) []tg.InlineQueryResult {
	return []tg.InlineQueryResult{
		tg.InlineQueryResultArticle{
			ID:                  noticePrefix + "empty",
			Title:               i18n.T(lang, "search.empty_title", "query", q),
			Description:         i18n.T(lang, "help.hint"),
			InputMessageContent: tg.InputTextMessageContent{MessageText: i18n.T(lang, "help.hint")},
		},
	}
}

var kyivLoc = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		return time.UTC
	}
	return loc
}()

// kyivFmt formats a time in Kyiv local time for the "updated HH:MM" stats label.
func kyivFmt(t time.Time) string { return t.In(kyivLoc).Format("15:04 02.01.2006") }
