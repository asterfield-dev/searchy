package i18n

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestIsSupported(t *testing.T) {
	for _, o := range LANGUAGE_OPTIONS {
		if !IsSupported(o.Code) {
			t.Errorf("IsSupported(%q) = false, want true", o.Code)
		}
	}
	for _, code := range []string{"", "xx", "EN", "en-US", "english"} {
		if IsSupported(code) {
			t.Errorf("IsSupported(%q) = true, want false", code)
		}
	}
}

func TestResolveMapsTelegramCodes(t *testing.T) {
	cases := map[string]string{
		"en": "en", "en-US": "en", "EN": "en", "en_US": "en",
		"ru-RU": "ru", "uk": "uk", "zh-CN": "zh", "zh_TW": "zh",
		"de-DE": "de", "  fr  ": "fr", "be-BY": "be",
		"": "en", "xx": "en", "pt-BR": "en", "english": "en",
		"-ru": "en", // leading separator is not stripped, the whole thing is the code
	}
	for in, want := range cases {
		if got := Resolve(in); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLabelOf(t *testing.T) {
	if got := LabelOf("en"); got != "🇬🇧 English" {
		t.Errorf("LabelOf(en) = %q", got)
	}
	// Unknown codes pass through unchanged so a panel never renders empty.
	if got := LabelOf("xx"); got != "xx" {
		t.Errorf("LabelOf(xx) = %q, want passthrough", got)
	}
	for _, o := range LANGUAGE_OPTIONS {
		if LabelOf(o.Code) != o.Label {
			t.Errorf("LabelOf(%q) = %q, want %q", o.Code, LabelOf(o.Code), o.Label)
		}
		if o.Native == "" || o.Label == "" {
			t.Errorf("language option %q has empty label/native name", o.Code)
		}
	}
}

func TestTInterpolatesAndFallsBack(t *testing.T) {
	// Localized value wins for a supported language.
	if got := T("ru", "language.updated", "language", "Русский"); got != "Язык изменён на Русский." {
		t.Errorf("T(ru) = %q", got)
	}
	// Unsupported language falls back to English.
	if got := T("xx", "language.updated", "language", "English"); got != "Language updated to English." {
		t.Errorf("T(xx) fallback = %q", got)
	}
	// Unknown key renders as [key] rather than an empty string.
	if got := T("en", "no.such.key"); got != "[no.such.key]" {
		t.Errorf("T(unknown) = %q", got)
	}
	// Placeholders without a pair stay literal; a dangling odd pair is ignored.
	if got := T("en", "stats.field.searches"); !strings.Contains(got, "{count}") {
		t.Errorf("missing pair should leave the placeholder: %q", got)
	}
	if got := T("en", "stats.field.searches", "count", "5", "dangling"); got != "Searches: 5" {
		t.Errorf("T with dangling pair = %q", got)
	}
	// Interpolation replaces every occurrence of the placeholder.
	if got := T("en", "grid.hint", "page", "2", "total", "5"); !strings.Contains(got, "2/5") {
		t.Errorf("T(grid.hint) = %q", got)
	}
}

// A supported language must have its own text for every key, with the same
// placeholders as the English one: a lost {count} drops the number in silence,
// and a misspelled one reaches the user as it is.
func TestEveryLocaleTranslatesEveryKeyConsistently(t *testing.T) {
	placeholder := regexp.MustCompile(`\{[^}]*\}`)
	names := func(text string) []string {
		found := placeholder.FindAllString(text, -1)
		slices.Sort(found)
		return slices.Compact(found)
	}
	for key, texts := range translations {
		want := names(texts[DefaultLang])
		for _, o := range LANGUAGE_OPTIONS {
			if strings.TrimSpace(texts[o.Code]) == "" {
				t.Errorf("key %q has no text for %s", key, o.Code)
				continue
			}
			if got := names(texts[o.Code]); !slices.Equal(got, want) {
				t.Errorf("key %q in %s has placeholders %v, English has %v", key, o.Code, got, want)
			}
		}
		for code := range texts {
			if !IsSupported(code) {
				t.Errorf("key %q has a text for the unsupported language %q", key, code)
			}
		}
	}
}
