package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/i18n"
	vidobridge "searchy/internal/vido"
)

// drainTimes is how long after a stop signal the vido workers go on with what
// they have claimed, each counted from the signal. Until begin they start further
// operations. Until send the one under way may finish. Until record its outcome
// is written to core. cmd/bot waits 20 seconds before it closes the database.
var drainTimes = struct{ begin, send, record time.Duration }{6 * time.Second, 12 * time.Second, 18 * time.Second}

// drain holds the contexts of a worker's stages. All of them outlive the bot's
// own context, which only says when to stop claiming.
type drain struct{ begin, send, record context.Context }

func newDrain(ctx context.Context) (d drain, release func()) {
	all, release := context.WithCancel(context.WithoutCancel(ctx))
	outlive := func(grace time.Duration) context.Context {
		stage, cancel := context.WithCancel(all)
		context.AfterFunc(ctx, func() {
			sleep(stage, grace)
			cancel()
		})
		return stage
	}
	return drain{begin: outlive(drainTimes.begin), send: outlive(drainTimes.send), record: outlive(drainTimes.record)}, release
}

const maxClaimInterval = 15 * time.Second

// claimInterval is how often an idle worker looks for work.
var claimInterval = time.Second

// claimPace spaces the claims of a worker, further apart while core does not
// answer. It logs when that starts and when it ends, not every attempt.
type claimPace struct {
	log      *slog.Logger
	worker   string
	failures int
	since    time.Time
}

// next takes the outcome of a claim and returns the wait before the next one.
func (p *claimPace) next(err error) time.Duration {
	if err == nil {
		if p.failures > 0 {
			p.log.Info("vido bridge answers again", "worker", p.worker,
				"failed_claims", p.failures, "after", time.Since(p.since).Round(time.Second).String())
		}
		p.failures = 0
		return claimInterval
	}
	if p.failures == 0 {
		p.since = time.Now()
		p.log.Warn("vido bridge does not answer", "worker", p.worker, "err", err)
	}
	p.failures++
	return min(claimInterval<<min(p.failures, 10), maxClaimInterval)
}

// sleep waits and reports whether ctx is still alive.
func sleep(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err() == nil
}

// RunDeliveryWorker claims transport-neutral plans from core and executes only
// the whitelisted Telegram operations validated by searchy. When ctx ends it
// claims nothing more and finishes the delivery it has, see drainTimes.
//
// No file is sent twice without somebody asking for it. Core has every operation
// recorded as "sending" before Telegram hears of it, and never hands out a job
// with such an operation: it becomes delivery_unknown, which offers a button.
func (h *Handlers) RunDeliveryWorker(ctx context.Context) {
	if h.vido == nil || !h.vido.Ready() {
		return
	}
	host, _ := os.Hostname()
	workerID := fmt.Sprintf("%s:%d", host, os.Getpid())
	h.log.Info("vido delivery worker started", "worker", workerID)
	defer h.log.Info("vido delivery worker stopped", "worker", workerID)

	stages, release := newDrain(ctx)
	defer release()
	pace := claimPace{log: h.log, worker: "delivery"}
	for ctx.Err() == nil {
		// Not cancelled with ctx: core may have leased the job already, and
		// then nobody would touch it for fifteen minutes.
		delivery, err := h.vido.ClaimDelivery(context.WithoutCancel(ctx), workerID, 900)
		switch {
		case delivery != nil:
			pace.next(nil)
			if err != nil {
				h.log.Warn("undecodable vido delivery plan", "job_id", delivery.JobID, "err", err)
				h.rejectDelivery(stages, workerID, delivery.JobID)
			} else {
				h.deliverPlan(stages, workerID, delivery)
			}
		case ctx.Err() != nil || !sleep(ctx, pace.next(err)):
			return
		}
	}
}

