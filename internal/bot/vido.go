package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/i18n"
	"searchy/internal/search"
	vidobridge "searchy/internal/vido"
)

const (
	videoCallbackPrefix = "vd:"
	audioCallbackPrefix = "va:"
	retryCallbackPrefix = "vr:"
)

func parseDownloadCB(data string) (token, kind string, ok bool) {
	switch {
	case strings.HasPrefix(data, videoCallbackPrefix):
		token, kind = strings.TrimPrefix(data, videoCallbackPrefix), "video"
	case strings.HasPrefix(data, audioCallbackPrefix):
		token, kind = strings.TrimPrefix(data, audioCallbackPrefix), "audio"
	case strings.HasPrefix(data, retryCallbackPrefix):
		token, kind = strings.TrimPrefix(data, retryCallbackPrefix), "retry"
	default:
		return "", "", false
	}
	return token, kind, len(token) == 32
}

func (h *Handlers) inlineDownloadURLs(ctx context.Context, user *tg.User, results []search.MediaResult) map[string]string {
	if h.vido == nil || !h.vido.Ready() || h.vidoBotUsername == "" || user == nil {
		return nil
	}
	var ids []string
	var intents []vidobridge.Intent
	for _, result := range results {
		if result.Category != search.CatVideo || result.PageURL == "" {
			continue
		}
		ids = append(ids, result.ID)
		intents = append(intents, vidobridge.Intent{
			OwnerUserID:   user.ID,
			Kind:          "video",
			DeliveryMode:  "vido_dm",
			SourceURL:     result.PageURL,
			Platform:      hostOf(result.PageURL),
			SourceSurface: "searchy_inline",
			Username:      user.Username,
			FirstName:     user.FirstName,
			LastName:      user.LastName,
			TelegramLang:  user.LanguageCode,
		})
	}
	if len(intents) == 0 {
		return nil
	}
	bridgeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// An error can come with tokens: core refused some of the intents. Those
	// tokens are empty, and their cards go out without a download button.
	tokens, err := h.vido.MintIntents(bridgeCtx, intents)
	urls := make(map[string]string, len(tokens))
	for i, token := range tokens {
		if token != "" {
			urls[ids[i]] = vidobridge.DeepLink(h.vidoBotUsername, token)
		}
	}
	// One line per answer, and none when the user typed on and nobody will see it.
	if err != nil && ctx.Err() == nil {
		h.log.Warn("vido inline links unavailable", "failed", len(intents)-len(urls), "wanted", len(intents), "err", err)
	}
	return urls
}

func (h *Handlers) mintChatDownload(ctx context.Context, user *tg.User, result search.MediaResult, chatID int64) (string, error) {
	if h.vido == nil || !h.vido.Ready() || user == nil || result.PageURL == "" {
		return "", errors.New("vido bridge unavailable")
	}
	bridgeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return h.vido.MintIntent(bridgeCtx, vidobridge.Intent{
		OwnerUserID:   user.ID,
		Kind:          "video",
		DeliveryMode:  "searchy_chat",
		SourceURL:     result.PageURL,
		Platform:      hostOf(result.PageURL),
		SourceSurface: "searchy_chat",
		OriginChatID:  &chatID,
		Username:      user.Username,
		FirstName:     user.FirstName,
		LastName:      user.LastName,
		TelegramLang:  user.LanguageCode,
	})
}

