package vido

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func validPlan() DeliveryPlan {
	return DeliveryPlan{
		Version: 1,
		JobID:   7,
		Operations: []Operation{{
			OperationID: "op-1",
			Type:        "video",
			Source:      &Source{Kind: "telegram_file_id", Value: "AgACAgIAAxkBAAI"},
		}},
	}
}

// resolveRoot returns a symlink-free temp dir: t.TempDir() on macOS sits under
// /var -> /private/var, and ValidatePlan EvalSymlinks the root, so test files
// must be created under the resolved path for the inside-cache checks to pass.
func resolveRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestValidatePlanHeader(t *testing.T) {
	root := resolveRoot(t)
	p := validPlan()
	p.Version = 2
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("version != 1 accepted")
	}
	p = validPlan()
	if err := ValidatePlan(p, 8, root); err == nil {
		t.Fatal("job id mismatch accepted")
	}
	p = validPlan()
	p.JobID = 0
	if err := ValidatePlan(p, 0, root); err == nil {
		t.Fatal("job id 0 accepted")
	}
}

func TestValidatePlanOperationCountAndIDs(t *testing.T) {
	root := resolveRoot(t)
	p := validPlan()
	p.Operations = nil
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("zero operations accepted")
	}
	p.Operations = make([]Operation, 21)
	for i := range p.Operations {
		p.Operations[i] = Operation{OperationID: string(rune('a'+i%26)) + string(rune('0'+i/26)), Type: "text", Text: "hi"}
	}
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("21 operations accepted")
	}
	p.Operations = p.Operations[:20]
	if err := ValidatePlan(p, 7, root); err != nil {
		t.Fatalf("20 operations rejected: %v", err)
	}
	p = validPlan()
	p.Operations = append(p.Operations, p.Operations[0])
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("duplicate operation id accepted")
	}
	p = validPlan()
	p.Operations[0].OperationID = ""
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("empty operation id accepted")
	}
}

func TestValidatePlanMediaOps(t *testing.T) {
	root := resolveRoot(t)
	mk := func(typ string, src *Source) Operation {
		return Operation{OperationID: "op", Type: typ, Source: src}
	}
	fid := &Source{Kind: "telegram_file_id", Value: "file-id-1"}

	if err := ValidatePlan(DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{mk("video", nil)}}, 7, root); err == nil {
		t.Fatal("media op without source accepted")
	}
	if err := ValidatePlan(DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{mk("sticker", fid)}}, 7, root); err == nil {
		t.Fatal("unknown operation type accepted")
	}
	// media_group size bounds: 1 and 11 rejected, 2 and 10 accepted.
	one := Operation{OperationID: "g", Type: "media_group", Media: []MediaItem{{Type: "photo", Source: *fid}}}
	if err := ValidatePlan(DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{one}}, 7, root); err == nil {
		t.Fatal("media group of 1 accepted")
	}
	eleven := Operation{OperationID: "g", Type: "media_group"}
	for i := 0; i < 11; i++ {
		eleven.Media = append(eleven.Media, MediaItem{Type: "photo", Source: *fid})
	}
	if err := ValidatePlan(DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{eleven}}, 7, root); err == nil {
		t.Fatal("media group of 11 accepted")
	}
	badItem := Operation{OperationID: "g", Type: "media_group", Media: []MediaItem{
		{Type: "audio", Source: *fid}, {Type: "photo", Source: *fid},
	}}
	if err := ValidatePlan(DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{badItem}}, 7, root); err == nil {
		t.Fatal("media group with an audio item accepted")
	}
	ten := Operation{OperationID: "g", Type: "media_group"}
	for i := 0; i < 10; i++ {
		ten.Media = append(ten.Media, MediaItem{Type: "video", Source: *fid})
	}
	if err := ValidatePlan(DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{ten}}, 7, root); err != nil {
		t.Fatalf("media group of 10 rejected: %v", err)
	}
}

func TestValidatePlanTextAndCaptionLimits(t *testing.T) {
	root := resolveRoot(t)
	textOp := func(text string) DeliveryPlan {
		return DeliveryPlan{Version: 1, JobID: 7, Operations: []Operation{{OperationID: "t", Type: "text", Text: text}}}
	}
	if err := ValidatePlan(textOp(""), 7, root); err == nil {
		t.Fatal("empty text op accepted")
	}
	if err := ValidatePlan(textOp(strings.Repeat("я", 4096)), 7, root); err != nil {
		t.Fatalf("4096-rune text rejected: %v", err)
	}
	if err := ValidatePlan(textOp(strings.Repeat("я", 4097)), 7, root); err == nil {
		t.Fatal("4097-rune text accepted")
	}
	p := validPlan()
	p.Operations[0].CaptionHTML = strings.Repeat("<b>x</b>", 300) // >1024 runes
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("over-1024-rune caption accepted")
	}
	p = validPlan()
	p.Operations[0].CaptionHTML = strings.Repeat("я", 1024)
	if err := ValidatePlan(p, 7, root); err != nil {
		t.Fatalf("1024-rune caption rejected: %v", err)
	}
}

