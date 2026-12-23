package core

import (
	"context"
	"testing"
	"time"
)

// The whole contract of this package: with core unconfigured, every method is
// a harmless no-op so the bot keeps working without the shared database.

func TestOpenEmptyURLDisablesCore(t *testing.T) {
	c, err := Open(context.Background(), "")
	if err != nil || c != nil {
		t.Fatalf("Open(\"\") = %v, %v; want nil, nil", c, err)
	}
}

func TestOpenInvalidURLFails(t *testing.T) {
	if _, err := Open(context.Background(), "://not-a-url"); err == nil {
		t.Fatal("Open with an unparseable URL must fail")
	}
}

// A core that is not up yet must not cost the client: Open keeps the pool, the
// caller retries Connect, and calls made meanwhile are no-ops.
func TestOpenKeepsPoolWhenCoreIsDown(t *testing.T) {
	// Port 1 on loopback refuses instantly; no real service is contacted.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Open(ctx, "postgres://searchy:unused@127.0.0.1:1/core")
	if err != nil || c == nil {
		t.Fatalf("Open = %v, %v; want a client that connects later", c, err)
	}
	defer c.Close()
	if err := c.Connect(ctx); err == nil {
		t.Fatal("Connect against a refused port must return the ping error")
	}
	c.Touch(ctx, TouchArgs{UserID: 1})
	c.SetLanguage(ctx, ScopeUser, 1, "en", SourceManual)
	c.ClearLanguage(ctx, ScopeUser, 1)
	if lang, err := c.EffectiveLanguage(ctx, 1, nil, ScopeUser); err == nil || lang != "" {
		t.Fatalf("EffectiveLanguage while core is down = %q, %v; want an error, a language may be saved", lang, err)
	}
}

func TestNilCoreMethodsAreNoOps(t *testing.T) {
	var c *Core
	ctx := context.Background()
	// None of these may panic on a nil receiver.
	c.Close()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("nil Core.Connect = %v, want nil", err)
	}
	c.Touch(ctx, TouchArgs{UserID: 1, Username: "u", TelegramLang: "en"})
	c.SetLanguage(ctx, ScopeUser, 1, "en", SourceManual)
	c.ClearLanguage(ctx, ScopeUser, 1)
	if lang, err := c.EffectiveLanguage(ctx, 1, nil, ScopeUser); err != nil || lang != "" {
		t.Fatalf("nil Core.EffectiveLanguage = %q, %v; want none and no error", lang, err)
	}
	if c.ready() {
		t.Fatal("nil Core must not report ready")
	}
}

func TestZeroValueCoreIsNotReady(t *testing.T) {
	c := &Core{} // pool unset, e.g. after a failed open path
	if c.ready() {
		t.Fatal("zero Core must not report ready")
	}
	ctx := context.Background()
	c.Close()
	c.Touch(ctx, TouchArgs{UserID: 2})
	c.SetLanguage(ctx, ScopeChat, -5, "uk", SourceAuto)
	c.ClearLanguage(ctx, ScopeChat, -5)
	if lang, err := c.EffectiveLanguage(ctx, 2, nil, ScopeChat); err != nil || lang != "" {
		t.Fatal("zero Core.EffectiveLanguage must report no preference")
	}
}

func TestNsMapsEmptyToNULL(t *testing.T) {
	if got := ns(""); got != nil {
		t.Errorf("ns(\"\") = %v, want nil (SQL NULL)", got)
	}
	if got := ns("x"); got != "x" {
		t.Errorf("ns(\"x\") = %v, want \"x\"", got)
	}
}

func TestScopeAndSourceConstants(t *testing.T) {
	// These strings go into SQL function calls verbatim; pin them so a refactor
	// cannot silently change the wire contract with core.
	if BotName != "searchy" || ScopeUser != "user" || ScopeChat != "chat" ||
		SourceManual != "manual" || SourceAuto != "auto" ||
		SourceClient != "client" || SourceDefault != "default" {
		t.Fatal("core wire constants changed")
	}
}
