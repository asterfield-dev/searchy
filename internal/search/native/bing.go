package native

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"searchy/internal/search"
)

type bing struct {
	http     *fetcher
	safe     int
	category search.Category
	pause    pause
}

func newBing(h *fetcher, safe int, category search.Category) *bing {
	// Bing is the main source, so it stays off only long enough to let a burst
	// pass, and no Retry-After can silence it for more than two minutes.
	return &bing{http: h, safe: safe, category: category, pause: pause{usual: 30 * time.Second, longest: 2 * time.Minute}}
}

func (b *bing) Name() string              { return "Bing " + string(b.category) }
func (b *bing) Category() search.Category { return b.category }

// SearchesAhead reports that Bing tolerates requests for guessed queries. The
// other sources refuse service after a handful, so they do not implement it.
func (b *bing) SearchesAhead() bool { return true }

func (b *bing) SearchSource(ctx context.Context, request search.SourceRequest) (search.SourcePage, error) {
	if b.pause.active() {
		return search.SourcePage{}, search.ErrSourcePaused
	}
	first, err := numericCursor(request.Cursor, 1)
	if err != nil {
		return search.SourcePage{}, err
	}
	l := resolveLocale(request.Language)
	params := url.Values{
		"q": {request.Query}, "first": {strconv.Itoa(first)}, "count": {"35"},
		"adlt": {[]string{"off", "moderate", "strict"}[b.safe]},
	}
	if l.market != "" {
		params.Set("mkt", l.market)
		params.Set("setlang", l.language)
		params.Set("cc", l.country)
	}
	endpoint := "/images/async"
	if b.category == search.CatVideo {
		endpoint = "/videos/asyncv2"
		params.Set("async", "content")
	} else {
		params.Set("mmasync", "1")
	}
	body, err := b.http.get(ctx, "https://www.bing.com"+endpoint+"?"+params.Encode(), l.acceptLanguage(), "")
	if err != nil {
		return search.SourcePage{}, b.pause.after(err)
	}
	return parseBing(body, b.category, b.Name(), first)
}

type flexibleInt int

func (n *flexibleInt) UnmarshalJSON(data []byte) error {
	value := strings.Trim(string(data), `"`)
	i, _ := strconv.Atoi(value)
	*n = flexibleInt(max(i, 0))
	return nil
}

// bingRecord is the JSON Bing attaches to a result card.
type bingRecord struct {
	ID             string          `json:"mid"`
	Media          string          `json:"murl"`
	Thumb          string          `json:"turl"`
	Page           string          `json:"purl"`
	Title          string          `json:"t"`
	AlternateTitle string          `json:"vt"`
	Description    string          `json:"desc"`
	Width          flexibleInt     `json:"w"`
	Height         flexibleInt     `json:"h"`
	Duration       json.RawMessage `json:"du"`
	ThumbnailID    string          `json:"thid"`
}

// bingCard is one result: its JSON attribute and the markup that follows, up
// to the next card.
type bingCard struct{ data, markup []byte }

// parseBing reads one result page. first is the one-based position the page
// was requested at.
func parseBing(body []byte, category search.Category, engine string, first int) (search.SourcePage, error) {
	name := "m"
	if category == search.CatVideo {
		name = "vrhm"
	}
	cards := bingCards(body, name)
	if len(cards) == 0 && category == search.CatVideo {
		// Only the first video page has the full record. Continuations carry a
		// short one and keep the title and duration in the markup.
		cards = bingCards(body, "mmeta")
	}
	if len(cards) == 0 {
		// A challenge, consent page or changed markup must not become a cached
		// successful empty page. Only known empty containers are accepted.
		if bingEmpty(body) {
			return search.SourcePage{}, nil
		}
		return search.SourcePage{}, errResponse
	}
	page := search.SourcePage{Results: make([]search.MediaResult, 0, min(pageSize, len(cards)))}
	consumed, decoded := 0, 0
	for i, card := range cards {
		if len(page.Results) == pageSize {
			break
		}
		consumed++
		var record bingRecord
		if json.Unmarshal([]byte(html.UnescapeString(string(card.data))), &record) != nil || (record.Media == "" && record.Page == "") {
			page.Degraded = true
			continue
		}
		decoded++
		result, ok := record.image(engine, first-1+i, card.markup)
		if category == search.CatVideo {
			result, ok = record.video(engine, first-1+i, card.markup)
		}
		if ok {
			page.Results = append(page.Results, result)
		}
	}
	if decoded == 0 {
		return search.SourcePage{}, errResponse
	}
	if next := bingNext(body, category, first, consumed, len(cards)); next > first && next <= maxOffset {
		page.NextCursor = strconv.Itoa(next)
	}
	return page, nil
}