// RunNotificationWorker durably delivers terminal processing status after a
// searchy restart. Chat actions remain best-effort; failures and explicit
// delivery-unknown retry controls do not live only in process memory.
func (h *Handlers) RunNotificationWorker(ctx context.Context) {
	if h.vido == nil || !h.vido.Ready() {
		return
	}
	host, _ := os.Hostname()
	workerID := fmt.Sprintf("%s:%d:notify", host, os.Getpid())
	stages, release := newDrain(ctx)
	defer release()
	pace := claimPace{log: h.log, worker: "notification"}
	for ctx.Err() == nil {
		n, err := h.vido.ClaimNotification(context.WithoutCancel(ctx), workerID, 120)
		switch {
		case n != nil:
			pace.next(nil)
			h.settleNotification(stages, workerID, n)
		case ctx.Err() != nil || !sleep(ctx, pace.next(err)):
			return
		}
	}
}

func (h *Handlers) settleNotification(stages drain, workerID string, n *vidobridge.Notification) {
	if stages.begin.Err() != nil {
		return // the next process gets it in two minutes
	}
	err := h.deliverNotification(stages.send, n)
	if err != nil {
		h.log.Warn("deliver vido notification failed", "job_id", n.JobID, "status", n.Status, "err", err)
		if !undeliverable(err) {
			return
		}
	}
	if err := retryBridgeCommit(stages.record, commitRetries, func(ctx context.Context) error {
		return h.vido.AckNotification(ctx, workerID, n.JobID, n.Status)
	}); err != nil {
		h.log.Warn("ack vido notification failed", "job_id", n.JobID, "err", err)
	}
}

var errNoRetryContext = errors.New("delivery_unknown notification is missing retry context")

// undeliverable reports that a notification can never arrive: Telegram refused
// it for this chat, or the message its button belongs on is gone. The bridge
// hands out an unacknowledged notification again every two minutes for good, so
// such a one is acknowledged. A refused token (401, 404) says nothing about the
// notification.
func undeliverable(err error) bool {
	var apiErr *tg.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPStatus() == http.StatusBadRequest || apiErr.HTTPStatus() == http.StatusForbidden
	}
	return errors.Is(err, errNoRetryContext)
}

func (h *Handlers) deliverNotification(ctx context.Context, n *vidobridge.Notification) error {
	lang := i18n.Resolve(n.Language)
	if n.Status == "delivery_unknown" {
		if n.OriginMessageID == 0 || n.RetryToken == "" {
			return errNoRetryContext
		}
		return h.api.EditMessageReplyMarkup(ctx, n.TargetChatID, int64(n.OriginMessageID),
			&tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{{{
				Text: i18n.T(lang, "download.retry_button"), CallbackData: retryCallbackPrefix + n.RetryToken,
			}}}})
	}
	_, err := h.api.SendReply(ctx, n.TargetChatID, 0, n.TargetThreadID,
		i18n.T(lang, searchyDownloadErrorKey(n.MessageKey)), nil)
	return err
}

func (h *Handlers) rejectDelivery(stages drain, workerID string, jobID int64) {
	if err := retryBridgeCommit(stages.record, commitRetries, func(ctx context.Context) error {
		return h.vido.RejectDelivery(ctx, workerID, jobID, "invalid_delivery_plan")
	}); err != nil {
		h.log.Warn("reject vido delivery plan failed", "job_id", jobID, "err", err)
	}
}