func TestValidatePlanButtons(t *testing.T) {
	root := resolveRoot(t)
	withButton := func(b Button) DeliveryPlan {
		p := validPlan()
		p.Operations[0].Buttons = []Button{b}
		return p
	}
	if err := ValidatePlan(withButton(Button{Type: "audio", Token: "short"}), 7, root); err == nil {
		t.Fatal("short audio token accepted")
	}
	if err := ValidatePlan(withButton(Button{Type: "audio", Token: strings.Repeat("a", 32)}), 7, root); err != nil {
		t.Fatalf("32-char audio token rejected: %v", err)
	}
	if err := ValidatePlan(withButton(Button{Type: "url", URL: "http://example.com"}), 7, root); err == nil {
		t.Fatal("non-https button url accepted")
	}
	if err := ValidatePlan(withButton(Button{Type: "url", URL: "https://"}), 7, root); err == nil {
		t.Fatal("hostless https url accepted")
	}
	if err := ValidatePlan(withButton(Button{Type: "url", URL: "https://t.me/vidobot?start=ia_x"}), 7, root); err != nil {
		t.Fatalf("https button url rejected: %v", err)
	}
	if err := ValidatePlan(withButton(Button{Type: "callback", Text: "x"}), 7, root); err == nil {
		t.Fatal("unsupported button type accepted")
	}
}

func TestValidateSourceKinds(t *testing.T) {
	root := resolveRoot(t)
	if err := validateSource(Source{Kind: "url", Value: "https://x/y"}, root); err == nil {
		t.Fatal("unsupported source kind accepted")
	}
	if err := validateSource(Source{Kind: "telegram_file_id", Value: "   "}, root); err == nil {
		t.Fatal("whitespace file id accepted")
	}
	if err := validateSource(Source{Kind: "telegram_file_id", Value: "abc"}, root); err != nil {
		t.Fatalf("valid file id rejected: %v", err)
	}
	if err := validateSource(Source{Kind: "local_file_uri", Value: "https://x/y"}, root); err == nil {
		t.Fatal("non-file scheme accepted")
	}
	if err := validateSource(Source{Kind: "local_file_uri", Value: "file://host/path"}, root); err == nil {
		t.Fatal("file uri with a host accepted")
	}
}

func TestValidateLocalFileInsideCache(t *testing.T) {
	root := resolveRoot(t)
	sub := filepath.Join(root, "jobs", "42")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(sub, "media.mp4")
	if err := os.WriteFile(media, []byte("fake-mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := validPlan()
	p.Operations[0].Source = &Source{Kind: "local_file_uri", Value: "file://" + media}
	if err := ValidatePlan(p, 7, root); err != nil {
		t.Fatalf("valid artifact inside the cache root rejected: %v", err)
	}
	// Missing artifact.
	p.Operations[0].Source.Value = "file://" + filepath.Join(sub, "gone.mp4")
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("missing artifact accepted")
	}
}

func TestValidateLocalFileOversize(t *testing.T) {
	root := resolveRoot(t)
	big := filepath.Join(root, "big.mp4")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	// Sparse file: instant on APFS, but Lstat reports the full size.
	if err := f.Truncate(maxTelegramFileBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	p := validPlan()
	p.Operations[0].Source = &Source{Kind: "local_file_uri", Value: "file://" + big}
	if err := ValidatePlan(p, 7, root); err == nil {
		t.Fatal("artifact over the 2 GiB Telegram limit accepted")
	}
}

func TestValidatePlanRejectsUnresolvableRoot(t *testing.T) {
	p := validPlan()
	if err := ValidatePlan(p, 7, filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("nonexistent cache root accepted")
	}
}

func TestDeepLink(t *testing.T) {
	got := DeepLink("vidobot", "abc123")
	if got != "https://t.me/vidobot?start=ia_abc123" {
		t.Fatalf("DeepLink = %q", got)
	}
}

func TestNewTokenShapeAndUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		tok, err := newToken()
		if err != nil {
			t.Fatal(err)
		}
		if len(tok) != 32 {
			t.Fatalf("token %q len = %d, want 32", tok, len(tok))
		}
		raw, err := base64.RawURLEncoding.DecodeString(tok)
		if err != nil || len(raw) != 24 {
			t.Fatalf("token %q is not 24 raw url-safe bytes: %v", tok, err)
		}
		if seen[tok] {
			t.Fatalf("duplicate token %q", tok)
		}
		seen[tok] = true
	}
}

func TestTokenHashIsSHA256(t *testing.T) {
	tok := "0123456789abcdef0123456789abcdef"
	want := sha256.Sum256([]byte(tok))
	if got := tokenHash(tok); len(got) != 32 || string(got) != string(want[:]) {
		t.Fatal("tokenHash is not the SHA-256 digest of the token")
	}
	if string(tokenHash("a")) == string(tokenHash("b")) {
		t.Fatal("different tokens share a digest")
	}
}

