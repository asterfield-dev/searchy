package native

import (
	"context"
	"encoding/json"
	"html"
	"strings"
	"testing"

	"searchy/internal/search"
)

func duckImage(t *testing.T, safe int, image, thumb string, width, height int) search.SourcePage {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"results": []map[string]any{{"title": "Panda", "image": image, "thumbnail": thumb, "url": "https://pages.example.com/1", "width": width, "height": height}}})
	page, err := sourceFor(t, fixtureSources(t, safe, answer(200, string(body))), "DuckDuckGo images").SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestDuckImagesSendThePreviewUntilTheOriginalIsChecked(t *testing.T) {
	const original = "https://a.example.com/x.jpg"
	const preview = "https://tse1.mm.bing.net/th/id/OIP.x?pid=Api"
	for _, c := range []struct {
		name, image, thumb    string
		width, height         int
		media                 string
		wantWidth, wantHeight int
		unchecked             string
	}{
		{"large original", original, preview, 2560, 1600, preview, 474, 296, original},
		{"original no larger than its preview", original, preview, 400, 300, preview, 400, 300, ""},
		{"original too large for Telegram", original, preview, 8000, 4000, preview, 474, 237, ""},
		{"original of another format", "https://a.example.com/x.png", preview, 1600, 1200, preview, 474, 355, ""},
		{"preview of another service", original, "https://thumb.example.com/x.jpg", 1600, 1200, original, 1600, 1200, ""},
		{"no preview", original, "", 1600, 1200, original, 1600, 1200, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			page := duckImage(t, 0, c.image, c.thumb, c.width, c.height)
			if len(page.Results) != 1 {
				t.Fatalf("page=%+v", page)
			}
			r := page.Results[0]
			if r.MediaURL != c.media || r.Width != c.wantWidth || r.Height != c.wantHeight || r.OriginalURL != c.unchecked {
				t.Fatalf("result=%+v", r)
			}
			if c.unchecked != "" && (r.OriginalWidth != c.width || r.OriginalHeight != c.height) {
				t.Fatalf("claimed size lost: %+v", r)
			}
			if r.ID != resultID(search.CatImage, c.image) {
				t.Fatal("identity no longer follows the original")
			}
		})
	}
}

func TestExplicitThumbsFollowSafeSearch(t *testing.T) {
	const thumb = "https://ts4.explicit.bing.net/th?id=OIP.x&pid=15.1"
	if photoURL(thumb) != thumb || tileURL(thumb) != thumb+"&w=320" {
		t.Fatalf("tile=%q", tileURL(thumb))
	}
	for _, raw := range []string{"https://explicit.bing.net/th?id=OIP.x", "https://ts4.explicit.bing.net.evil.example.com/th?id=OIP.x", "https://ts4.explicit.bing.net/other?id=OIP.x", "https://ts4.explicit.bing.net/th?pid=15.1", "http://ts4.explicit.bing.net/th?id=OIP.x"} {
		if photoURL(raw) != "" {
			t.Errorf("accepted %s", raw)
		}
	}
	markup := strings.ReplaceAll(card("https://a.example.com/x.jpg", "", "AB", 874, 550), "ts1.mm.bing.net", "ts4.explicit.bing.net") + bingImage(1)
	for safe, want := range []int{2, 1, 1} {
		page, err := sourceFor(t, fixtureSources(t, safe, answer(200, markup)), "Bing images").SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
		if err != nil || page.Degraded || len(page.Results) != want {
			t.Errorf("Bing safe=%d: %d results, err=%v", safe, len(page.Results), err)
		}
		if safe == 0 && (page.Results[0].Width != 474 || page.Results[0].Height != 298 || page.Results[0].OriginalURL == "") {
			t.Errorf("result=%+v", page.Results[0])
		}
		if got := len(duckImage(t, safe, "https://a.example.com/x.jpg", thumb, 874, 550).Results); got != want-1 {
			t.Errorf("DuckDuckGo safe=%d: %d results", safe, got)
		}
	}
	page, err := NewFallback(pageBackend{{Category: search.CatImage, PageURL: "https://example.com/", MediaURL: thumb, ThumbURL: thumb}}).SearchPage(context.Background(), search.PageRequest{Query: "panda"})
	if err != nil || page.Degraded || len(page.Results) != 0 {
		t.Fatalf("fallback cannot know the setting: %+v %v", page, err)
	}
}

func TestRankKeepsTheOriginalOfADuplicate(t *testing.T) {
	const original = "https://a.example.com/x.jpg"
	const bingThumb = "https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1"
	const duckThumb = "https://tse2.mm.bing.net/th/id/OIP.x?pid=Api"
	build := func(engine, thumb string, width, height int) search.MediaResult {
		r, ok := mediaResult(search.CatImage, engine, "panda", original, thumb, "https://example.com/", 0, width, height)
		if !ok {
			t.Fatal("fixture rejected")
		}
		return r
	}
	unsized := build("Bing images", bingThumb, 0, 0)
	sized := build("DuckDuckGo images", duckThumb, 1600, 1200)
	checked := sized
	checked.MediaURL, checked.Width, checked.Height = original, 1500, 1125
	checked.OriginalURL, checked.OriginalWidth, checked.OriginalHeight = "", 0, 0
	signed := unsized
	signed.MediaURL, signed.Width, signed.Height = signedCopy, 1600, 1200
	small := checked
	small.Width, small.Height = 600, 450
	for _, c := range []struct {
		name          string
		a, b          search.MediaResult
		media, thumb  string
		width, height int
		original      string
	}{
		{"only one variant knows the original", unsized, sized, sized.MediaURL, duckThumb, 474, 355, original},
		{"checked original wins and clears the unchecked one", checked, build("Bing images", bingThumb, 1600, 1200), original, duckThumb, 1500, 1125, ""},
		{"checked original of a modest size still wins", small, build("Bing images", bingThumb, 1600, 1200), original, duckThumb, 600, 450, ""},
		{"signed copy is as good", signed, sized, signedCopy, bingThumb, 1600, 1200, ""},
	} {
		for _, input := range [][]search.MediaResult{{c.a, c.b}, {c.b, c.a}} {
			ranked := Rank("panda", input, 5)
			if len(ranked) != 1 {
				t.Fatalf("%s: %d results", c.name, len(ranked))
			}
			r := ranked[0]
			if r.MediaURL != c.media || r.ThumbURL != c.thumb || r.TileURL != tileURL(c.thumb) || r.Width != c.width || r.Height != c.height || r.OriginalURL != c.original || (c.original == "") != (r.OriginalWidth == 0) || len(r.Engines) != 2 {
				t.Errorf("%s: %+v", c.name, r)
			}
		}
	}
}

