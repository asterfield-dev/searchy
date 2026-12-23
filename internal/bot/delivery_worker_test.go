package bot

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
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
			h.deliverPlan(stagesOf(t, context.Background()), "worker", textDelivery())
			if sent != 1 {
				t.Errorf("sent %d times", sent)
			}
			if n := postgres.count(tt.last); n != 2 {
				t.Errorf("%s ran %d times, want a failure and a success", tt.last, n)
			}
		})
	}
}

// journal keeps the order in which core and Telegram were told things.
type journal struct {
	mu     sync.Mutex
	events []string
}

func (j *journal) add(event string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events = append(j.events, event)
}

func (j *journal) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return strings.Join(j.events, " ")
}

const planJSON = `{"version":1,"job_id":5,"operations":[
	{"operation_id":"op-1","type":"photo","source":{"kind":"telegram_file_id","value":"file"}},
	{"operation_id":"op-2","type":"text","text":"hello"}]}`

// The stop signal arrives at every point of a delivery in turn. What was started
// has to finish or be recorded, and no operation may reach Telegram twice: core
// hands a job out again only when none of its operations is left "sending".
func TestStopSignalDuringADelivery(t *testing.T) {
	quickCommits(t)
	before := drainTimes
	t.Cleanup(func() { drainTimes = before })
	const never = "never"
	for _, tt := range []struct {
		name  string
		at    string        // the event the signal arrives with
		send  time.Duration // how long Telegram takes over an operation
		begin time.Duration // the window for further operations
		want  string
	}{
		{"no signal", never, 0, time.Minute, "claim begin send ack begin send ack finish claim"},
		{"while claiming", "claim", 0, time.Minute, "claim begin send ack begin send ack finish"},
		{"while sending", "send", 50 * time.Millisecond, time.Minute, "claim begin send ack begin send ack finish"},
		{"with no time for the second operation", "send", 50 * time.Millisecond, time.Millisecond, "claim begin send ack handover"},
		{"with no time for the first either", "claim", 0, 0, "claim handover"},
		{"while a send hangs", "send", time.Minute, time.Minute, "claim begin send unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			drainTimes.begin, drainTimes.send, drainTimes.record = tt.begin, 300*time.Millisecond, 600*time.Millisecond
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			var events journal
			arrive := func(event string) {
				events.add(event)
				if event == tt.at {
					stop()
					time.Sleep(20 * time.Millisecond) // let the signal get through first
				}
			}
			claimed := false
			postgres := newFakePostgres(t, func(sql string) ([]string, error) {
				switch {
				case strings.Contains(sql, "claim_searchy_delivery"):
					if arrive("claim"); claimed {
						stop()
						return nil, nil
					}
					claimed = true
					return []string{"5", "7", "42", "3", "10", planJSON, "{}"}, nil
				case strings.Contains(sql, "begin_searchy_operation"):
					arrive("begin")
				case strings.Contains(sql, "ack_searchy_operation"):
					arrive("ack")
				case strings.Contains(sql, "fail_searchy_operation"):
					event := "failed"
					if strings.Contains(sql, "'t'") { // delivery_unknown
						event = "unknown"
					}
					arrive(event)
				case strings.Contains(sql, "finish_searchy_delivery"):
					arrive("finish")
				case strings.Contains(sql, "renew_searchy_delivery"):
					if !strings.Contains(sql, "30") {
						t.Errorf("handed over with %s", sql)
					}
					arrive("handover")
				}
				return []string{"true"}, nil
			})
			release := make(chan struct{})
			api := telegramTestServer(t, func(string, map[string]string) {
				arrive("send")
				select {
				case <-time.After(tt.send):
				case <-release:
				}
			})
			defer api.Close()
			defer close(release)
			h := &Handlers{api: newTestClient(t, api.URL), vido: postgres.bridge(t), log: discardLogger(), sharedCacheRoot: t.TempDir()}
			start := time.Now()
			h.RunDeliveryWorker(ctx)
			if got := events.String(); got != tt.want {
				t.Errorf("events:\n got %s\nwant %s", got, tt.want)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("the worker took %v to stop", took)
			}
		})
	}
}

// Whatever hangs, the workers have to be gone before cmd/bot closes the pools.
func TestDrainEndsBeforeThePoolsClose(t *testing.T) {
	const cmdWaits = 20 * time.Second // drainTimeout in cmd/bot/main.go
	if drainTimes.begin >= drainTimes.send || drainTimes.send >= drainTimes.record || drainTimes.record >= cmdWaits {
		t.Fatalf("stages = %+v, all to fit in %v", drainTimes, cmdWaits)
	}

	quickCommits(t)
	before := drainTimes
	t.Cleanup(func() { drainTimes = before })
	drainTimes.begin, drainTimes.send, drainTimes.record = 50*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	postgres := newFakePostgres(t, func(sql string) ([]string, error) {
		if strings.Contains(sql, "begin_searchy_operation") {
			return []string{"true"}, nil
		}
		return nil, errHang // core stops answering before the outcome is in
	})
	api := telegramTestServer(t, func(string, map[string]string) { stop() })
	defer api.Close()
	h := &Handlers{api: newTestClient(t, api.URL), vido: postgres.bridge(t), log: discardLogger(), sharedCacheRoot: t.TempDir()}
	start := time.Now()
	h.deliverPlan(stagesOf(t, ctx), "worker", textDelivery())
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the delivery held on for %v", took)
	}
}

