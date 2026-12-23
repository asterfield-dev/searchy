package native

import (
	"context"
	"encoding/json"
	"testing"

	"searchy/internal/search"
)

func TestTilesAreLighterCopiesOfTheSamePicture(t *testing.T) {
	const wiki = "https://thumb.wikimedia.org/wikipedia/commons/thumb/9/92/Kj%C3%A6r%2C_Norway.jpg/"
	for thumb, want := range map[string]string{
		"https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1":             "https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1&w=320",
		"https://tse4.mm.bing.net/th?id=OVP.a%2Fb&pid=2.1":         "https://tse4.mm.bing.net/th?id=OVP.a%2Fb&pid=2.1&w=320",
		"https://tse1.mm.bing.net/th/id/OIP.x?pid=Api":             "https://tse1.mm.bing.net/th/id/OIP.x?pid=Api&w=320",
		"https://tse1.mm.bing.net/th/id/OIP.x":                     "https://tse1.mm.bing.net/th/id/OIP.x?w=320",
		wiki + "1280px-Kj%C3%A6r%2C_Norway.jpg?utm_source=a":       wiki + "330px-Kj%C3%A6r%2C_Norway.jpg",
		"https://i.ytimg.com/vi/abcdefghijk/maxresdefault.jpg":     "https://i.ytimg.com/vi/abcdefghijk/mqdefault.jpg",
		"https://i.ytimg.com/vi/abcdefghijk/hq720.jpg?sqp=x&rs=y":  "https://i.ytimg.com/vi/abcdefghijk/mqdefault.jpg",
		"https://i.ytimg.com/vi/abcdefghijk/hqdefault.jpg":         "", // 4:3
		"https://i.ytimg.com/vi/abcdefghijk/mqdefault.jpg":         "",
		"https://tse1.mm.bing.net/th?id=OIP.x&w=354&h=199&c=7":     "", // already sized
		"https://ts4.mm.bing.net/th?id=OVP.x&pid=15.1&W=160&H=120": "",
		signedCopy:                     "",
		wiki + "960px-x.jpg":           "",
		wiki + "page1-1280px-x.jpg":    "",
		wiki + "1280px-x.svg.png":      "", // not a JPEG
		"https://a.example.com/1.jpg":  "",
		"http://ts1.mm.bing.net/th?id": "",
		"":                             "",
		"https://thumb.wikimedia.org/1280px-x.jpg": "",
	} {
		got := tileURL(thumb)
		if got != want {
			t.Errorf("tile of %s\n got %q\nwant %q", thumb, got, want)
		}
		if got != "" && photoURL(got) == "" {
			t.Errorf("tile %s is not an accepted photo URL", got)
		}
	}
}

func TestTileFollowsTheThumb(t *testing.T) {
	const thumb = "https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1"
	r, ok := mediaResult(search.CatImage, "Bing images", "panda", "https://a.example.com/1.jpg", thumb, "https://example.com/", 0, 0, 0)
	if !ok || r.ThumbURL != thumb || r.Tile() != thumb+"&w=320" {
		t.Fatalf("result=%+v", r)
	}
	// When a better duplicate replaces the pictures, its tile must come along.
	better := r
	better.Width, better.Height = 1600, 1200
	better.ThumbURL, better.TileURL = "https://a.example.com/thumb.jpg", ""
	for _, input := range [][]search.MediaResult{{r, better}, {better, r}} {
		ranked := Rank("panda", input, 1)
		if len(ranked) != 1 || ranked[0].ThumbURL != better.ThumbURL || ranked[0].TileURL != "" {
			t.Fatalf("ranked=%+v", ranked)
		}
	}
	fallback := NewFallback(pageBackend{{Category: search.CatVideo, PageURL: "https://www.youtube.com/watch?v=abcdefghijk", ThumbURL: "https://i.ytimg.com/vi/abcdefghijk/hq720.jpg", TileURL: "http://stale"}})
	page, err := fallback.SearchPage(context.Background(), search.PageRequest{Query: "panda"})
	if err != nil || len(page.Results) != 1 || page.Results[0].TileURL != "https://i.ytimg.com/vi/abcdefghijk/mqdefault.jpg" {
		t.Fatalf("fallback=%+v err=%v", page, err)
	}
}

type pageBackend []search.MediaResult

func (b pageBackend) SearchPage(context.Context, search.PageRequest) (search.Page, error) {
	return search.Page{Results: b}, nil
}

func TestWikimediaSizeDescribesThePictureSent(t *testing.T) {
	const thumb = "https://thumb.wikimedia.org/wikipedia/commons/thumb/0/02/Tower.jpg/1280px-Tower.jpg"
	info := map[string]any{
		"url": "https://upload.wikimedia.org/wikipedia/commons/0/02/Tower.jpg", "thumburl": thumb,
		"descriptionurl": "https://commons.wikimedia.org/wiki/File:Tower.jpg", "mime": "image/jpeg", "thumbmime": "image/jpeg",
		"width": 3606, "height": 2894, "thumbwidth": 1280, "thumbheight": 1027, "size": 8770678,
	}
	parse := func() search.MediaResult {
		body, _ := json.Marshal(map[string]any{"batchcomplete": "", "query": map[string]any{"pages": map[string]any{"1": map[string]any{"title": "File:Tower.jpg", "index": 1, "imageinfo": []any{info}}}}})
		page, err := parseWikimedia(body, "Wikimedia", 0)
		if err != nil || len(page.Results) != 1 {
			t.Fatalf("page=%+v err=%v", page, err)
		}
		return page.Results[0]
	}
	if r := parse(); r.MediaURL != thumb || r.Width != 1280 || r.Height != 1027 || r.TileURL != "https://thumb.wikimedia.org/wikipedia/commons/thumb/0/02/Tower.jpg/330px-Tower.jpg" {
		t.Fatalf("large original: %+v", r)
	}
	info["size"] = 900000
	if r := parse(); r.MediaURL != info["url"] || r.Width != 3606 || r.Height != 2894 {
		t.Fatalf("original that fits: %+v", r)
	}
}
