package native

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"searchy/internal/search"
)

func checkResults(t *testing.T, page search.SourcePage, category search.Category) {
	t.Helper()
	if len(page.Results) > 4*pageSize {
		t.Fatalf("%d results", len(page.Results))
	}
	for _, r := range page.Results {
		switch {
		case r.Category != category || r.ID == "" || !validHTTPS(r.PageURL) || photoURL(r.ThumbURL) == "" || photoURL(r.MediaURL) == "":
			t.Fatalf("unusable result %+v", r)
		case r.TileURL != "" && photoURL(r.TileURL) == "":
			t.Fatalf("unusable tile %+v", r)
		case r.Width < 0 || r.Height < 0 || (r.Width == 0) != (r.Height == 0) && category == search.CatImage:
			t.Fatalf("size %+v", r)
		case r.OriginalURL != "" && (photoURL(r.OriginalURL) == "" || !photoGeometry(r.OriginalWidth, r.OriginalHeight) || r.OriginalURL == r.MediaURL && !providerJPEGPreview(r.MediaURL)):
			t.Fatalf("original %+v", r)
		case r.OriginalURL == "" && (r.OriginalWidth != 0 || r.OriginalHeight != 0):
			t.Fatalf("size without an original %+v", r)
		case r.DurationSec < 0 || r.DurationSec > 86400:
			t.Fatalf("duration %+v", r)
		}
	}
	for _, r := range Rank("panda", page.Results, 50) {
		if r.ID == "" {
			t.Fatalf("rank lost the identity: %+v", r)
		}
	}
}

func FuzzParseBing(f *testing.F) {
	for _, name := range []string{"bing_images.html", "bing_videos_next.html", "bing_videos_end.html"} {
		f.Add([]byte(fixture(f, name)), true, 1)
		f.Add([]byte(fixture(f, name)), false, 31)
	}
	f.Add([]byte(card("http://www.rosphoto.com/images/u/articles/1509/7_13.jpg", signedCopy, "AB", 1400, 927)), false, 1)
	f.Fuzz(func(t *testing.T, body []byte, video bool, first int) {
		if first < 1 || first > maxOffset {
			return
		}
		category := search.CatImage
		if video {
			category = search.CatVideo
		}
		page, err := parseBing(body, category, "Bing", first)
		if err != nil && (len(page.Results) != 0 || page.NextCursor != "") {
			t.Fatal("results beside an error")
		}
		if page.NextCursor != "" {
			if n, err := numericCursor(page.NextCursor, 1); err != nil || n <= first {
				t.Fatalf("next %q after %d", page.NextCursor, first)
			}
		}
		checkResults(t, page, category)
	})
}

func FuzzParseWikimedia(f *testing.F) {
	f.Add([]byte(fixture(f, "wikimedia_busy.json")), 0)
	f.Add([]byte(`{"batchcomplete":"","continue":{"gsroffset":50},"query":{"pages":{"1":{"title":"File:Tower.jpg","index":1,"imageinfo":[{"url":"https://upload.wikimedia.org/a/Tower.jpg","thumburl":"https://thumb.wikimedia.org/thumb/a/Tower.jpg/1280px-Tower.jpg","descriptionurl":"https://commons.wikimedia.org/wiki/File:Tower.jpg","mime":"image/jpeg","thumbmime":"image/jpeg","width":3606,"height":2894,"thumbwidth":1280,"thumbheight":1027,"size":8770678}]}}}}`), 0)
	f.Fuzz(func(t *testing.T, body []byte, offset int) {
		if offset < 0 || offset > maxOffset {
			return
		}
		page, err := parseWikimedia(body, "Wikimedia", offset)
		if err != nil {
			return
		}
		if page.NextCursor != "" {
			if n, _ := strconv.Atoi(page.NextCursor); n <= offset {
				t.Fatalf("next %q after %d", page.NextCursor, offset)
			}
		}
		for _, r := range page.Results {
			if photoURL(r.MediaURL) == "" || r.Width < 0 || r.Height < 0 {
				t.Fatalf("%+v", r)
			}
		}
	})
}

func FuzzDuck(f *testing.F) {
	f.Add([]byte(duckBody(0, 3, 100)), "")
	f.Add([]byte(`{"results":[{"title":"a","image":"https://a.example.com/x.jpg","thumbnail":"https://tse1.mm.bing.net/th/id/OIP.x?pid=Api","url":"https://a.example.com/","width":1e9,"height":"600"}],"next":"i.js?s=100"}`), encodeDuckCursor(duckCursor{Token: "4-1", Offset: 50, Skip: 1}))
	f.Fuzz(func(t *testing.T, body []byte, cursor string) {
		ddg := &duckDuckGo{http: newFetcher(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/" {
				return fixtureResponse(`vqd="4-123-456"`), nil
			}
			return fixtureResponse(string(body)), nil
		})}, 1), entries: make(map[[32]byte]*tokenEntry)}
		page, err := newDuckSource(ddg, search.CatImage).SearchSource(context.Background(), search.SourceRequest{Query: "panda", Cursor: cursor})
		if err != nil {
			return
		}
		if page.NextCursor != "" {
			next, err := decodeDuckCursor(page.NextCursor)
			old, _ := decodeDuckCursor(cursor)
			if err != nil || next.Offset < old.Offset || next.Offset == old.Offset && next.Skip <= old.Skip {
				t.Fatalf("cursor went from %+v to %+v, %v", old, next, err)
			}
		}
		checkResults(t, page, search.CatImage)
	})
}