func TestFallbackSetsOriginalsItselfOnly(t *testing.T) {
	const preview = "https://tse1.mm.bing.net/th?id=OIP.x&pid=Api"
	results := pageBackend{
		{Category: search.CatImage, PageURL: "https://example.com/1", MediaURL: "https://live.example.com/1.jpg", ThumbURL: preview, Width: 1600, Height: 1200},
		{Category: search.CatImage, PageURL: "https://example.com/2", MediaURL: "https://live.example.com/2.jpg", ThumbURL: "https://live.example.com/2s.jpg", Width: 1600, Height: 1200, OriginalURL: "http://10.0.0.1/x", OriginalWidth: 9},
	}
	page, err := NewFallback(results).SearchPage(context.Background(), search.PageRequest{Query: "panda"})
	if err != nil || len(page.Results) != 2 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	if r := page.Results[0]; r.MediaURL != preview || r.Width != 474 || r.OriginalURL != "https://live.example.com/1.jpg" || r.OriginalWidth != 1600 {
		t.Errorf("with a Bing preview: %+v", r)
	}
	if r := page.Results[1]; r.MediaURL != "https://live.example.com/2.jpg" || r.Width != 1600 || r.OriginalURL != "" || r.OriginalWidth != 0 {
		t.Errorf("unvalidated original passed: %+v", r)
	}
}

func TestRankSeesTheOriginalBehindAPreview(t *testing.T) {
	small := search.MediaResult{ID: "small", Category: search.CatImage, Title: "blue whale", MediaURL: "https://a.example/s.jpg", ThumbURL: "https://a.example/t.jpg", PageURL: "https://a.example/s", Width: 474, Height: 300}
	large := small
	large.ID, large.MediaURL, large.PageURL = "large", "https://b.example/l.jpg", "https://b.example/l"
	large.OriginalURL, large.OriginalWidth, large.OriginalHeight = "https://b.example/original.jpg", 3000, 1900
	if got := Rank("blue whale", []search.MediaResult{small, large}, 2); len(got) != 2 || got[0].ID != "large" {
		t.Fatalf("a full-size picture must win over an equal small one: %+v", got)
	}
}

func attribute(name string, record map[string]any) string {
	b, _ := json.Marshal(record)
	return `<div ` + name + `="` + html.EscapeString(string(b)) + `"></div>`
}

// Bing names the picture explicit by the host of its thumb. The cover of a video
// is rebuilt on another host, and the mark is gone before anybody looks.
func TestExplicitVideoCoversFollowSafeSearch(t *testing.T) {
	const thumb = "https://ts4.explicit.bing.net/th?id=OVP.x&pid=15.1"
	for name, markup := range map[string]string{
		"first page":   attribute("vrhm", map[string]any{"murl": "https://videos.example.com/1", "vt": "Panda", "turl": thumb, "thid": "OVP.x"}),
		"continuation": attribute("mmeta", map[string]any{"murl": "https://videos.example.com/1", "turl": thumb}),
		"markup only": attribute("vrhm", map[string]any{"murl": "https://videos.example.com/1", "vt": "Panda", "thid": "OVP.x"}) +
			`<img src="https://th.explicit.bing.net/th/id/OVP.x?w=302&amp;pid=2.1">`,
	} {
		for safe, want := range []int{1, 0, 0} {
			page, err := sourceFor(t, fixtureSources(t, safe, answer(200, markup)), "Bing videos").SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
			if err != nil || len(page.Results) != want {
				t.Errorf("%s, safe=%d: %d results, want %d, err=%v", name, safe, len(page.Results), want, err)
			}
		}
	}
}

// A marked thumb that cannot be sent itself is replaced by the original, which
// carries no mark.
func TestUnusableExplicitThumbStillMarksThePicture(t *testing.T) {
	const thumb = "http://ts4.explicit.bing.net/th?id=OIP.x&pid=15.1"
	markup := strings.ReplaceAll(card("https://a.example.com/x.jpg", "", "AB", 874, 550), "https://ts1.mm.bing.net", "http://ts4.explicit.bing.net")
	for safe := 1; safe <= 2; safe++ {
		page, err := sourceFor(t, fixtureSources(t, safe, answer(200, markup)), "Bing images").SearchSource(context.Background(), search.SourceRequest{Query: "panda"})
		if err != nil || len(page.Results) != 0 {
			t.Errorf("Bing safe=%d: %d results, err=%v", safe, len(page.Results), err)
		}
		if got := len(duckImage(t, safe, "https://a.example.com/x.jpg", thumb, 874, 550).Results); got != 0 {
			t.Errorf("DuckDuckGo safe=%d: %d results", safe, got)
		}
	}
}
