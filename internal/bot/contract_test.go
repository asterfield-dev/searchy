package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/asterfield-dev/tg"

	"searchy/internal/search"
)

func TestFormatOf(t *testing.T) {
	for raw, want := range map[string]mediaFormat{
		"https://media.example.com/a.JPG":                          formatJPEG,
		"https://media.example.com/a.jpeg?w=100":                   formatJPEG,
		"https://tse1.mm.bing.net/th?id=OIP.x&w=300":               formatJPEG,
		"https://tse1.mm.bing.net/th/id/OVP.x":                     formatJPEG,
		"https://th.bing.com/th/id/R.0123abc?rik=a&pid=ImgRaw&r=0": formatJPEG,
		"https://th.bing.com/th?id=OIP.x&pid=Api":                  formatJPEG,
		"https://i.ytimg.com/vi/abc/hqdefault":                     formatJPEG,
		"https://images.unsplash.com/photo-1?fm=jpg":               formatJPEG,
		"https://images.unsplash.com/photo-1":                      formatUnnamed,
		"https://s1.dmcdn.net/v/abc/x240":                          formatUnnamed,
		"https://th.bing.com/search?id=x":                          formatUnnamed,
		"https://tse1.mm.bing.net/th":                              formatUnnamed,
		"https://evil-mm.bing.net.example.com/th?id=x":             formatUnnamed,
		"https://media.example.com/a.png":                          formatOther,
		"https://media.example.com/a.webp":                         formatOther,
		"https://media.example.com/a.jpg?format=webp":              formatOther,
		"https://i.ytimg.com/vi_webp/abc/hqdefault.webp":           formatOther,
		"https://images.unsplash.com/photo-1?fm=avif":              formatOther,
	} {
		if got := formatOf(raw); got != want {
			t.Errorf("formatOf(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestInlineReadyRepairsOrDropsWhatTelegramWouldRefuse(t *testing.T) {
	const (
		original = "https://media.example.com/a.jpg"
		thumb    = "https://tse1.mm.bing.net/th?id=OIP.x"
		tile     = "https://tse1.mm.bing.net/th?id=OIP.x&w=200"
		page     = "https://www.youtube.com/watch?v=abc"
	)
	type result = search.MediaResult
	image := func(media, thumb string) result {
		return result{ID: "id", Category: search.CatImage, MediaURL: media, ThumbURL: thumb}
	}
	video := func(thumb, page string) result {
		return result{ID: "id", Category: search.CatVideo, ThumbURL: thumb, PageURL: page}
	}
	sized := func(r result, width, height int) result {
		r.Width, r.Height = width, height
		return r
	}
	tiled := func(r result, tile string) result {
		r.TileURL = tile
		return r
	}
	for _, tt := range []struct {
		name string
		in   result
		want *result // nil: left out
	}{
		{"good image", tiled(sized(image(original, thumb), 4000, 3000), tile), ptr(tiled(sized(image(original, thumb), 4000, 3000), tile))},
		{"good video", tiled(video(thumb, page), tile), ptr(tiled(video(thumb, page), tile))},
		{"PNG original", sized(image("https://media.example.com/a.png", thumb), 4000, 3000), ptr(image(thumb, thumb))},
		{"original on a private address", image("https://169.254.169.254/x.jpg", thumb), ptr(image(thumb, thumb))},
		{"original that may not be a JPEG", image("https://media.example.com/a", thumb), ptr(image(thumb, thumb))},
		{"original too large to send", sized(image(original, thumb), 9000, 7000), ptr(image(thumb, thumb))},
		{"size of an original that is not there", sized(image(thumb, thumb), 9000, 7000), ptr(image(thumb, thumb))},
		{"original too large and nothing else", sized(image(original, ""), 9000, 7000), nil},
		{"http thumbnail", image(original, "http://media.example.com/t.jpg"), ptr(image(original, original))},
		{"dead thumbnail with a tile", tiled(image(original, ""), tile), ptr(tiled(image(original, tile), tile))},
		{"WebP tile", tiled(image(original, thumb), "https://media.example.com/t.webp"), ptr(image(original, thumb))},
		{"no JPEG at all", image("https://media.example.com/a.svg", "https://media.example.com/t.png"), nil},
		{"cover from a bare path", video("https://s1.dmcdn.net/v/abc/x240", page), ptr(video("https://s1.dmcdn.net/v/abc/x240", page))},
		{"cover on a private address", video("https://10.0.0.9/cover.jpg", page), nil},
		{"video page without TLS", video(thumb, "http://www.youtube.com/watch?v=abc"), nil},
		{"no id", result{Category: search.CatImage, MediaURL: original, ThumbURL: thumb}, nil},
		{"long id", result{ID: strings.Repeat("x", 65), Category: search.CatImage, MediaURL: original, ThumbURL: thumb}, nil},
		{"unknown category", result{ID: "id", Category: "audio", MediaURL: original, ThumbURL: thumb}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := inlineReady([]result{tt.in})
			if tt.want == nil {
				if len(got) != 0 {
					t.Fatalf("kept %+v", got[0])
				}
				return
			}
			if len(got) != 1 || fmt.Sprintf("%+v", got[0]) != fmt.Sprintf("%+v", *tt.want) {
				t.Fatalf("got %+v\nwant %+v", got, *tt.want)
			}
		})
	}

	repeated := inlineReady([]result{image(original, thumb), image(original, thumb)})
	if len(repeated) != 1 {
		t.Errorf("a repeated id stayed in the answer: %d results", len(repeated))
	}
	many := make([]result, maxInlineResults+5)
	for i := range many {
		many[i] = image(original, thumb)
		many[i].ID = fmt.Sprint(i)
	}
	if got := inlineReady(many); len(got) != maxInlineResults {
		t.Errorf("answer has %d results, Telegram takes %d", len(got), maxInlineResults)
	}
}

func ptr[T any](v T) *T { return &v }

// Whatever backend answered, the picker gets the light tile, the message the
// full picture, and a bad result does not take the good ones down with it.
func TestInlineAnswerUsesTilesAndKnownSizes(t *testing.T) {
	image := search.MediaResult{
		ID: "image", Category: search.CatImage, Width: 4000, Height: 3000,
		MediaURL: "https://media.example.com/a.jpg", ThumbURL: "https://media.example.com/thumb.jpg", TileURL: "https://media.example.com/tile.jpg",
	}
	video := search.MediaResult{
		ID: "video", Category: search.CatVideo, Width: 1920, Height: 1080, PageURL: "https://video.example.com/1",
		ThumbURL: "https://media.example.com/cover.jpg", TileURL: "https://media.example.com/cover-tile.jpg",
	}
	untiled := image
	untiled.ID, untiled.TileURL, untiled.Width = "untiled", "", 0
	bad := image
	bad.ID, bad.MediaURL, bad.ThumbURL, bad.TileURL = "bad", "http://10.0.0.1/a.jpg", "", ""

	h, calls := newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{Results: []search.MediaResult{image, bad, video, untiled}}, nil
	})})
	h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "q", Query: "cats", From: tg.User{ID: 7}})
	cards := inlineResults(t, receiveTelegramCall(t, calls, "answerInlineQuery"))
	want := []map[string]any{
		{"id": "image", "photo_url": image.MediaURL, "thumbnail_url": image.TileURL, "photo_width": 4000.0, "photo_height": 3000.0},
		{"id": "video", "photo_url": video.ThumbURL, "thumbnail_url": video.TileURL, "photo_width": nil, "photo_height": nil},
		{"id": "untiled", "photo_url": image.MediaURL, "thumbnail_url": image.ThumbURL, "photo_width": nil, "photo_height": nil},
	}
	if len(cards) != len(want) {
		t.Fatalf("answered %d cards, want %d", len(cards), len(want))
	}
	for i := range want {
		for field, value := range want[i] {
			if cards[i][field] != value {
				t.Errorf("card %d %s = %v, want %v", i, field, cards[i][field], value)
			}
		}
	}
}