// bingCards splits a page at every name="{...}" attribute.
func bingCards(body []byte, name string) []bingCard {
	var cards []bingCard
	start, end := bingAttribute(body, name, 0)
	for start >= 0 {
		nextStart, nextEnd := bingAttribute(body, name, end)
		limit := len(body)
		if nextStart >= 0 {
			limit = nextStart
		}
		cards = append(cards, bingCard{data: body[start:end], markup: body[end:limit]})
		start, end = nextStart, nextEnd
	}
	return cards
}

// bingAttribute returns the bounds of the next JSON attribute value at or after
// from, or a negative start. Scripts on the page can hold the same name, so the
// name must follow a space and its quoted value must open an object.
func bingAttribute(body []byte, name string, from int) (int, int) {
	needle := []byte(name)
	for {
		at := bytes.Index(body[from:], needle)
		if at < 0 {
			return -1, -1
		}
		at += from
		from = at + len(needle)
		if at == 0 || !isSpace(body[at-1]) {
			continue
		}
		i := skipSpace(body, from)
		if i == len(body) || body[i] != '=' {
			continue
		}
		i = skipSpace(body, i+1)
		if i+1 >= len(body) || (body[i] != '"' && body[i] != '\'') || body[i+1] != '{' {
			continue
		}
		length := bytes.IndexByte(body[i+1:], body[i])
		if length < 0 {
			return -1, -1
		}
		return i + 1, i + 1 + length
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\n' || c == '\r' || c == '\t' }

func skipSpace(body []byte, i int) int {
	for i < len(body) && isSpace(body[i]) {
		i++
	}
	return i
}

var (
	bingImageNext  = regexp.MustCompile(`data-nextUrl="[^"]*?[?;]first=([0-9]{1,6})&`)
	bingVideoRange = regexp.MustCompile(`beg="([0-9]{1,6})" end="([0-9]{1,6})"`)
	bingVideoThumb = regexp.MustCompile(`(?:data-src-hq|data-src|src)\s*=\s*(?:"(https://[^"]+)"|'(https://[^']+)')`)
	bingVideoTitle = regexp.MustCompile(`mc_vtvc_title[^>]*? title="([^"]+)"`)
	bingVideoTime  = regexp.MustCompile(`mc_bc_rc items">([0-9:]{1,12})<`)
)

// bingNext returns the position of the following page, or 0 at the end. Bing
// states it itself: a video page mixes extra cards into its organic results, so
// counting cards would skip the ones that come next.
func bingNext(body []byte, category search.Category, first, consumed, cards int) int {
	if category == search.CatVideo {
		if _, end, ok := videoRange(body); ok {
			return end + 2 // the range is zero-based, positions are one-based
		}
	} else if match := bingImageNext.FindSubmatch(body); match != nil {
		next, _ := strconv.Atoi(string(match[1]))
		return next
	}
	if cards >= 35 || consumed < cards {
		return first + consumed
	}
	return 0
}

func videoRange(body []byte) (begin, end int, ok bool) {
	match := bingVideoRange.FindSubmatch(body)
	if match == nil {
		return 0, 0, false
	}
	begin, _ = strconv.Atoi(string(match[1]))
	end, _ = strconv.Atoi(string(match[2]))
	return begin, end, true
}

// bingEmpty recognizes a page that has no cards because nothing was found.
func bingEmpty(body []byte) bool {
	if begin, end, ok := videoRange(body); ok {
		return end < begin
	}
	text := bytes.ToLower(body)
	// Without its quotes b_no also matches style names such as b_nochevshadow.
	for _, marker := range []string{`class="b_no"`, "mc_vtvc_noresults", "no results", "noresults"} {
		if bytes.Contains(text, []byte(marker)) {
			return true
		}
	}
	// A list that still has items but no readable cards is changed markup.
	list := bytes.Index(text, []byte("dgcontrol_list"))
	return list >= 0 && !bytes.Contains(text[list:], []byte("<li"))
}

func (r bingRecord) title() string {
	return html.UnescapeString(cmp.Or(r.Title, r.AlternateTitle, r.Description))
}

func (r bingRecord) video(engine string, order int, markup []byte) (search.MediaResult, bool) {
	page := r.Page
	if !validHTTPS(page) {
		page = r.Media
	}
	id := r.ThumbnailID
	if u, err := url.Parse(r.Thumb); id == "" && err == nil && bingThumbnail(u) {
		// The short record links a 160x120 thumb. Its id gives the full cover.
		id = u.Query().Get("id")
	}
	thumb := r.Thumb
	if id != "" && len(id) < 256 {
		thumb = "https://tse1.mm.bing.net/th?" + url.Values{"id": {id}, "pid": {"2.1"}}.Encode()
	}
	if photoURL(thumb) == "" {
		for _, match := range bingVideoThumb.FindAllSubmatch(markup, -1) {
			if candidate := photoURL(html.UnescapeString(string(match[1]) + string(match[2]))); candidate != "" {
				thumb = candidate
				break
			}
		}
	}
	title, length := r.title(), strings.Trim(string(r.Duration), `"`)
	if match := bingVideoTitle.FindSubmatch(markup); title == "" && match != nil {
		title = html.UnescapeString(string(match[1]))
	}
	if match := bingVideoTime.FindSubmatch(markup); length == "" && match != nil {
		length = string(match[1])
	}
	result, ok := mediaResult(search.CatVideo, engine, title, r.Media, thumb, page, order, int(r.Width), int(r.Height))
	result.DurationSec = duration(length)
	return result, ok
}

// maxCopyPixels bounds the pictures taken from Bing's own copy. Bing cuts that
// copy at 2 MiB, which leaves the lower part of a larger picture black. This
// many pixels stay below the cut at up to 1.5 bytes each; the heaviest of 48
// sampled originals had 1.03.
const maxCopyPixels = 1_400_000

func (r bingRecord) image(engine string, order int, markup []byte) (search.MediaResult, bool) {
	link := bingDetailLink(markup, r.ID)
	width, height := int(r.Width), int(r.Height)
	if width == 0 || height == 0 {
		width, _ = strconv.Atoi(link.Get("expw"))
		height, _ = strconv.Atoi(link.Get("exph"))
	}
	result, ok := mediaResult(search.CatImage, engine, r.title(), r.Media, r.Thumb, r.Page, order, width, height)
	if !ok {
		return result, false
	}
	// Telegram downloads the photo itself when a card is picked and sends
	// nothing if that fails, so the choice is by reliability first. A plain GET
	// failed for 10 of 54 JPEG originals (dead links, refusals, lost connections,
	// WebP under a .jpg name) and for 53 of 57 unsigned Bing copies. All 60
	// previews and all 5 signed copies arrived. Bing signs only the copies of
	// http originals.
	for _, copied := range []string{link.Get("mediaurl"), link.Get("cdnurl")} {
		u, err := url.Parse(copied)
		if err == nil && photoURL(copied) != "" && bingSignedCopy(u) && u.Query().Get("riu") == r.Media &&
			photoGeometry(width, height) && width*height <= maxCopyPixels {
			result.MediaURL, result.Width, result.Height = copied, width, height
			return result, true
		}
	}
	if providerJPEGPreview(result.ThumbURL) {
		result.MediaURL = result.ThumbURL
		result.Width, result.Height = bingPreviewSize(width, height)
	}
	return result, true
}

// bingDetailLink returns the parameters of a card's link to its detail view,
// which describe the original. They also echo the query: use them and drop them.
func bingDetailLink(markup []byte, id string) url.Values {
	const prefix = `href="/images/search?`
	_, rest, ok := bytes.Cut(markup, []byte(prefix))
	if !ok {
		return nil
	}
	raw, _, ok := bytes.Cut(rest, []byte(`"`))
	if !ok {
		return nil
	}
	link, err := url.ParseQuery(html.UnescapeString(string(raw)))
	if err != nil || (id != "" && link.Get("id") != id) {
		return nil
	}
	return link
}

// bingPreviewSize returns the size of Bing's preview of an original: 474 pixels
// wide, never enlarged. It matched 60 of 60 previews to the pixel, none of them
// taller than twice its width, so taller pictures stay without a size.
func bingPreviewSize(width, height int) (int, int) {
	if width <= 0 || height <= 0 || height > 2*width || width > 20*height {
		return 0, 0
	}
	if width <= 474 {
		return width, height
	}
	return 474, 474 * height / width
}
