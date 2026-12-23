package bot

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/i18n"
	vidobridge "searchy/internal/vido"
)

func TestDeliverNotification(t *testing.T) {
	h, calls := newGridHandlers(t)
	if err := h.deliverNotification(context.Background(), &vidobridge.Notification{
		TargetChatID: 42, TargetThreadID: 7, Status: "failed", MessageKey: "error.file_too_large", Language: "ru",
	}); err != nil {
		t.Fatal(err)
	}
	fields := receiveTelegramCall(t, calls, "sendMessage")
	if fields["text"] != i18n.T("ru", "download.too_large") || fields["chat_id"] != "42" || fields["message_thread_id"] != "7" {
		t.Errorf("failure notice = %v", fields)
	}

	token := strings.Repeat("r", 32)
	if err := h.deliverNotification(context.Background(), &vidobridge.Notification{
		TargetChatID: 42, OriginMessageID: 10, Status: "delivery_unknown", RetryToken: token, Language: "en",
	}); err != nil {
		t.Fatal(err)
	}
	if fields := receiveTelegramCall(t, calls, "editMessageReplyMarkup"); !strings.Contains(fields["reply_markup"], retryCallbackPrefix+token) {
		t.Errorf("no retry button: %v", fields)
	}

	if err := h.deliverNotification(context.Background(), &vidobridge.Notification{TargetChatID: 42, Status: "delivery_unknown"}); err == nil {
		t.Error("a retry without a token or a message passed for delivered")
	}
	expectNoCall(t, calls)
}

// once returns the row the first time and nothing after.
func once(row []string) func() []string {
	var given atomic.Bool
	return func() []string {
		if given.Swap(true) {
			return nil
		}
		return row
	}
}

// The bridge hands an unacknowledged notification out again every two minutes,
// with no end. One that can never arrive kept coming back, and each
// delivery_unknown left another retry intent in the database.
func TestNotificationsThatCannotArriveAreSettled(t *testing.T) {
	const missing = "0" // no origin message
	for _, tt := range []struct {
		name    string
		status  int // Telegram's answer
		job     string
		message string
		settled bool
	}{
		{"delivered", http.StatusOK, "failed", "10", true},
		{"bot was kicked", http.StatusForbidden, "failed", "10", true},
		{"card was deleted", http.StatusBadRequest, "delivery_unknown", "10", true},
		{"no card to put the button on", http.StatusOK, "delivery_unknown", missing, true},
		{"Telegram is down", http.StatusBadGateway, "failed", "10", false},
		{"token was revoked", http.StatusUnauthorized, "failed", "10", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claim := once([]string{"5", "7", "42", "3", tt.message, tt.job, "error.other", "en", strings.Repeat("r", 32)})
			drained := make(chan struct{}, 100)
			postgres := newFakePostgres(t, func(sql string) ([]string, error) {
				switch {
				case strings.Contains(sql, "claim_searchy_notification"):
					row := claim()
					if row == nil {
						drained <- struct{}{}
					}
					return row, nil
				case strings.Contains(sql, "ack_searchy_notification"):
					return []string{"true"}, nil
				}
				return nil, nil
			})
			api := telegramReplyServer(t, func(string, map[string]string) (int, string) { return tt.status, "refused" })
			defer api.Close()
			h := &Handlers{api: newTestClient(t, api.URL), vido: postgres.bridge(t), log: discardLogger()}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); h.RunNotificationWorker(ctx) }()
			select {
			case <-drained: // the first notification is dealt with by now
			case <-time.After(5 * time.Second):
				t.Error("the worker is stuck")
			}
			cancel()
			<-done
			if settled := postgres.count("ack_searchy_notification") == 1; settled != tt.settled {
				t.Errorf("acknowledged: %v, want %v", settled, tt.settled)
			}
		})
	}
}

func quickCommits(t *testing.T) {
	t.Helper()
	before := commitRetries
	commitRetries = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { commitRetries = before })
}

func textDelivery() *vidobridge.Delivery {
	return &vidobridge.Delivery{JobID: 5, TargetChatID: 42, Plan: vidobridge.DeliveryPlan{
		Version: 1, JobID: 5, Operations: []vidobridge.Operation{{OperationID: "op-1", Type: "text", Text: "hello"}},
	}}
}

// A step that is not recorded leaves the job "sending" until its lease ends, and
// the user without a word for fifteen minutes. One failed statement was enough.
func TestDeliveryStepsSurviveADatabaseHiccup(t *testing.T) {
	quickCommits(t)
	for _, tt := range []struct {
		name   string
		status int
		last   string // the statement that settles the job
	}{
		{"delivered", http.StatusOK, "finish_searchy_delivery"},
		{"refused", http.StatusForbidden, "fail_searchy_operation"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tried := map[string]bool{}
			postgres := newFakePostgres(t, func(sql string) ([]string, error) {
				name, _, _ := strings.Cut(sql, "(")
				if !tried[name] {
					tried[name] = true
					return nil, errors.New("connection to server was lost")
				}
				return []string{"true"}, nil
			})
			sent := 0
			api := telegramReplyServer(t, func(string, map[string]string) (int, string) { sent++; return tt.status, "Forbidden" })
			defer api.Close()
			h := &Handlers{api: newTestClient(t, api.URL), vido: postgres.bridge(t), log: discardLogger(), sharedCacheRoot: t.TempDir()}
			h.deliverPlan(context.Background(), "worker", textDelivery())
			if sent != 1 {
				t.Errorf("sent %d times", sent)
			}
			if n := postgres.count(tt.last); n != 2 {
				t.Errorf("%s ran %d times, want a failure and a success", tt.last, n)
			}
		})
	}
}