// Nobody has checked the original, and Telegram sends nothing at all when a
// photo does not load. It stays out of the answer even when there is no other
// picture.
func TestInlineAnswerNeverUsesTheUncheckedOriginal(t *testing.T) {
	preview := search.MediaResult{
		ID: "preview", Category: search.CatImage, PageURL: "https://example.com/1",
		MediaURL: "https://media.example.com/a.jpg", ThumbURL: "https://media.example.com/thumb.jpg",
		OriginalURL: "https://unchecked.example.org/full.jpg", OriginalWidth: 4000, OriginalHeight: 3000,
	}
	only := preview
	only.ID, only.MediaURL, only.ThumbURL = "only", "", ""
	video := preview
	video.ID, video.Category = "video", search.CatVideo

	h, calls := newSearchTestHandlers(t, Options{Backend: backendFunc(func(context.Context, search.PageRequest) (search.Page, error) {
		return search.Page{Results: []search.MediaResult{preview, only, video}}, nil
	})})
	h.onInline(context.Background(), 1, &tg.InlineQuery{ID: "q", Query: "cats", From: tg.User{ID: 7}})
	answer := receiveTelegramCall(t, calls, "answerInlineQuery")
	if strings.Contains(answer["results"], "unchecked.example.org") {
		t.Errorf("the original is in the answer: %s", answer["results"])
	}
	cards := inlineResults(t, answer)
	if len(cards) != 2 || cards[0]["photo_url"] != preview.MediaURL || cards[1]["photo_url"] != video.ThumbURL {
		t.Fatalf("cards = %v", cards)
	}
	if cards[0]["photo_width"] != nil {
		t.Errorf("the preview is announced with the size of the original: %v", cards[0])
	}
}
