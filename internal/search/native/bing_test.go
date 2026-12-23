package native

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"searchy/internal/search"
)

func fixture(t testing.TB, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

const signedCopy = "https://th.bing.com/th/id/R.7a84ada8576333138773d391d89f8561?rik=izC01BX7ojFUHA&riu=http%3a%2f%2fwww.rosphoto.com%2fimages%2fu%2farticles%2f1509%2f7_13.jpg&ehk=eJLwFU5dpyTrFM2DITFaxFwRTeatQjoBMhjhxZuL9MA%3d&risl=&pid=ImgRaw&r=0"

func TestBingImagesReadSizesAndCopiesFromTheDetailLink(t *testing.T) {
	page, err := parseBing([]byte(fixture(t, "bing_images.html")), search.CatImage, "Bing images", 1)
	if err != nil || page.Degraded || page.NextCursor != "36" || len(page.Results) != 3 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	const preview = "https://ts3.mm.bing.net/th?id=OIP.20sPZ3KB8z5JpjcO5ZgGLwHaEo&pid=15.1"
	for i, want := range []struct {
		media, page, identity string
		width, height         int
		original              string
		fullWidth, fullHeight int
	}{
		// An https original is not certain to answer Telegram: the preview is
		// sent with its own size, and the original waits to be checked.
		{preview, "https://wallpaperaccess.com/lighthouse-at-night", "https://wallpaperaccess.com/full/6092584.jpg", 474, 296,
			"https://wallpaperaccess.com/full/6092584.jpg", 2560, 1600},
		// The page address arrives with raw spaces.
		{"https://ts2.mm.bing.net/th?id=OIP.c6WVgOKkbBsXlvRu5MxZDQHaE8&pid=15.1", "https://www.pexels.com/search/lighthouse%20at%20night/",
			"https://images.pexels.com/photos/18925513/pexels-photo-18925513.jpeg?cs=srgb&dl=pexels-photo-18925513.jpg&fm=jpg", 474, 316,
			"https://images.pexels.com/photos/18925513/pexels-photo-18925513.jpeg?cs=srgb&dl=pexels-photo-18925513.jpg&fm=jpg", 6000, 4000},
		{signedCopy, "https://www.rosphoto.com/vdohnovenie/osenniy_les-4046", "https://www.rosphoto.com/images/u/articles/1509/7_13.jpg", 1400, 927, "", 0, 0},
	} {
		r := page.Results[i]
		if r.MediaURL != want.media || r.PageURL != want.page || r.Width != want.width || r.Height != want.height || r.ID != resultID(search.CatImage, want.identity) ||
			r.OriginalURL != want.original || r.OriginalWidth != want.fullWidth || r.OriginalHeight != want.fullHeight {
			t.Errorf("result %d = %+v\nwant %+v", i, r, want)
		}
		if !strings.Contains(r.ThumbURL, ".mm.bing.net/th?id=OIP.") {
			t.Errorf("result %d thumb=%q", i, r.ThumbURL)
		}
	}
	if ranked := Rank("lighthouse", page.Results, 3); len(ranked) != 3 {
		t.Fatalf("ranker rejected a Bing URL: %+v", ranked)
	}
}

// card builds an image card in the current markup.
func card(media, mediaURL, linkID string, width, height int) string {
	link := url.Values{"id": {linkID}, "mediaurl": {mediaURL}, "exph": {fmt.Sprint(height)}, "expw": {fmt.Sprint(width)}, "q": {"secret-query"}}
	return `<a class="iusc" m="{&quot;purl&quot;:&quot;https://pages.example.com/1&quot;,&quot;murl&quot;:&quot;` + media +
		`&quot;,&quot;turl&quot;:&quot;https://ts1.mm.bing.net/th?id=OIP.x&amp;pid=15.1&quot;,&quot;mid&quot;:&quot;AB&quot;}" href="/images/search?` +
		strings.ReplaceAll(link.Encode(), "&", "&amp;") + `"></a>`
}

func TestBingChoosesAPhotoThatWillArrive(t *testing.T) {
	const original = "http://www.rosphoto.com/images/u/articles/1509/7_13.jpg"
	const preview = "https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1"
	for _, c := range []struct {
		name, media, copied, linkID string
		width, height               int
		want                        string
		wantWidth, wantHeight       int
		unchecked                   bool
	}{
		{"signed copy", original, signedCopy, "AB", 1400, 927, signedCopy, 1400, 927, false},
		{"copy that Bing would cut", original, signedCopy, "AB", 4912, 3264, preview, 474, 314, false},
		{"copy of another picture", "http://www.rosphoto.com/other.jpg", signedCopy, "AB", 1400, 927, preview, 474, 313, false},
		{"copy of a PNG", "http://a.example.com/x.png", strings.Replace(signedCopy, "www.rosphoto.com%2fimages%2fu%2farticles%2f1509%2f7_13.jpg", "a.example.com%2fx.png", 1), "AB", 800, 600, preview, 474, 355, false},
		{"unsigned copy", original, "https://th.bing.com/th/id/R.7a84ada8576333138773d391d89f8561?rik=x&pid=ImgRaw&r=0", "AB", 1400, 927, preview, 474, 313, false},
		{"link of another card", original, signedCopy, "CD", 1400, 927, preview, 0, 0, false},
		{"unknown size", original, signedCopy, "AB", 0, 0, preview, 0, 0, false},
		{"original smaller than a preview", "https://a.example.com/x.jpg", "", "AB", 408, 728, preview, 408, 728, false},
		{"very tall original", "https://a.example.com/x.jpg", "", "AB", 600, 4000, preview, 0, 0, true},
		{"larger original", "https://a.example.com/x.jpg", "", "AB", 1600, 1200, preview, 474, 355, true},
		{"original beyond Telegram's limit", "https://a.example.com/x.jpg", "", "AB", 8000, 4000, preview, 474, 237, false},
		{"original that is not a JPEG", "https://a.example.com/x.webp", "", "AB", 1600, 1200, preview, 474, 355, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			page, err := parseBing([]byte(card(c.media, c.copied, c.linkID, c.width, c.height)), search.CatImage, "Bing images", 1)
			if err != nil || len(page.Results) != 1 {
				t.Fatalf("page=%+v err=%v", page, err)
			}
			r := page.Results[0]
			if (r.OriginalURL != "") != c.unchecked || (c.unchecked && (r.OriginalURL != c.media || r.OriginalWidth != c.width || r.OriginalHeight != c.height)) {
				t.Fatalf("original %q %dx%d", r.OriginalURL, r.OriginalWidth, r.OriginalHeight)
			}
			if r.MediaURL != c.want || r.ThumbURL != preview || r.Width != c.wantWidth || r.Height != c.wantHeight {
				t.Fatalf("got %s %dx%d, want %s %dx%d", r.MediaURL, r.Width, r.Height, c.want, c.wantWidth, c.wantHeight)
			}
		})
	}
}