func (h *Handlers) deliverPlan(stages drain, workerID string, delivery *vidobridge.Delivery) {
	if err := vidobridge.ValidatePlan(delivery.Plan, delivery.JobID, h.sharedCacheRoot); err != nil {
		h.log.Warn("rejected vido delivery plan", "job_id", delivery.JobID, "err", err)
		h.rejectDelivery(stages, workerID, delivery.JobID)
		return
	}
	stopHeartbeat := h.keepLease(stages.record, workerID, delivery.JobID, leaseRenewal)
	defer stopHeartbeat()

	delivered := make(map[string]struct{}, len(delivery.DeliveredOps))
	for _, id := range delivery.DeliveredOps {
		delivered[id] = struct{}{}
	}

	for _, op := range delivery.Plan.Operations {
		if _, ok := delivered[op.OperationID]; ok {
			continue
		}
		if stages.begin.Err() != nil {
			// The bot is going down and nothing is being sent right now. A short
			// lease lets the next process go on from this operation.
			stopHeartbeat()
			if err := h.vido.RenewDelivery(stages.record, workerID, delivery.JobID, handOverLease); err != nil {
				h.log.Warn("hand over vido delivery failed", "job_id", delivery.JobID, "err", err)
			}
			return
		}
		if err := retryBridgeCommit(stages.record, commitRetries, func(ctx context.Context) error {
			return h.vido.BeginOperation(ctx, workerID, delivery.JobID, op)
		}); err != nil {
			h.log.Warn("begin vido Telegram operation failed", "job_id", delivery.JobID, "operation", op.OperationID, "err", err)
			return
		}
		messages, err := h.sendOperation(stages.send, delivery, op)
		if err != nil {
			if sources := invalidFileIDSources(op, err); len(sources) > 0 {
				for _, source := range sources {
					_ = h.vido.InvalidateFileRef(stages.record, source)
				}
				h.failOperation(stages.record, workerID, delivery.JobID, op, "invalid_file_id", false)
				return
			}
			unknown := !telegramDefiniteFailure(err)
			h.failOperation(stages.record, workerID, delivery.JobID, op, deliveryErrorReason(err), unknown)
			h.log.Warn("vido Telegram operation failed", "job_id", delivery.JobID, "operation", op.OperationID, "unknown", unknown, "err", err)
			return
		}

		refs := operationFileRefs(op, messages)
		messageID := 0
		if len(messages) > 0 {
			messageID = int(messages[0].MessageID)
		}
		if err := h.ackOperationWithRetry(stages.record, workerID, delivery.JobID, op, messageID, refs); err != nil {
			h.log.Warn("ack vido operation failed", "job_id", delivery.JobID, "operation", op.OperationID, "err", err)
			// begin_searchy_operation durably recorded "sending" before Telegram.
			// If ACK did not commit, lease recovery turns it into delivery_unknown;
			// if ACK did commit but its response was lost, the next claim observes
			// delivered and finishes without sending the media again.
			return
		}
	}
	if err := retryBridgeCommit(stages.record, commitRetries, func(ctx context.Context) error {
		return h.vido.FinishDelivery(ctx, workerID, delivery.JobID)
	}); err != nil {
		h.log.Warn("finish vido delivery failed", "job_id", delivery.JobID, "err", err)
	}
}

const (
	// leaseRenewal is well under the fifteen minutes a lease lasts, so several
	// renewals can fail before it runs out.
	leaseRenewal = time.Minute
	// handOverLease is the shortest lease core gives, in seconds.
	handOverLease = 30
)

