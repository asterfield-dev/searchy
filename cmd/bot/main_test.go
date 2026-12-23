package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/config"
)

func TestLogLevel(t *testing.T) {
	for value, want := range map[string]slog.Level{
		"":       slog.LevelInfo,
		"debug":  slog.LevelDebug,
		" INFO ": slog.LevelInfo,
		"Warn":   slog.LevelWarn,
		"error":  slog.LevelError,
	} {
		if got, err := logLevel(value); err != nil || got != want {
			t.Errorf("logLevel(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	if got, err := logLevel("verbose"); err == nil || got != slog.LevelInfo {
		t.Errorf("logLevel(\"verbose\") = %v, %v; want info and an error", got, err)
	}
}

// A database that comes up after the bot has to be picked up without a restart,
// and an outage must not fill the log.
func TestConnectDatabaseRetriesUntilItAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		start, calls := time.Now(), 0
		connectDatabase(t.Context(), logger, "core", func(context.Context) error {
			if calls++; calls < 9 {
				return errors.New("connection refused")
			}
			return nil
		})
		// 1+2+4+8+16+32+60+60 seconds between nine attempts.
		if waited := time.Since(start); calls != 9 || waited != 183*time.Second {
			t.Errorf("%d attempts in %v, want 9 in 3m3s", calls, waited)
		}
		if got := strings.Count(logs.String(), "core unavailable"); got != 1 {
			t.Errorf("%d warnings for one outage, want 1:\n%s", got, logs.String())
		}
		if !strings.Contains(logs.String(), "core connected") {
			t.Errorf("the recovery is not in the log:\n%s", logs.String())
		}
	})
}

func TestConnectDatabaseStopsWithTheProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		connectDatabase(ctx, slog.New(slog.DiscardHandler), "core", func(context.Context) error {
			return errors.New("connection refused")
		})
		if waited := time.Since(start); waited != 10*time.Second {
			t.Errorf("returned after %v, want 10s", waited)
		}
	})
}

func TestWaitForIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var group sync.WaitGroup
		group.Go(func() { time.Sleep(5 * time.Second) })
		if waitFor(&group, time.Second) {
			t.Error("a busy group was reported as finished")
		}
		if !waitFor(&group, time.Minute) {
			t.Error("a finished group was reported as busy")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A video handed over as a path takes as long as Telegram takes to receive it.
// Cut off after the ordinary 30 seconds, it arrives anyway while the bot offers
// the user a second copy.
func TestTelegramClientGivesFilesTimeToUpload(t *testing.T) {
	var left time.Duration
	api := telegramClient(&config.Config{BotToken: "test-token", TelegramBotAPIBaseURL: "http://bot-api.test"},
		slog.New(slog.DiscardHandler),
		tg.WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			deadline, _ := r.Context().Deadline()
			left = time.Until(deadline)
			return nil, errors.New("stub")
		})}))

	_, _ = api.SendVideo(t.Context(), 1, tg.InputFileLocal{Path: "/cache/video.mp4"}, tg.VideoOptions{})
	if left < 9*time.Minute {
		t.Errorf("a file send has %v, want about ten minutes", left)
	}
	_, _ = api.SendMessage(t.Context(), 1, "hi", nil)
	if left <= 0 || left > time.Minute {
		t.Errorf("a text send has %v, want at most a minute", left)
	}
}

func TestHealthPort(t *testing.T) {
	cases := map[string]string{
		"":               "8081",
		"8081":           "8081",
		":8081":          "8081",
		"0.0.0.0:9090":   "9090",
		"127.0.0.1:8081": "8081",
		"[::1]:7070":     "7070",
	}
	for in, want := range cases {
		if got := healthPort(in); got != want {
			t.Errorf("healthPort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRequiredMethods(t *testing.T) {
	base := requiredMethods(false)
	for _, m := range []string{"answerInlineQuery", "answerCallbackQuery", "deleteMessage", "editMessageMedia", "editMessageReplyMarkup", "editMessageText", "sendMessage", "sendPhoto"} {
		if !slices.Contains(base, m) {
			t.Errorf("base required methods missing %q", m)
		}
	}
	// Media sends are only reachable through the vido bridge; requiring them
	// without the bridge would refuse startup over a path never taken.
	for _, m := range []string{"sendVideo", "sendAudio", "sendDocument", "sendMediaGroup"} {
		if slices.Contains(base, m) {
			t.Errorf("bridge-off methods include %q", m)
		}
		if !slices.Contains(requiredMethods(true), m) {
			t.Errorf("bridge-on methods missing %q", m)
		}
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return strconv.Itoa(port)
}

func getHealthz(t *testing.T, addr string) map[string]any {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 50; attempt++ {
		resp, err := client.Get("http://" + addr + "/healthz")
		if err != nil {
			lastErr = err
			time.Sleep(20 * time.Millisecond)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz = %d, %v", resp.StatusCode, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("healthz is not JSON: %v (%s)", err, body)
		}
		return doc
	}
	t.Fatalf("health server never came up: %v", lastErr)
	return nil
}

func TestHealthServerReportsStatus(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	port := freePort(t)
	t.Setenv("HEALTH_ADDR", "127.0.0.1:"+port)

	srv := startHealthServer(logger, false, nil, "native", "searxng")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	doc := getHealthz(t, "127.0.0.1:"+port)
	if doc["ok"] != true {
		t.Errorf("ok = %v", doc["ok"])
	}
	if doc["vido_bridge"] != "disabled" {
		t.Errorf("vido_bridge = %v, want disabled", doc["vido_bridge"])
	}
	if doc["search_backend"] != "native" || doc["search_fallback"] != "searxng" {
		t.Errorf("backend fields = %v / %v", doc["search_backend"], doc["search_fallback"])
	}
	for _, key := range []string{"version", "commit", "built"} {
		if s, ok := doc[key].(string); !ok || s == "" {
			t.Errorf("healthz field %q = %v, want a non-empty string", key, doc[key])
		}
	}

	// The searxng backend has no fallback of its own: the field must say "none".
	port2 := freePort(t)
	t.Setenv("HEALTH_ADDR", "127.0.0.1:"+port2)
	second := startHealthServer(logger, true, nil, "searxng", "searxng")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = second.Shutdown(ctx)
	}()
	doc2 := getHealthz(t, "127.0.0.1:"+port2)
	if doc2["search_fallback"] != "none" {
		t.Errorf("searxng backend fallback = %v, want none", doc2["search_fallback"])
	}
	if doc2["vido_bridge"] != "degraded" {
		t.Errorf("bridge enabled but nil → vido_bridge = %v, want degraded", doc2["vido_bridge"])
	}
}

func TestRunHealthcheckExitCodes(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	port := freePort(t)
	t.Setenv("HEALTH_ADDR", "127.0.0.1:"+port)
	srv := startHealthServer(logger, false, nil, "native", "none")
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	getHealthz(t, "127.0.0.1:"+port) // wait until it answers
	if code := runHealthcheck(); code != 0 {
		t.Fatalf("runHealthcheck against a live server = %d, want 0", code)
	}

	// Nothing listening on this port: the probe must exit 1.
	dead := freePort(t)
	t.Setenv("HEALTH_ADDR", "127.0.0.1:"+dead)
	if code := runHealthcheck(); code != 1 {
		t.Fatalf("runHealthcheck against a dead port = %d, want 1", code)
	}
}