func TestSignedCopyShapeIsStrict(t *testing.T) {
	if photoURL(signedCopy) != signedCopy {
		t.Fatal("signed JPEG copy rejected")
	}
	for name, raw := range map[string]string{
		"plain http":     strings.Replace(signedCopy, "https://th", "http://th", 1),
		"other host":     strings.Replace(signedCopy, "th.bing.com", "th.bing.com.evil.example.com", 1),
		"other Bing":     strings.Replace(signedCopy, "th.bing.com", "www.bing.com", 1),
		"no signature":   strings.Replace(signedCopy, "ehk=", "x=", 1),
		"no original":    strings.Replace(signedCopy, "riu=", "x=", 1),
		"PNG original":   strings.Replace(signedCopy, "7_13.jpg", "7_13.png", 1),
		"other profile":  strings.Replace(signedCopy, "ImgRaw", "Api", 1),
		"resized":        signedCopy + "&w=1920",
		"short hash":     strings.Replace(signedCopy, "R.7a84", "R.", 1),
		"thumbnail path": strings.Replace(signedCopy, "/R.", "/OIP.", 1),
		"deeper path":    strings.Replace(signedCopy, "?rik", "/x?rik", 1),
	} {
		if photoURL(raw) != "" {
			t.Errorf("%s accepted: %s", name, raw)
		}
	}
}

