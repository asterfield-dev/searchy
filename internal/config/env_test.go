package config

import (
	"testing"
	"time"
)

// Env parsing must fall back to the default on unset, empty, or malformed
// values — a typo in .env must never silently change behavior to zero.
func TestEnvHelpersFallBackOnGarbage(t *testing.T) {
	t.Setenv("T_STR", "")
	if got := env("T_STR", "def"); got != "def" {
		t.Errorf("empty string env = %q, want default", got)
	}
	t.Setenv("T_STR", "val")
	if got := env("T_STR", "def"); got != "val" {
		t.Errorf("set env = %q", got)
	}

	for _, bad := range []string{"", "abc", "1.5", "0x10"} {
		t.Setenv("T_INT", bad)
		if got := envInt("T_INT", 42); got != 42 {
			t.Errorf("envInt(%q) = %d, want default 42", bad, got)
		}
	}
	t.Setenv("T_INT", "-3")
	if got := envInt("T_INT", 42); got != -3 {
		t.Errorf("negative int = %d", got)
	}

	for _, bad := range []string{"", "soon", "10"} { // "10" lacks a unit
		t.Setenv("T_DUR", bad)
		if got := envDur("T_DUR", 7*time.Second); got != 7*time.Second {
			t.Errorf("envDur(%q) = %s, want default", bad, got)
		}
	}
	t.Setenv("T_DUR", "250ms")
	if got := envDur("T_DUR", 7*time.Second); got != 250*time.Millisecond {
		t.Errorf("envDur(250ms) = %s", got)
	}

	for _, v := range []string{"true", "1", "TRUE", "True"} {
		t.Setenv("T_BOOL", v)
		if got := envBool("T_BOOL", false); !got {
			t.Errorf("envBool(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"false", "0", "FALSE"} {
		t.Setenv("T_BOOL", v)
		if got := envBool("T_BOOL", true); got {
			t.Errorf("envBool(%q) = true, want false", v)
		}
	}
	for _, bad := range []string{"", "yes", "2"} {
		t.Setenv("T_BOOL", bad)
		if got := envBool("T_BOOL", true); !got {
			t.Errorf("envBool(%q) = false, want default true", bad)
		}
	}
}

// Load must apply the documented clamps: MAX_RESULTS within Telegram's 50,
// WORKERS at least 1, STATS_CACHE_TTL floored, safe search within 0..2.
func TestLoadClamps(t *testing.T) {
	t.Setenv("BOT_TOKEN", "123:abc")
	t.Setenv("MAX_RESULTS", "500")
	t.Setenv("WORKERS", "0")
	t.Setenv("STATS_CACHE_TTL", "1s")
	t.Setenv("SAFE_SEARCH", "9")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxResults != 50 {
		t.Errorf("MaxResults = %d, want clamped 50", cfg.MaxResults)
	}
	if cfg.Workers != 1 {
		t.Errorf("Workers = %d, want 1", cfg.Workers)
	}
	if cfg.StatsCacheTTL != 10*time.Second {
		t.Errorf("StatsCacheTTL = %s, want floored 10s", cfg.StatsCacheTTL)
	}
	if cfg.SafeSearch != 0 {
		t.Errorf("SafeSearch = %d, want clamped 0", cfg.SafeSearch)
	}
}
