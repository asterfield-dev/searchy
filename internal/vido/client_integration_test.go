package vido

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestBridgeOpenRecoversAfterDatabaseStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	bridge, err := Open(ctx, "postgres://searchy:unused@127.0.0.1:1/core")
	if err != nil {
		t.Fatalf("Open must initialize a reconnecting pool: %v", err)
	}
	defer bridge.Close()
	if !bridge.Ready() {
		t.Fatal("reconnecting bridge pool is not ready")
	}
}

func TestBridgeLeastPrivilegeLifecycle(t *testing.T) {
	databaseURL := os.Getenv("SEARCHY_BRIDGE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("requires disposable bridge Postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	bridge, err := Open(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	chatID := int64(-100515151)
	// Request keys are unique for good, so a second run needs its own.
	run := fmt.Sprintf("integration:%d:", time.Now().UnixNano())
	token, err := bridge.MintIntent(ctx, Intent{
		OwnerUserID:   515151,
		Kind:          "video",
		DeliveryMode:  "searchy_chat",
		SourceURL:     "https://example.com/video/515151",
		Platform:      "other",
		SourceSurface: "searchy_chat",
		OriginChatID:  &chatID,
		Username:      "searchy-bridge-test",
		FirstName:     "Searchy",
		TelegramLang:  "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 32 {
		t.Fatalf("token length = %d, want 32", len(token))
	}
	if err := bridge.BindIntentMessage(ctx, token, 515151, chatID, 91); err != nil {
		t.Fatal(err)
	}
	sharedToken, err := bridge.MintSharedDMIntent(ctx, SharedDMIntentArgs{
		SourceToken: token,
		Actor: User{
			ID:           616161,
			Username:     "shared-card-user",
			FirstName:    "Shared",
			LanguageCode: "en",
		},
		ChatID:    chatID,
		MessageID: 91,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sharedToken) != 32 || sharedToken == token {
		t.Fatalf("unexpected shared token: %q", sharedToken)
	}
	_, err = bridge.MintSharedDMIntent(ctx, SharedDMIntentArgs{
		SourceToken: token,
		Actor:       User{ID: 717171},
		ChatID:      chatID,
		MessageID:   92,
	})
	if !errors.Is(err, ErrWrongContext) {
		t.Fatalf("wrong shared-card context error = %v", err)
	}
	_, err = bridge.Enqueue(ctx, EnqueueArgs{
		Token: token, ActorID: 999999, ChatID: chatID, MessageID: 91,
		RequestKey: run + "wrong-owner",
	})
	if !errors.Is(err, ErrNotOwner) {
		t.Fatalf("wrong owner error = %v", err)
	}
	state, err := bridge.Enqueue(ctx, EnqueueArgs{
		Token: token, ActorID: 515151, ChatID: chatID, MessageID: 91,
		RequestKey: run + "searchy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "queued" || state.JobID <= 0 {
		t.Fatalf("unexpected state: %+v", state)
	}
	replay, err := bridge.Enqueue(ctx, EnqueueArgs{
		Token: token, ActorID: 515151, ChatID: chatID, MessageID: 91,
		RequestKey: run + "searchy-replay",
	})
	if err != nil || replay.JobID != state.JobID {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if _, err := bridge.pool.Exec(ctx, "SELECT count(*) FROM vido.bridge_jobs"); err == nil {
		t.Fatal("searchy_core unexpectedly read a private bridge table")
	}
}

func TestMintIntentsKeepsTheIntentsCoreAccepts(t *testing.T) {
	databaseURL := os.Getenv("SEARCHY_BRIDGE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("requires disposable bridge Postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bridge, err := Open(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	owner, chat := int64(515152), int64(-100515152)
	intents := make([]Intent, 12)
	for i := range intents {
		intents[i] = Intent{
			OwnerUserID: owner, Kind: "video", DeliveryMode: "searchy_chat",
			SourceURL: fmt.Sprintf("https://example.com/video/%d", i),
			Platform:  "other", SourceSurface: "searchy_chat", OriginChatID: &chat,
		}
	}
	usable := func(tokens []string, want int) {
		t.Helper()
		if len(tokens) != len(intents) {
			t.Fatalf("%d tokens for %d intents", len(tokens), len(intents))
		}
		seen := map[string]bool{"": true}
		for i, token := range tokens {
			if seen[token] {
				continue
			}
			seen[token] = true
			if err := bridge.BindIntentMessage(ctx, token, owner, chat, 100+i); err != nil {
				t.Errorf("token %d is not a stored intent: %v", i, err)
			}
		}
		if got := len(seen) - 1; got != want {
			t.Errorf("%d usable tokens, want %d", got, want)
		}
	}

	tokens, err := bridge.MintIntents(ctx, intents)
	if err != nil {
		t.Fatal(err)
	}
	usable(tokens, 12)

	intents[5].SourceURL = "" // core refuses an intent without a source
	tokens, err = bridge.MintIntents(ctx, intents)
	if err == nil {
		t.Error("the refused intent was not reported")
	}
	if len(tokens) == 12 && tokens[5] != "" {
		t.Error("the refused intent has a token")
	}
	usable(tokens, 11)
}
