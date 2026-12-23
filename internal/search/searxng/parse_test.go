package searxng

import (
	"encoding/json"
	"testing"
)

func TestRawInt(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{``, 0},
		{`null`, 0},
		{`42`, 42},
		{`-7`, -7},
		{`"123"`, 123},
		{`" 56 "`, 56},
		{`3.9`, 0}, // json.Number "3.9" fails Atoi → falls to string parse → fails → 0
		{`"abc"`, 0},
		{`""`, 0},
		{`true`, 0},
		{`{}`, 0},
	}
	for _, c := range cases {
		if got := rawInt(json.RawMessage(c.raw)); got != c.want {
			t.Errorf("rawInt(%s) = %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestDimensions(t *testing.T) {
	// Both raw numbers win.
	if w, h := dimensions(json.RawMessage(`1920`), json.RawMessage(`1080`), "640x360"); w != 1920 || h != 1080 {
		t.Errorf("raw dims = %dx%d", w, h)
	}
	// Resolution string fills only the missing side; separators ×/X/spaces normalized.
	if w, h := dimensions(json.RawMessage(`0`), json.RawMessage(`0`), "1280×720"); w != 1280 || h != 720 {
		t.Errorf("resolution × = %dx%d", w, h)
	}
	if w, h := dimensions(json.RawMessage(`800`), json.RawMessage(`null`), "640X480"); w != 800 || h != 480 {
		t.Errorf("partial fill = %dx%d, want 800x480", w, h)
	}
	// Garbage resolution clamps to 0, never negative.
	if w, h := dimensions(json.RawMessage(`-5`), json.RawMessage(`-9`), "abc"); w != 0 || h != 0 {
		t.Errorf("garbage = %dx%d, want 0x0", w, h)
	}
	if w, h := dimensions(json.RawMessage(``), json.RawMessage(``), ""); w != 0 || h != 0 {
		t.Errorf("empty = %dx%d", w, h)
	}
}

func TestParseDuration(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{``, 0},
		{`65`, 65},
		{`"90"`, 90},
		{`"1:05"`, 65},
		{`"1:02:33"`, 3753},
		{`"0:00"`, 0},
		{`"abc"`, 0},
		{`"1:x"`, 0}, // non-numeric part → whole parse fails
		{`""`, 0},
		{`{}`, 0},
	}
	for _, c := range cases {
		if got := parseDuration(json.RawMessage(c.raw)); got != c.want {
			t.Errorf("parseDuration(%s) = %d, want %d", c.raw, got, c.want)
		}
	}
}