func (h *Handlers) onDownloadCallback(ctx context.Context, cq *tg.CallbackQuery, token, kind string) {
	lang := h.langCached(&cq.From)
	if h.vido == nil || !h.vido.Ready() {
		h.answerCB(ctx, cq.ID, i18n.T(lang, "download.unavailable"), true)
		return
	}
	if cq.Message == nil || cq.Message.MessageID == 0 {
		h.answerCB(ctx, cq.ID, i18n.T(lang, "download.expired"), true)
		return
	}
	msg := cq.Message
	enqueue := h.vido.Enqueue
	if kind == "retry" {
		enqueue = h.vido.EnqueueRetry
	}
	bridgeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	state, err := enqueue(bridgeCtx, vidobridge.EnqueueArgs{
		Token:      token,
		ActorID:    cq.From.ID,
		ChatID:     msg.Chat.ID,
		ThreadID:   topicOf(msg),
		MessageID:  int(msg.MessageID),
		RequestKey: kind + ":" + cq.ID,
	})
	if err != nil {
		switch {
		case kind == "video" && errors.Is(err, vidobridge.ErrNotOwner) && h.vidoBotUsername != "":
			sharedToken, sharedErr := h.vido.MintSharedDMIntent(
				bridgeCtx,
				vidobridge.SharedDMIntentArgs{
					SourceToken: token,
					Actor: vidobridge.User{
						ID:           cq.From.ID,
						Username:     cq.From.Username,
						FirstName:    cq.From.FirstName,
						LastName:     cq.From.LastName,
						LanguageCode: cq.From.LanguageCode,
					},
					ChatID:    msg.Chat.ID,
					MessageID: int(msg.MessageID),
				},
			)
			if sharedErr == nil {
				h.answerCBURL(ctx, cq.ID, vidobridge.DeepLink(h.vidoBotUsername, sharedToken))
				return
			}
			if errors.Is(sharedErr, vidobridge.ErrExpired) {
				h.answerCB(ctx, cq.ID, i18n.T(lang, "download.expired"), true)
				return
			}
			if !errors.Is(sharedErr, vidobridge.ErrWrongContext) {
				h.log.Warn("mint shared vido intent failed", "err", sharedErr)
			}
			h.answerCB(ctx, cq.ID, i18n.T(lang, "download.notyours"), true)
		case errors.Is(err, vidobridge.ErrNotOwner), errors.Is(err, vidobridge.ErrWrongContext):
			h.answerCB(ctx, cq.ID, i18n.T(lang, "download.notyours"), true)
		case errors.Is(err, vidobridge.ErrExpired):
			h.answerCB(ctx, cq.ID, i18n.T(lang, "download.expired"), true)
		default:
			h.log.Warn("enqueue vido job failed", "err", err)
			h.answerCB(ctx, cq.ID, i18n.T(lang, "download.unavailable"), true)
		}
		return
	}
	if state.Status == "failed" || state.Status == "delivery_unknown" {
		// The reason comes from a second lookup. Without one the job has failed
		// all the same: nothing is in progress, and there is nothing to watch.
		stageCtx, stageCancel := context.WithTimeout(ctx, 3*time.Second)
		current, _ := h.vido.JobStage(stageCtx, state.JobID)
		stageCancel()
		h.answerCB(ctx, cq.ID, i18n.T(lang, searchyDownloadErrorKey(current.MessageKey)), true)
		return
	}
	if state.Status == "delivered" {
		h.answerCB(ctx, cq.ID, i18n.T(lang, "download.delivered"), false)
		return
	}
	text := i18n.T(lang, "download.queued")
	if state.Status != "queued" {
		text = i18n.T(lang, "download.in_progress")
	}
	h.answerCB(ctx, cq.ID, text, false)
	h.watchDownload(ctx, state.JobID, msg.Chat.ID, topicOf(msg))
}

// jobWatches is the set of vido jobs whose progress shows as a chat action.
type jobWatches struct {
	mu   sync.Mutex
	jobs map[int64]struct{}
}

// maxJobWatches bounds the pollers. A job past it is still delivered, only
// without the "sending video" hint.
const maxJobWatches = 256

func (w *jobWatches) begin(jobID int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, watched := w.jobs[jobID]; watched || len(w.jobs) >= maxJobWatches {
		return false
	}
	if w.jobs == nil {
		w.jobs = make(map[int64]struct{})
	}
	w.jobs[jobID] = struct{}{}
	return true
}

func (w *jobWatches) end(jobID int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.jobs, jobID)
}

const (
	watchInterval = 4 * time.Second
	// maxWatchFailures is how many failed polls in a row end a watch. The
	// notification worker reports the outcome either way.
	maxWatchFailures = 5
)

// watchDownload keeps a chat action up while vido works on a job. Everything a
// user has to learn about the job comes from the durable delivery and
// notification workers, so this may stop at any time.
func (h *Handlers) watchDownload(ctx context.Context, jobID, chatID int64, threadID int) {
	if !h.watches.begin(jobID) {
		return
	}
	go func() {
		defer h.watches.end(jobID)
		ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
		defer cancel()
		ticker := time.NewTicker(h.watchInterval)
		defer ticker.Stop()
		for failures := 0; ; {
			state, err := h.vido.JobStage(ctx, jobID)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				if failures++; failures == maxWatchFailures {
					h.log.Warn("vido job stage unavailable", "job_id", jobID, "failures", failures, "err", err)
					return
				}
			case state.Status == "failed" || state.Status == "delivery_unknown" || state.Status == "delivered":
				return
			default:
				failures = 0
				if err := h.api.SendChatAction(ctx, chatID, threadID, stageChatAction(state.ActivityStage)); telegramDefiniteFailure(err) {
					return // the bot was removed from the chat, or the topic is closed
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func searchyDownloadErrorKey(vidoKey string) string {
	switch vidoKey {
	case "error.unsupported_platform":
		return "download.unsupported"
	case "error.file_too_large":
		return "download.too_large"
	case "error.drm_protected":
		return "download.drm"
	case "error.auth_required":
		return "download.auth_required"
	case "error.rate_limited":
		return "download.rate_limited"
	case "error.download_timeout":
		return "download.timeout"
	case "error.content_not_found":
		return "download.not_found"
	case "error.audio_only":
		return "download.audio_only"
	case "audio.not_found":
		return "download.audio_not_found"
	case "audio.failed":
		return "download.audio_failed"
	default:
		return "download.failed"
	}
}

func stageChatAction(stage string) string {
	switch stage {
	case "uploading_photo":
		return tg.ChatActionUploadPhoto
	case "uploading_audio":
		return tg.ChatActionUploadVoice
	case "uploading_document":
		return tg.ChatActionUploadDocument
	default:
		return tg.ChatActionUploadVideo
	}
}

func deliveryErrorReason(err error) string {
	return fmt.Sprintf("telegram_%T", err)
}