func TestHTTPOriginalKeepsOneIdentityAcrossSources(t *testing.T) {
	const original = "http://images.example.com/a b.jpg"
	first, _ := mediaResult(search.CatImage, "Bing images", "x", original, "https://ts1.mm.bing.net/th?id=OIP.x&pid=15.1", "https://example.com/", 0, 800, 600)
	second, _ := mediaResult(search.CatImage, "DuckDuckGo images", "x", original, "https://tse4.mm.bing.net/th/id/OIP.x?pid=Api", "https://example.com/", 0, 800, 600)
	if first.ID != second.ID || first.ID != resultID(search.CatImage, "https://images.example.com/a%20b.jpg") {
		t.Fatalf("ids %s and %s", first.ID, second.ID)
	}
	if first.MediaURL != first.ThumbURL {
		t.Fatalf("http original sent: %s", first.MediaURL)
	}
}

func TestBingVideoContinuationMarkup(t *testing.T) {
	page, err := parseBing([]byte(fixture(t, "bing_videos_next.html")), search.CatVideo, "Bing videos", 31)
	if err != nil || page.Degraded || page.NextCursor != "66" || len(page.Results) != 2 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	r := page.Results[0]
	if r.PageURL != "https://www.youtube.com/watch?v=nGjjDhezU3I" || r.DurationSec != 330 || r.SourceOrder != 30 ||
		!strings.HasPrefix(r.Title, "Are Red Pandas Friendly?") ||
		r.ThumbURL != "https://tse1.mm.bing.net/th?id=OVP.Mu1VKAvdAR-SWOjCjYKbEAHgFo&pid=2.1" {
		t.Fatalf("result=%+v", r)
	}
	if second := page.Results[1]; second.DurationSec != 261 || second.ID == r.ID {
		t.Fatalf("second=%+v", second)
	}
}

func TestBingFollowsItsOwnOffsets(t *testing.T) {
	video := func(n int) string {
		return fmt.Sprintf(`<div vrhm='{"murl":"https://www.youtube.com/watch?v=abcdefgh%03d","vt":"Panda","thid":"OVP.%d"}'></div>`, n, n)
	}
	var videos, images strings.Builder
	for i := range 50 {
		videos.WriteString(video(i))
	}
	for i := range 33 {
		images.WriteString(bingImage(i))
	}
	for _, c := range []struct {
		name, body string
		category   search.Category
		first      int
		want       string
	}{
		{"extra cards beside 30 videos", `<div class="dg_b" beg="0" end="29">` + videos.String(), search.CatVideo, 1, "31"},
		{"short image page with more behind it", `<div data-nextUrl="/images/async?q=x&amp;first=34&amp;count=35">` + images.String(), search.CatImage, 1, "34"},
		{"list that starts over", `<div data-nextUrl="/images/async?q=x&amp;first=665&amp;count=7">` + images.String(), search.CatImage, 3000, ""},
		{"no stated offset, short page", images.String(), search.CatImage, 1, ""},
		{"beyond the limit", `<div data-nextUrl="/images/async?q=x&amp;first=10001&amp;count=7">` + images.String(), search.CatImage, 9990, ""},
	} {
		page, err := parseBing([]byte(c.body), c.category, "Bing", c.first)
		if err != nil || page.NextCursor != c.want {
			t.Errorf("%s: next=%q err=%v, want %q", c.name, page.NextCursor, err, c.want)
		}
	}
}