func FuzzTokenScan(f *testing.F) {
	f.Add([]byte(`xx vqd="4-123-456"&`), uint8(3))
	f.Add([]byte(`vqd='----' vqd = "4-1"`), uint8(1))
	f.Fuzz(func(t *testing.T, body []byte, step uint8) {
		if len(body) > tokenOverlap/2 {
			return
		}
		want := ""
		for _, m := range vqdPattern.FindAllSubmatch(body, -1) {
			if validToken.Match(m[1]) {
				want = string(m[1])
				break
			}
		}
		var scan tokenScan
		for end := 0; end < len(body); {
			end = min(len(body), end+int(step)+1)
			if scan.found(body[:end]) {
				break
			}
		}
		if (scan.token == "") != (want == "") {
			t.Fatalf("in pieces %q, whole %q", scan.token, want)
		}
	})
}

func FuzzCheckPhoto(f *testing.F) {
	f.Add([]byte("\xff\xd8\xff"), true)
	f.Add(jpegHead(0xc0, 8, 1600, 1200, 3), false)
	f.Add(jpegHead(0xc2, 8, 1600, 1200, 1), true)
	f.Fuzz(func(t *testing.T, body []byte, announced bool) {
		length := int64(-1)
		if announced {
			length = int64(len(body))
		}
		c := NewPhotoChecker(&http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: length}, nil
		})})
		if w, h, ok := c.CheckPhoto(context.Background(), photo); ok != (w > 0 && h > 0) || ok && !photoGeometry(w, h) {
			t.Fatalf("%dx%d %v", w, h, ok)
		}
	})
}

// Cards built from odd but well-formed parts, which byte-level fuzzing of a page
// rarely reaches.
func TestRandomCardsKeepTheInvariants(t *testing.T) {
	random := rand.New(rand.NewPCG(7, 7))
	pick := func(values ...any) any { return values[random.IntN(len(values))] }
	addresses := []any{
		"https://a.example.com/x.jpg", "http://a.example.com/x.jpg", "https://a.example.com/x y.JPG?q=a b", "https://a.example.com/x.webp", "https://a.example.com/x.jpg?format=webp",
		"https://10.0.0.1/x.jpg", "https://a.example.com:8443/x.jpg", "//a.example.com/x.jpg", "", "x", "https://пример.рф/x.jpg", "https://a.example.com/get.jpg?id=1;v=2", "https://a.example.com/%zz.jpg",
		"https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1", "https://ts1.mm.bing.net/th?id=OIP.x&W=160&H=120", "https://tse1.mm.bing.net/th/id/OVP.x?pid=Api", "https://ts4.explicit.bing.net/th?id=OIP.x", "https://th.bing.com/th/id/OIP.x?w=1",
		"http://www.rosphoto.com/images/u/articles/1509/7_13.jpg", signedCopy, "https://i.ytimg.com/vi/abcdefghijk/hq720.jpg", "https://www.youtube.com/watch?v=abcdefghijk", strings.Repeat("https://a.example.com/", 300) + ".jpg", 5, nil, []any{},
	}
	sizes := []any{0, 1, -1, 100, 474, 475, 1600, 9999, 10000, 1 << 21, "1600", "", nil, 1e300, "99999999999999999999", 3.5, "9223372036854775807"}
	text := []any{"Panda", "", nil, "a\x00\ue000b", strings.Repeat("ж", 400), "&lt;b&gt;", "\u202e"}
	kept := 0
	for range 4000 {
		record := map[string]any{"murl": pick(addresses...), "turl": pick(addresses...), "purl": pick(addresses...), "t": pick(text...), "desc": pick(text...),
			"w": pick(sizes...), "h": pick(sizes...), "du": pick(sizes...), "thid": pick("", "OVP.x", "a b&c", nil, strings.Repeat("x", 300)), "mid": pick("AB", "", nil)}
		link := url.Values{}
		for key, values := range map[string][]any{"id": {"AB", "CD"}, "mediaurl": addresses, "cdnurl": addresses, "expw": sizes, "exph": sizes} {
			if s, ok := pick(values...).(string); ok {
				link.Set(key, s)
			}
		}
		name, category := "m", search.CatImage
		if random.IntN(2) == 0 {
			name, category = pick("vrhm", "mmeta").(string), search.CatVideo
		}
		markup := attribute(name, record) + `<a href="/images/search?` + strings.ReplaceAll(link.Encode(), "&", "&amp;") + `">`
		page, err := parseBing([]byte(markup), category, "Bing", 1)
		if err != nil {
			continue
		}
		kept += len(page.Results)
		checkResults(t, page, category)
	}
	t.Logf("%d results", kept)
}
