package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/asterfield-dev/tg"

	vidobridge "searchy/internal/vido"
)

func TestOperationMarkupEmptyIsNilInterface(t *testing.T) {
	t.Parallel()

	if got := operationMarkup(nil); got != nil {
		t.Fatalf("empty buttons produced typed non-nil markup: %#v", got)
	}
}

func TestOperationMarkupAudioButton(t *testing.T) {
	t.Parallel()

	if got := operationMarkup([]vidobridge.Button{{Type: "audio", Text: "Audio", Token: "token"}}); got == nil {
		t.Fatal("audio button markup is nil")
	}
}

func TestRetryBridgeCommitRetriesTemporaryFailure(t *testing.T) {
	t.Parallel()

	attempts := 0
	err := retryBridgeCommit(
		context.Background(),
		[]time.Duration{0},
		func(context.Context) error {
			attempts++
			if attempts == 1 {
				return errors.New("temporary database failure")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("retryBridgeCommit() error = %v", err)
	}
	if attempts != 2 {
		t.Fatalf("retryBridgeCommit() attempts = %d, want 2", attempts)
	}
}

func TestRetryBridgeCommitReturnsLastError(t *testing.T) {
	t.Parallel()

	want := errors.New("database unavailable")
	attempts := 0
	err := retryBridgeCommit(
		context.Background(),
		[]time.Duration{0, 0},
		func(context.Context) error {
			attempts++
			return want
		},
	)
	if !errors.Is(err, want) {
		t.Fatalf("retryBridgeCommit() error = %v, want %v", err, want)
	}
	if attempts != 3 {
		t.Fatalf("retryBridgeCommit() attempts = %d, want 3", attempts)
	}
}

func TestOneMessageNeverWrapsAFailedSend(t *testing.T) {
	if got := oneMessage(tg.Message{}, nil); got != nil {
		t.Error("a zero message passed for a delivered one")
	}
	if got := oneMessage(tg.Message{MessageID: 5}, errors.New("send failed")); got != nil {
		t.Error("a failed send passed for a delivered one")
	}
	if got := oneMessage(tg.Message{MessageID: 5}, nil); len(got) != 1 || got[0].MessageID != 5 {
		t.Errorf("oneMessage = %v", got)
	}
}

func TestMessageFileRef(t *testing.T) {
	source := vidobridge.Source{Kind: "local_file_uri", Value: "file:///c/x.mp4", ContentKey: "ck", VariantKey: "vk", ItemIndex: 2}
	for _, tt := range []struct {
		kind    string
		message tg.Message
		want    string
	}{
		{"video", tg.Message{Video: &tg.Video{FileID: "v", FileUniqueID: "u"}}, "v"},
		{"photo", tg.Message{Photo: []tg.Photo{{FileID: "small"}, {FileID: "p", FileUniqueID: "u"}}}, "p"},
		{"audio", tg.Message{Audio: &tg.Audio{FileID: "a", FileUniqueID: "u"}}, "a"},
		{"document", tg.Message{Document: &tg.Document{FileID: "d", FileUniqueID: "u"}}, "d"},
	} {
		want := vidobridge.FileRef{ContentKey: "ck", VariantKey: "vk", SendKind: tt.kind, ItemIndex: 2, FileID: tt.want, FileUniqueID: "u"}
		if ref, ok := messageFileRef(source, tt.kind, tt.message); !ok || ref != want {
			t.Errorf("%s: %+v, %v", tt.kind, ref, ok)
		}
		if _, ok := messageFileRef(source, tt.kind, tg.Message{}); ok {
			t.Errorf("%s: a message without the media gave a reference", tt.kind)
		}
	}
	video := tg.Message{Video: &tg.Video{FileID: "v"}}
	for name, source := range map[string]vidobridge.Source{
		"file id":       {Kind: "telegram_file_id", Value: "x", ContentKey: "ck", VariantKey: "vk"},
		"no cache keys": {Kind: "local_file_uri", Value: "file:///c/x"},
	} {
		if _, ok := messageFileRef(source, "video", video); ok {
			t.Errorf("%s: gave a cache reference", name)
		}
	}
}

func TestOperationFileRefsFollowTheAlbum(t *testing.T) {
	source := vidobridge.Source{Kind: "local_file_uri", Value: "file:///c/x", ContentKey: "c", VariantKey: "v"}
	single := vidobridge.Operation{Type: "video", Source: &source}
	if refs := operationFileRefs(single, []tg.Message{{Video: &tg.Video{FileID: "f"}}}); len(refs) != 1 || refs[0].FileID != "f" {
		t.Errorf("single: %+v", refs)
	}
	if refs := operationFileRefs(single, nil); len(refs) != 0 {
		t.Errorf("nothing sent: %+v", refs)
	}
	album := vidobridge.Operation{Type: "media_group", Media: []vidobridge.MediaItem{{Type: "photo", Source: source}, {Type: "video", Source: source}}}
	refs := operationFileRefs(album, []tg.Message{
		{Photo: []tg.Photo{{FileID: "p1"}}}, {Video: &tg.Video{FileID: "v1"}}, {Video: &tg.Video{FileID: "extra"}},
	})
	if len(refs) != 2 || refs[0].FileID != "p1" || refs[1].FileID != "v1" {
		t.Errorf("album: %+v", refs)
	}
}

func apiError(status int, description string) error {
	return fmt.Errorf("send: %w", &tg.APIError{Method: "sendVideo", StatusCode: status, ErrorCode: status, Description: description})
}

func TestInvalidFileIDSources(t *testing.T) {
	stale := vidobridge.Source{Kind: "telegram_file_id", Value: "stale"}
	op := vidobridge.Operation{Source: &stale, Media: []vidobridge.MediaItem{
		{Type: "photo", Source: vidobridge.Source{Kind: "telegram_file_id", Value: "in-album"}},
		{Type: "photo", Source: vidobridge.Source{Kind: "local_file_uri", Value: "file:///c/x"}},
	}}
	if got := invalidFileIDSources(op, apiError(400, "Bad Request: wrong file identifier/HTTP URL specified")); !slices.Equal(got, []string{"stale", "in-album"}) {
		t.Errorf("a refused file id named %v", got)
	}
	for _, err := range []error{
		apiError(400, "Bad Request: caption is too long"), apiError(500, "wrong file identifier"), errors.New("wrong file identifier"),
	} {
		if got := invalidFileIDSources(op, err); got != nil {
			t.Errorf("%v named %v", err, got)
		}
	}
}

// What is not a definite refusal may have been delivered, and has to be recorded
// as unknown.
func TestTelegramDefiniteFailure(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusBadRequest: true, http.StatusUnauthorized: true, http.StatusForbidden: true, http.StatusNotFound: true,
		http.StatusTooManyRequests: false, http.StatusInternalServerError: false, http.StatusBadGateway: false,
	} {
		if got := telegramDefiniteFailure(apiError(status, "no")); got != want {
			t.Errorf("status %d: %v, want %v", status, got, want)
		}
	}
	if telegramDefiniteFailure(errors.New("connection reset")) {
		t.Error("a lost connection passed for a refusal")
	}
}

func TestStageChatAction(t *testing.T) {
	for stage, want := range map[string]string{
		"uploading_photo": tg.ChatActionUploadPhoto, "uploading_audio": tg.ChatActionUploadVoice,
		"uploading_document": tg.ChatActionUploadDocument, "uploading_video": tg.ChatActionUploadVideo,
		"downloading": tg.ChatActionUploadVideo, "": tg.ChatActionUploadVideo,
	} {
		if got := stageChatAction(stage); got != want {
			t.Errorf("stage %q shows %q, want %q", stage, got, want)
		}
	}
}

func TestSendOperationUsesTheMethodForItsType(t *testing.T) {
	stored := vidobridge.Source{Kind: "telegram_file_id", Value: "stored-file"}
	local := vidobridge.Source{Kind: "local_file_uri", Value: "file:///shared-cache/jobs/9/a.mp4"}
	for _, tt := range []struct {
		op     vidobridge.Operation
		method string
		field  string
		want   string
	}{
		{vidobridge.Operation{Type: "video", Source: &stored}, "sendVideo", "video", "stored-file"},
		{vidobridge.Operation{Type: "photo", Source: &stored}, "sendPhoto", "photo", "stored-file"},
		{vidobridge.Operation{Type: "audio", Source: &stored}, "sendAudio", "audio", "stored-file"},
		{vidobridge.Operation{Type: "document", Source: &stored}, "sendDocument", "document", "stored-file"},
		{vidobridge.Operation{Type: "text", Text: "hello"}, "sendMessage", "text", "hello"},
		{vidobridge.Operation{Type: "media_group", Media: []vidobridge.MediaItem{{Type: "photo", Source: stored}, {Type: "video", Source: stored}}}, "sendMediaGroup", "media", "stored-file"},
		// The local Bot API server opens the shared file itself.
		{vidobridge.Operation{Type: "video", Source: &local}, "sendVideo", "video", "/shared-cache/jobs/9/a.mp4"},
	} {
		t.Run(tt.method, func(t *testing.T) {
			h, calls := newGridHandlers(t)
			if _, err := h.sendOperation(context.Background(), &vidobridge.Delivery{JobID: 9, TargetChatID: 42, TargetThreadID: 7}, tt.op); err != nil {
				t.Fatal(err)
			}
			fields := receiveTelegramCall(t, calls, tt.method)
			if fields["chat_id"] != "42" || fields["message_thread_id"] != "7" || !strings.Contains(fields[tt.field], tt.want) {
				t.Errorf("%s = %v", tt.method, fields)
			}
		})
	}
	h, calls := newGridHandlers(t)
	if _, err := h.sendOperation(context.Background(), &vidobridge.Delivery{TargetChatID: 42}, vidobridge.Operation{Type: "sticker"}); err == nil {
		t.Error("an operation nobody validated was sent")
	}
	expectNoCall(t, calls)
}