// keepLease renews the lease of a job until the returned stop is called. stop
// waits for a renewal under way instead of cancelling it: core could still carry
// that one out, after the lease was set to something else.
func (h *Handlers) keepLease(ctx context.Context, workerID string, jobID int64, every time.Duration) (stop func()) {
	wanted, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for sleep(wanted, every) {
			// A failure does not end it: an upload can outlast a restart of core.
			if err := h.vido.RenewDelivery(ctx, workerID, jobID, 900); err != nil && ctx.Err() == nil {
				h.log.Warn("renew vido delivery lease failed", "job_id", jobID, "err", err)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (h *Handlers) ackOperationWithRetry(ctx context.Context, workerID string, jobID int64, op vidobridge.Operation, messageID int, refs []vidobridge.FileRef) error {
	return retryBridgeCommit(ctx, commitRetries, func(ctx context.Context) error {
		return h.vido.AckOperation(ctx, workerID, jobID, op, messageID, refs)
	})
}

// failOperation records that an operation did not go through. Without the record
// the user learns of it only when the lease runs out, fifteen minutes later.
func (h *Handlers) failOperation(ctx context.Context, workerID string, jobID int64, op vidobridge.Operation, reason string, unknown bool) {
	if err := retryBridgeCommit(ctx, commitRetries, func(ctx context.Context) error {
		return h.vido.FailOperation(ctx, workerID, jobID, op, reason, unknown)
	}); err != nil {
		h.log.Warn("record vido delivery failure failed", "job_id", jobID, "err", err)
	}
}

// commitRetries are the waits between attempts to record a delivery step.
var commitRetries = []time.Duration{time.Second, 2 * time.Second}

// retryBridgeCommit records something that has already happened, so ctx is the
// record stage of a drain and not the bot's own context.
func retryBridgeCommit(
	ctx context.Context,
	retryDelays []time.Duration,
	commit func(context.Context) error,
) error {
	var last error
	for attempt := 0; ; attempt++ {
		commitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		last = commit(commitCtx)
		cancel()
		if last == nil {
			return nil
		}
		if attempt >= len(retryDelays) {
			return last
		}
		if !sleep(ctx, retryDelays[attempt]) {
			return last
		}
	}
}

func (h *Handlers) sendOperation(ctx context.Context, delivery *vidobridge.Delivery, op vidobridge.Operation) ([]tg.Message, error) {
	chatID, threadID := delivery.TargetChatID, delivery.TargetThreadID
	markup := operationMarkup(op.Buttons)
	// A plan's captions arrive in a field named caption_html and its text is
	// vido's own; the client sends both as HTML, like everything else here.
	caption := tg.CaptionOptions{ThreadID: threadID, Caption: op.CaptionHTML, Markup: markup}
	send := func() ([]tg.Message, error) {
		switch op.Type {
		case "video":
			msg, err := h.api.SendVideo(ctx, chatID, inputFile(*op.Source), tg.VideoOptions{
				CaptionOptions:    caption,
				Width:             op.Width,
				Height:            op.Height,
				Duration:          op.Duration,
				SupportsStreaming: op.SupportsStreaming,
			})
			return oneMessage(msg, err), err
		case "photo":
			msg, err := h.api.SendPhoto(ctx, chatID, inputFile(*op.Source), caption)
			return oneMessage(msg, err), err
		case "audio":
			msg, err := h.api.SendAudio(ctx, chatID, inputFile(*op.Source), tg.AudioOptions{
				CaptionOptions: caption,
				Duration:       op.Duration,
				Performer:      op.Performer,
				Title:          op.Title,
			})
			return oneMessage(msg, err), err
		case "document":
			msg, err := h.api.SendDocument(ctx, chatID, inputFile(*op.Source), tg.DocumentOptions{
				CaptionOptions:              caption,
				DisableContentTypeDetection: op.DisableContentTypeDetection,
			})
			return oneMessage(msg, err), err
		case "media_group":
			media := make([]tg.InputMedia, 0, len(op.Media))
			for _, item := range op.Media {
				switch item.Type {
				case "photo":
					media = append(media, tg.InputMediaPhoto{Media: inputFile(item.Source)})
				case "video":
					media = append(media, tg.InputMediaVideo{Media: inputFile(item.Source), SupportsStreaming: true})
				case "document":
					media = append(media, tg.InputMediaDocument{Media: inputFile(item.Source), DisableContentTypeDetection: true})
				}
			}
			return h.api.SendMediaGroup(ctx, chatID, media, tg.MediaGroupOptions{ThreadID: threadID})
		case "text":
			msg, err := h.api.SendTextWithPreview(ctx, chatID, threadID, op.Text,
				&tg.LinkPreviewOptions{IsDisabled: op.DisableWebPagePreview}, markup)
			return oneMessage(msg, err), err
		default:
			return nil, fmt.Errorf("operation type not validated")
		}
	}
	for {
		messages, err := send()
		if !tg.IsTooManyRequests(err) {
			return messages, err
		}
		wait := tg.RetryAfter(err)
		if wait <= 0 {
			wait = time.Second
		}
		h.log.Info("Telegram rate limit", "job_id", delivery.JobID, "operation", op.OperationID, "retry_after", wait.String())
		if !sleep(ctx, wait) {
			return nil, ctx.Err()
		}
	}
}

// inputFile turns a validated plan source into what the client sends. A
// local_file_uri names a file in the shared cache that the local Bot API
// server mounts too, so the server opens it instead of receiving an upload —
// and the client refuses that against Telegram's own endpoint, where it could
// never work, instead of letting it come back as a bad file identifier.
func inputFile(source vidobridge.Source) tg.InputFile {
	if source.Kind == "local_file_uri" {
		return tg.InputFileLocal{Path: strings.TrimPrefix(source.Value, "file://")}
	}
	return tg.InputFileString{Data: source.Value}
}

func operationMarkup(buttons []vidobridge.Button) *tg.InlineKeyboardMarkup {
	if len(buttons) == 0 {
		// A nil keyboard means "send no reply_markup at all". An empty one
		// would serialize as reply_markup=null, which the local Bot API
		// rejects instead of ignoring.
		return nil
	}
	rows := make([][]tg.InlineKeyboardButton, 0, len(buttons))
	for _, button := range buttons {
		item := tg.InlineKeyboardButton{Text: button.Text}
		if button.Type == "audio" {
			item.CallbackData = audioCallbackPrefix + button.Token
		} else {
			item.URL = button.URL
		}
		rows = append(rows, []tg.InlineKeyboardButton{item})
	}
	return &tg.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// oneMessage wraps a single send's result. A failed send hands back a zero
// Message, which must never be read as a delivered one when the caller goes
// looking for a file_id in it.
func oneMessage(message tg.Message, err error) []tg.Message {
	if err != nil || message.MessageID == 0 {
		return nil
	}
	return []tg.Message{message}
}

func operationFileRefs(op vidobridge.Operation, messages []tg.Message) []vidobridge.FileRef {
	refs := make([]vidobridge.FileRef, 0, len(messages))
	if op.Type == "media_group" {
		for i, message := range messages {
			if i >= len(op.Media) {
				break
			}
			if ref, ok := messageFileRef(op.Media[i].Source, op.Media[i].Type, message); ok {
				refs = append(refs, ref)
			}
		}
		return refs
	}
	if op.Source != nil && len(messages) > 0 {
		if ref, ok := messageFileRef(*op.Source, op.Type, messages[0]); ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func messageFileRef(source vidobridge.Source, kind string, message tg.Message) (vidobridge.FileRef, bool) {
	if source.Kind != "local_file_uri" || source.ContentKey == "" || source.VariantKey == "" {
		return vidobridge.FileRef{}, false
	}
	ref := vidobridge.FileRef{ContentKey: source.ContentKey, VariantKey: source.VariantKey, SendKind: kind, ItemIndex: source.ItemIndex}
	switch kind {
	case "video":
		if message.Video != nil {
			ref.FileID, ref.FileUniqueID = message.Video.FileID, message.Video.FileUniqueID
		}
	case "photo":
		if n := len(message.Photo); n > 0 {
			ref.FileID, ref.FileUniqueID = message.Photo[n-1].FileID, message.Photo[n-1].FileUniqueID
		}
	case "audio":
		if message.Audio != nil {
			ref.FileID, ref.FileUniqueID = message.Audio.FileID, message.Audio.FileUniqueID
		}
	case "document":
		if message.Document != nil {
			ref.FileID, ref.FileUniqueID = message.Document.FileID, message.Document.FileUniqueID
		}
	}
	return ref, ref.FileID != ""
}

func invalidFileIDSources(op vidobridge.Operation, err error) []string {
	if !badRequest(err) {
		return nil
	}
	text := strings.ToLower(err.Error())
	if !strings.Contains(text, "file") || (!strings.Contains(text, "identifier") && !strings.Contains(text, "file_id")) {
		return nil
	}
	values := make([]string, 0, len(op.Media)+1)
	if op.Source != nil && op.Source.Kind == "telegram_file_id" {
		values = append(values, op.Source.Value)
	}
	for _, item := range op.Media {
		if item.Source.Kind == "telegram_file_id" {
			values = append(values, item.Source.Value)
		}
	}
	return values
}

// telegramDefiniteFailure reports an answer that says the send did not happen
// and would not happen on a retry either. Anything else — a dropped
// connection, a 5xx, a timeout — may still have been delivered, and the job has
// to be recorded as delivery_unknown rather than failed.
func telegramDefiniteFailure(err error) bool {
	var apiErr *tg.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.HTTPStatus() {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

func badRequest(err error) bool {
	var apiErr *tg.APIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus() == http.StatusBadRequest
}
