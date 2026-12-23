package bot

import (
	"strings"
	"testing"

	"searchy/internal/i18n"
	"searchy/internal/search"
)

func TestOpenLabelByPlatform(t *testing.T) {
	for pageURL, platform := range map[string]string{
		"https://www.youtube.com/watch?v=abc": "YouTube",
		"https://youtu.be/abc":                "YouTube",
		"https://www.dailymotion.com/video/x": "Dailymotion",
		"https://dai.ly/x":                    "Dailymotion",
		"https://vimeo.com/123":               "Vimeo",
		"https://peertube.example/videos/w":   "",
		"":                                    "",
		"://not a url":                        "",
	} {
		want := i18n.T("ru", "btn.open_original")
		if platform != "" {
			want = i18n.T("ru", "btn.open_platform", "platform", platform)
		}
		if got := openLabel(pageURL, "ru"); got != want {
			t.Errorf("openLabel(%q) = %q, want %q", pageURL, got, want)
		}
	}
}

func TestMetaLine(t *testing.T) {
	for want, r := range map[string]search.MediaResult{
		"Author · 1:05": {Category: search.CatVideo, Author: "Author", DurationSec: 65},
		"1:02:33":       {Category: search.CatVideo, DurationSec: 3753},
		"Photographer":  {Category: search.CatImage, Author: "Photographer"},
		"":              {Category: search.CatImage},
	} {
		if got := metaLine(r); got != want {
			t.Errorf("metaLine = %q, want %q", got, want)
		}
	}
}

// A caption cut through its markup is refused by Telegram, and one refused
// caption rejects the whole inline answer.
func TestVideoCaptionStaysValidHTMLAtAnyLength(t *testing.T) {
	for _, r := range []search.MediaResult{
		{Category: search.CatVideo, Title: "<b> & more", Author: "A&B"},
		{Category: search.CatVideo, Title: strings.Repeat("я", 2000), Author: strings.Repeat("&", 2000)},
		{Category: search.CatVideo, Title: strings.Repeat("<", 1022)},
	} {
		caption := videoCaption(r)
		if !strings.HasPrefix(caption, "<b>") || strings.Count(caption, "<") != 2 || strings.Count(caption, "</b>") != 1 {
			t.Errorf("caption has broken markup: %.60q…", caption)
		}
		if strings.Count(caption, "&") != strings.Count(caption, ";") {
			t.Errorf("caption has a cut or unescaped entity: %.60q…", caption)
		}
		if visible := len([]rune(caption)); visible > 5*512+10 {
			t.Errorf("caption is %d runes long", visible)
		}
	}
}

func TestClipRunes(t *testing.T) {
	for _, tt := range []struct {
		in, want string
		max      int
	}{{"hello", "hello", 10}, {"héllo wörld", "héllo", 5}, {"世世世世", "世世世", 3}, {"", "", 3}} {
		if got := clipRunes(tt.in, tt.max); got != tt.want {
			t.Errorf("clipRunes(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
		}
	}
}

func TestHostOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.Example.COM/path": "example.com", "https://sub.example.org": "sub.example.org",
		"http://plain.net:81/": "plain.net", "": "", "://bad": "", "https://": "",
	} {
		if got := hostOf(in); got != want {
			t.Errorf("hostOf(%q) = %q, want %q", in, got, want)
		}
	}
}