func TestNotificationSurvivesTheStopSignal(t *testing.T) {
	quickCommits(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	claim := once([]string{"5", "7", "42", "3", "10", "failed", "error.other", "en", strings.Repeat("r", 32)})
	postgres := newFakePostgres(t, func(sql string) ([]string, error) {
		if strings.Contains(sql, "claim_searchy_notification") {
			return claim(), nil
		}
		return []string{"true"}, nil
	})
	api := telegramTestServer(t, func(string, map[string]string) {
		stop()
		time.Sleep(50 * time.Millisecond)
	})
	defer api.Close()
	h := &Handlers{api: newTestClient(t, api.URL), vido: postgres.bridge(t), log: discardLogger()}
	h.RunNotificationWorker(ctx)
	if claims, acks := postgres.count("claim_searchy_notification"), postgres.count("ack_searchy_notification"); claims != 1 || acks != 1 {
		t.Errorf("%d claims and %d acknowledgements, want one of each", claims, acks)
	}
}

func stagesOf(t *testing.T, ctx context.Context) drain {
	t.Helper()
	stages, release := newDrain(ctx)
	t.Cleanup(release)
	return stages
}

// The rejection is written even when the bot has just been told to stop, or the
// job would come back in fifteen minutes to be rejected again.
func TestInvalidPlanIsRejectedUnsent(t *testing.T) {
	postgres := newFakePostgres(t, func(string) ([]string, error) { return []string{"true"}, nil })
	ctx, stop := context.WithCancel(context.Background())
	stop()
	h, calls := newGridHandlers(t)
	h.vido, h.sharedCacheRoot = postgres.bridge(t), t.TempDir()
	delivery := textDelivery()
	delivery.Plan.Version = 99
	h.deliverPlan(stagesOf(t, ctx), "worker", delivery)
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
	stop := h.keepLease(context.Background(), "worker", 5, time.Millisecond)
	eventually(t, "a renewal after the failed one", func() bool { return renewals.Load() >= 3 })
	stop()
	after := renewals.Load()
	time.Sleep(20 * time.Millisecond)
	if renewals.Load() != after {
		t.Error("the lease was renewed after stop")
	}
}

// While core was down, each worker warned every second.
func TestClaimsBackOffAndLogOnlyTheChange(t *testing.T) {
	logs := &logBuffer{}
	pace := claimPace{log: logs.logger(), worker: "delivery"}
	if wait := pace.next(nil); wait != claimInterval || logs.String() != "" {
		t.Fatalf("an idle worker waits %v and logs %q", wait, logs.String())
	}
	down := errors.New("connection refused")
	var waits []time.Duration
	for range 100 {
		waits = append(waits, pace.next(down))
	}
	if want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, maxClaimInterval, maxClaimInterval}; !slices.Equal(waits[:5], want) || waits[99] != maxClaimInterval {
		t.Errorf("waits = %v ... %v", waits[:5], waits[99])
	}
	if wait := pace.next(nil); wait != claimInterval {
		t.Errorf("wait after the outage = %v", wait)
	}
	pace.next(nil)
	if lines := logs.lines(t, "vido bridge does not answer"); len(lines) != 1 || lines[0]["err"] != "connection refused" {
		t.Errorf("outage logged as %v", lines)
	}
	if lines := logs.lines(t, "vido bridge answers again"); len(lines) != 1 || lines[0]["failed_claims"] != 100.0 {
		t.Errorf("recovery logged as %v", lines)
	}
	pace.next(down)
	if n := len(logs.lines(t, "vido bridge does not answer")); n != 2 {
		t.Errorf("a second outage left %d lines in all, want 2", n)
	}
}

func TestWorkersKeepClaimingThroughAnOutage(t *testing.T) {
	before := claimInterval
	claimInterval = time.Millisecond
	t.Cleanup(func() { claimInterval = before })
	var claims atomic.Int32
	postgres := newFakePostgres(t, func(string) ([]string, error) {
		if claims.Add(1) <= 5 {
			return nil, errors.New("the database system is starting up")
		}
		return nil, nil
	})
	logs := &logBuffer{}
	h := &Handlers{vido: postgres.bridge(t), log: logs.logger()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.RunNotificationWorker(ctx) }()
	eventually(t, "core to be back", func() bool { return len(logs.lines(t, "vido bridge answers again")) == 1 })
	cancel()
	<-done
	if n := len(logs.lines(t, "vido bridge does not answer")); n != 1 {
		t.Errorf("one outage logged %d times", n)
	}
}

func TestWorkersStopWithoutAWord(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	postgres := newFakePostgres(t, func(string) ([]string, error) {
		<-ctx.Done() // the signal comes while core is working on the claim
		return nil, errors.New("terminating connection due to administrator command")
	})
	logs := &logBuffer{}
	h := &Handlers{vido: postgres.bridge(t), log: logs.logger()}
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

// Nothing is in progress any more, and there is nothing to watch.
func TestDownloadButtonOfADeliveredJobSaysSo(t *testing.T) {
	postgres := newFakePostgres(t, func(string) ([]string, error) { return []string{"5", "delivered", "-"}, nil })
	h, calls := newGridHandlers(t)
	h.vido = postgres.bridge(t)
	h.onCallback(context.Background(), &tg.CallbackQuery{
		ID: "again", Data: videoCallbackPrefix + strings.Repeat("a", 32), From: tg.User{ID: 7},
		Message: &tg.Message{MessageID: 10, Chat: tg.Chat{ID: 42, Type: tg.ChatPrivate}},
	})
	if fields := receiveTelegramCall(t, calls, "answerCallbackQuery"); fields["text"] != i18n.T("en", "download.delivered") {
		t.Errorf("answer = %v", fields)
	}
	if h.watches.len() != 0 {
		t.Error("a delivered job is being watched")
	}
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