func TestDeliveryCutShortByAShutdownIsRecorded(t *testing.T) {
	quickCommits(t)
	postgres := newFakePostgres(t, func(string) ([]string, error) { return []string{"true"}, nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	api := telegramTestServer(t, func(string, map[string]string) {
		cancel()
		time.Sleep(50 * time.Millisecond)
	})
	defer api.Close()
	h := &Handlers{api: newTestClient(t, api.URL), vido: postgres.bridge(t), log: discardLogger(), sharedCacheRoot: t.TempDir()}
	h.deliverPlan(ctx, "worker", textDelivery())
	if postgres.count("fail_searchy_operation") != 1 {
		t.Error("the interrupted send was not recorded")
	}

	// Once the bot is going down, nothing new is marked as being sent.
	h.deliverPlan(ctx, "worker", textDelivery())
	if n := postgres.count("begin_searchy_operation"); n != 1 {
		t.Errorf("%d operations begun, want only the first", n)
	}
}

func TestInvalidPlanIsRejectedUnsent(t *testing.T) {
	postgres := newFakePostgres(t, func(string) ([]string, error) { return []string{"true"}, nil })
	h, calls := newGridHandlers(t)
	h.vido, h.sharedCacheRoot = postgres.bridge(t), t.TempDir()
	delivery := textDelivery()
	delivery.Plan.Version = 99
	h.deliverPlan(context.Background(), "worker", delivery)
	expectNoCall(t, calls)
	if postgres.count("reject_searchy_delivery") != 1 {
		t.Error("the plan was not rejected")
	}
}

// One failed heartbeat used to end them all. A long upload then lost its lease,
// and the job went to delivery_unknown while it was still being sent.
func TestLeaseRenewalOutlivesAFailure(t *testing.T) {
	var renewals atomic.Int32
	postgres := newFakePostgres(t, func(string) ([]string, error) {
		if renewals.Add(1) == 1 {
			return nil, errors.New("connection to server was lost")
		}
		return []string{"true"}, nil
	})
	h := &Handlers{vido: postgres.bridge(t), log: discardLogger()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.renewDeliveryLease(ctx, "worker", 5, time.Millisecond)
	eventually(t, "a renewal after the failed one", func() bool { return renewals.Load() >= 3 })
}

func TestAnOutageIsLoggedSparingly(t *testing.T) {
	var failures outage
	logged := 0
	for range 3600 { // an hour
		if failures.worthLogging() {
			logged++
		}
	}
	if logged != 3+60 {
		t.Errorf("%d lines for an hour, want %d", logged, 3+60)
	}
}

func TestWorkersStopWithoutAWord(t *testing.T) {
	postgres := newFakePostgres(t, func(string) ([]string, error) { return nil, errHang })
	logs := &logBuffer{}
	h := &Handlers{vido: postgres.bridge(t), log: logs.logger()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, 2)
	for _, run := range []func(context.Context){h.RunDeliveryWorker, h.RunNotificationWorker} {
		go func() { run(ctx); done <- struct{}{} }()
	}
	eventually(t, "both claims", func() bool { return postgres.count("claim_searchy") == 2 })
	cancel()
	for range 2 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("a worker outlived its context")
		}
	}
	if strings.Contains(logs.String(), `"WARN"`) {
		t.Errorf("a clean shutdown warned: %s", logs.String())
	}

	(&Handlers{}).RunDeliveryWorker(context.Background()) // without a bridge there is nothing to run
	(&Handlers{}).RunNotificationWorker(context.Background())
}

// The reason is looked up separately. When that lookup failed, the button said
// the download was in progress, and nothing more ever came.
func TestDownloadButtonOfAFailedJobSaysSo(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stage []string
		key   string
	}{
		{"with a reason", []string{"failed", "-", "-", "error.drm_protected", "false"}, "download.drm"},
		{"without one", nil, "download.failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			postgres := newFakePostgres(t, func(sql string) ([]string, error) {
				switch {
				case strings.Contains(sql, "enqueue_searchy_job"):
					return []string{"5", "failed", "-"}, nil
				case tt.stage != nil:
					return tt.stage, nil
				}
				return nil, errors.New("connection to server was lost")
			})
			h, calls := newGridHandlers(t)
			h.vido = postgres.bridge(t)
			h.onCallback(context.Background(), &tg.CallbackQuery{
				ID: "again", Data: videoCallbackPrefix + strings.Repeat("a", 32), From: tg.User{ID: 7},
				Message: &tg.Message{MessageID: 10, Chat: tg.Chat{ID: 42, Type: tg.ChatPrivate}},
			})
			fields := receiveTelegramCall(t, calls, "answerCallbackQuery")
			if fields["text"] != i18n.T("en", tt.key) || fields["show_alert"] != "true" {
				t.Errorf("answer = %v", fields)
			}
			if h.watches.len() != 0 {
				t.Error("a failed job is being watched")
			}
		})
	}
}