func TestClassifyIntentError(t *testing.T) {
	cases := map[string]error{
		"intent_expired":       ErrExpired,
		"intent_not_owner":     ErrNotOwner,
		"intent_wrong_context": ErrWrongContext,
	}
	for msg, want := range cases {
		err := classifyIntentError(&pgconn.PgError{Message: msg})
		if !errors.Is(err, want) {
			t.Errorf("classify(%q) = %v, want %v", msg, err, want)
		}
	}
	other := classifyIntentError(&pgconn.PgError{Message: "some other db error"})
	if errors.Is(other, ErrExpired) || errors.Is(other, ErrNotOwner) || errors.Is(other, ErrWrongContext) {
		t.Fatalf("unrelated pg error classified as an intent error: %v", other)
	}
	if !strings.Contains(other.Error(), "some other db error") {
		t.Fatalf("unrelated pg error lost its message: %v", other)
	}
	plain := classifyIntentError(errors.New("boom"))
	if !strings.Contains(plain.Error(), "boom") {
		t.Fatalf("non-pg error lost its message: %v", plain)
	}
}

func TestNilBridgeIsUnavailableButSafe(t *testing.T) {
	var b *Bridge
	ctx := context.Background()
	if b.Ready() {
		t.Fatal("nil Bridge reports ready")
	}
	if b.Healthy(ctx) {
		t.Fatal("nil Bridge reports healthy")
	}
	b.Close() // must not panic
	if _, err := b.MintIntent(ctx, Intent{OwnerUserID: 1}); err == nil {
		t.Fatal("nil Bridge minted an intent")
	}
	if _, err := b.MintSharedDMIntent(ctx, SharedDMIntentArgs{}); err == nil {
		t.Fatal("nil Bridge minted a shared intent")
	}
	if err := b.BindIntentMessage(ctx, "x", 1, 1, 1); err == nil {
		t.Fatal("nil Bridge bound an intent")
	}
	if _, err := b.Enqueue(ctx, EnqueueArgs{}); err == nil {
		t.Fatal("nil Bridge enqueued")
	}
	if _, err := b.EnqueueRetry(ctx, EnqueueArgs{}); err == nil {
		t.Fatal("nil Bridge enqueued a retry")
	}
	if _, err := b.JobStage(ctx, 1); err == nil {
		t.Fatal("nil Bridge reported a job stage")
	}
	if _, err := b.MintIntents(ctx, []Intent{{OwnerUserID: 1}}); err == nil {
		t.Fatal("nil Bridge minted intents")
	}
	op := Operation{OperationID: "op-1", Type: "text"}
	for name, err := range map[string]error{
		"BeginOperation":    b.BeginOperation(ctx, "w", 1, op),
		"RenewDelivery":     b.RenewDelivery(ctx, "w", 1, 10),
		"RejectDelivery":    b.RejectDelivery(ctx, "w", 1, "reason"),
		"AckNotification":   b.AckNotification(ctx, "w", 1, "sent"),
		"AckOperation":      b.AckOperation(ctx, "w", 1, op, 0, nil),
		"FailOperation":     b.FailOperation(ctx, "w", 1, op, "reason", false),
		"FinishDelivery":    b.FinishDelivery(ctx, "w", 1),
		"InvalidateFileRef": b.InvalidateFileRef(ctx, "file"),
	} {
		if !errors.Is(err, errUnavailable) {
			t.Errorf("nil Bridge.%s = %v, want errUnavailable", name, err)
		}
	}
	// Claim paths return "nothing to do" rather than an error.
	if d, err := b.ClaimDelivery(ctx, "w", 10); d != nil || err != nil {
		t.Fatalf("nil Bridge.ClaimDelivery = %v, %v; want nil, nil", d, err)
	}
	if n, err := b.ClaimNotification(ctx, "w", 10); n != nil || err != nil {
		t.Fatalf("nil Bridge.ClaimNotification = %v, %v; want nil, nil", n, err)
	}
}

func TestOpenEmptyURLDisablesBridge(t *testing.T) {
	b, err := Open(context.Background(), "")
	if err != nil || b != nil {
		t.Fatalf("Open(\"\") = %v, %v; want nil, nil", b, err)
	}
}

func TestOpenInvalidURLFails(t *testing.T) {
	if _, err := Open(context.Background(), "://nope"); err == nil {
		t.Fatal("Open with an unparseable URL must fail")
	}
}

func TestHealthyReportsPingFailure(t *testing.T) {
	// The pool is lazy: Open succeeds, Healthy reports the dead backend.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := Open(ctx, "postgres://searchy:unused@127.0.0.1:1/core")
	if err != nil {
		t.Fatalf("lazy Open: %v", err)
	}
	defer b.Close()
	if !b.Ready() {
		t.Fatal("pool exists, Ready should be true")
	}
	if b.Healthy(ctx) {
		t.Fatal("Healthy against a refused port must be false")
	}
}

func TestNilStringAndNullableInt(t *testing.T) {
	if got := nilString(""); got != nil {
		t.Errorf("nilString(\"\") = %v, want nil", got)
	}
	if got := nilString("x"); got != "x" {
		t.Errorf("nilString(\"x\") = %v", got)
	}
	if got := nullableInt(0); got != nil {
		t.Errorf("nullableInt(0) = %v, want nil", got)
	}
	if got := nullableInt(7); got != 7 {
		t.Errorf("nullableInt(7) = %v", got)
	}
}