func TestBingTellsAnEmptyPageFromChangedMarkup(t *testing.T) {
	for _, c := range []struct {
		name, body string
		category   search.Category
		empty      bool
	}{
		{"end of videos", fixture(t, "bing_videos_end.html"), search.CatVideo, true},
		{"no results element", `<li class="b_no"><h1>There are no matches</h1></li>`, search.CatVideo, true},
		{"empty image list", `<ul class="dgControl_list "></ul>`, search.CatImage, true},
		{"style names only", `<style>.b_nochevshadow{} .b_nonfirsttopb{}</style><div>panda</div>`, search.CatVideo, false},
		{"videos in unknown cards", `<div class="dg_b" beg="0" end="29"><div other="{}"></div></div>`, search.CatVideo, false},
		{"images in unknown cards", `<ul class="dgControl_list "><li data-idx="1"><a data="{}"></a></li></ul>`, search.CatImage, false},
		{"challenge", `<html><title>One more step</title></html>`, search.CatImage, false},
	} {
		page, err := parseBing([]byte(c.body), c.category, "Bing", 1)
		if (err == nil) != c.empty || len(page.Results) != 0 || page.NextCursor != "" {
			t.Errorf("%s: page=%+v err=%v", c.name, page, err)
		}
	}
}

func TestBingAttributeSkipsLookalikes(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`<a m="{1}">`, "{1}"},
		{`<a m = '{"x":1}'>`, `{"x":1}`},
		{"<a\n\tm=\"{1}\">", "{1}"},
		{`<a data-m="{0}" m="{1}">`, "{1}"},
		{`<a item="{0}" m="{1}">`, "{1}"},
		{`<script>var m = "text"</script><a m="{1}">`, "{1}"},
		{`m="{0}" <a m="{1}">`, "{1}"},
		{`<a m="{1`, ""}, {`<a m=`, ""}, {`<a m`, ""}, {`<a m="`, ""}, {``, ""},
	} {
		got := ""
		if start, end := bingAttribute([]byte(c.body), "m", 0); start >= 0 {
			got = c.body[start:end]
		}
		if got != c.want {
			t.Errorf("%q: %q, want %q", c.body, got, c.want)
		}
	}
}

func TestBingMalformedCardsDegradeOrFail(t *testing.T) {
	good := bingImage(1)
	page, err := parseBing([]byte(good+`<a m="{broken"></a><a m="{}"></a>`), search.CatImage, "Bing", 1)
	if err != nil || !page.Degraded || len(page.Results) != 1 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	if _, err := parseBing([]byte(`<a m="{broken"></a>`), search.CatImage, "Bing", 1); search.FailureReason(err) != "bad_response" {
		t.Fatalf("err=%v", err)
	}
}

func TestOnlyBingSearchesAhead(t *testing.T) {
	for _, source := range fixtureSources(t, 0, func(*http.Request) (*http.Response, error) { return nil, context.Canceled }) {
		ahead, ok := source.(search.AheadSource)
		if want := strings.HasPrefix(source.Name(), "Bing "); ok != want || (ok && !ahead.SearchesAhead()) {
			t.Errorf("%s: implements=%v", source.Name(), ok)
		}
	}
}

// Bing's own offset points behind all cards of a page. The cards above the page
// limit are then on no page at all.
func TestCardsAboveThePageLimitAreNotSkipped(t *testing.T) {
	var body strings.Builder
	body.WriteString(`<div data-nextUrl="/images/async?q=x&amp;first=61&amp;count=35">`)
	for i := range 60 {
		body.WriteString(bingImage(i))
	}
	page, err := parseBing([]byte(body.String()), search.CatImage, "Bing images", 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprint(len(page.Results) + 1); page.NextCursor != want {
		t.Fatalf("%d of 60 cards returned, the next page starts at %s", len(page.Results), page.NextCursor)
	}
}
