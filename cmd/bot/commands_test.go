package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/asterfield-dev/tg"

	"searchy/internal/i18n"
)

type commandCall struct {
	scope    string
	language string
	commands []tg.BotCommand
}

// registerCommands publishes /start everywhere and /search in groups only, with
// per-language descriptions. Stub the Bot API and capture every call.
func TestRegisterCommandsScopesAndLocalization(t *testing.T) {
	var mu sync.Mutex
	var calls []commandCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/setMyCommands") {
			t.Errorf("unexpected method path %q", r.URL.Path)
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("bad body: %v", err)
		}
		var call commandCall
		if scope, ok := body["scope"].(map[string]any); ok {
			call.scope, _ = scope["type"].(string)
		}
		call.language, _ = body["language_code"].(string)
		if cmds, ok := body["commands"].([]any); ok {
			for _, c := range cmds {
				m := c.(map[string]any)
				call.commands = append(call.commands, tg.BotCommand{
					Command: m["command"].(string), Description: m["description"].(string),
				})
			}
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()

	api := tg.New("test-token", tg.WithAPIBase(server.URL))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registerCommands(context.Background(), api, logger)

	mu.Lock()
	defer mu.Unlock()
	// 3 default-scope calls + 2 per non-English language (15 × 2).
	wantCalls := 3 + 2*(len(i18n.LANGUAGE_OPTIONS)-1)
	if len(calls) != wantCalls {
		t.Fatalf("setMyCommands calls = %d, want %d", len(calls), wantCalls)
	}

	byScopeLang := map[string]commandCall{}
	for _, c := range calls {
		byScopeLang[c.scope+"|"+c.language] = c
	}

	// Default scope: private gets /start only, groups get /start + /search.
	defPrivate := byScopeLang["all_private_chats|"]
	if len(defPrivate.commands) != 1 || defPrivate.commands[0].Command != "start" {
		t.Fatalf("default private commands = %+v", defPrivate.commands)
	}
	defGroup := byScopeLang["all_group_chats|"]
	if len(defGroup.commands) != 2 || defGroup.commands[1].Command != "search" {
		t.Fatalf("default group commands = %+v", defGroup.commands)
	}
	if _, ok := byScopeLang["default|"]; !ok {
		t.Fatal("missing unscoped default command list")
	}

	// Localized overrides exist for every supported language and differ from
	// English (descriptions come from translations.json).
	for _, opt := range i18n.LANGUAGE_OPTIONS {
		if opt.Code == i18n.DefaultLang {
			continue
		}
		private := byScopeLang["all_private_chats|"+opt.Code]
		if len(private.commands) != 1 || private.commands[0].Command != "start" {
			t.Fatalf("lang %s private commands = %+v", opt.Code, private.commands)
		}
		if private.commands[0].Description != i18n.T(opt.Code, "cmd.start") {
			t.Errorf("lang %s /start description = %q, want the localized string", opt.Code, private.commands[0].Description)
		}
		// /search descriptions are real translations and differ from English
		// in every non-English locale (unlike /start, which may legitimately
		// stay "Menu" in fr/it/pl).
		grp := byScopeLang["all_group_chats|"+opt.Code]
		if len(grp.commands) != 2 || grp.commands[1].Description == defGroup.commands[1].Description {
			t.Errorf("lang %s /search description not localized: %+v", opt.Code, grp.commands)
		}
	}
}

// Shutdown or a dead Bot API must not turn into one warning per call.
func TestRegisterCommandsReportsFailuresOnce(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	api := tg.New("test-token", tg.WithAPIBase(server.URL))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	registerCommands(context.Background(), api, logger)
	if got := strings.Count(logs.String(), "\n"); got != 1 {
		t.Errorf("%d log lines, want 1:\n%s", got, logs.String())
	}

	logs.Reset()
	calls.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	registerCommands(ctx, api, logger)
	if calls.Load() != 0 || logs.Len() != 0 {
		t.Errorf("after shutdown: %d calls, log %q; want none", calls.Load(), logs.String())
	}
}
