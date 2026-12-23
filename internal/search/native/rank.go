package native

import (
	"net/url"
	"sort"
	"strings"
	"unicode"

	"searchy/internal/search"
)

// Rank combines provider positions, literal title coverage and corroboration.
// The caller filters requested categories; when both remain, close-quality
// candidates receive a modest category-diversity preference.
func Rank(query string, candidates []search.MediaResult, limit int) []search.MediaResult {
	if limit <= 0 {
		return nil
	}
	unique := make(map[string]search.MediaResult, len(candidates))
	for _, r := range candidates {
		if (r.Category != search.CatImage && r.Category != search.CatVideo) || !validHTTPS(r.PageURL) || photoURL(r.ThumbURL) == "" || (r.Category == search.CatImage && photoURL(r.MediaURL) == "") || (r.MediaURL != "" && !validHTTPS(r.MediaURL)) {
			continue
		}
		key := canonicalURL(r.MediaURL)
		if r.Category == search.CatVideo {
			key = canonicalVideoURL(r.PageURL)
			// Fallback providers use their own IDs. Normalize these too so a
			// late variant can be recognized after an earlier page was frozen.
			r.ID = resultID(r.Category, r.PageURL)
		}
		// Provider IDs can identify the same origin behind different JPEG previews.
		if r.ID != "" {
			key = r.ID
		}
		key = string(r.Category) + "\x00" + key
		r.Engines = engineNames(r)
		r.Positions = append([]int(nil), r.Positions...)
		if old, ok := unique[key]; ok {
			old.SourceOrder = min(max(old.SourceOrder, 0), max(r.SourceOrder, 0))
			if coverage(query, r.Title) > coverage(query, old.Title) {
				old.Title = r.Title
			}
			mergePhoto(&old, r)
			if old.DurationSec == 0 {
				old.DurationSec = r.DurationSec
			}
			for _, name := range r.Engines {
				if !contains(old.Engines, name) {
					old.Engines = append(old.Engines, name)
				}
			}
			unique[key] = old
		} else {
			if r.ID == "" {
				r.ID = resultID(r.Category, r.MediaURL)
				if r.Category == search.CatVideo {
					r.ID = resultID(r.Category, r.PageURL)
				}
			}
			unique[key] = r
		}
	}
	ranked := make([]search.MediaResult, 0, len(unique))
	for _, r := range unique {
		position := max(r.SourceOrder, 0)
		r.RankScore = 0.60/(1+float64(position)/8) + 0.27*coverage(query, r.Title) + 0.08*float64(min(len(r.Engines), 3))/3 + 0.05*quality(r)
		ranked = append(ranked, r)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].RankScore != ranked[j].RankScore {
			return ranked[i].RankScore > ranked[j].RankScore
		}
		if ranked[i].ID != ranked[j].ID {
			return ranked[i].ID < ranked[j].ID
		}
		return ranked[i].PageURL < ranked[j].PageURL
	})
	return diversify(ranked, limit)
}

// mergePhoto gives a result the larger of two variants of the same picture, as
// one set. An unchecked original is kept from either variant, unless the photo
// to send is already as good.
func mergePhoto(dst *search.MediaResult, src search.MediaResult) {
	if src.Width*src.Height > dst.Width*dst.Height {
		dst.MediaURL, dst.ThumbURL, dst.TileURL = src.MediaURL, src.ThumbURL, src.TileURL
		dst.Width, dst.Height = src.Width, src.Height
	}
	if dst.OriginalURL == "" {
		dst.OriginalURL, dst.OriginalWidth, dst.OriginalHeight = src.OriginalURL, src.OriginalWidth, src.OriginalHeight
	}
	if dst.OriginalURL == "" {
		return
	}
	if canonicalURL(dst.MediaURL) == canonicalURL(dst.OriginalURL) || (dst.Width >= dst.OriginalWidth && dst.Height >= dst.OriginalHeight) {
		dst.OriginalURL, dst.OriginalWidth, dst.OriginalHeight = "", 0, 0
	}
}

func quality(r search.MediaResult) float64 {
	// A preview says little about the picture behind it.
	width, height := max(r.Width, r.OriginalWidth), max(r.Height, r.OriginalHeight)
	if width >= 640 && height >= 360 {
		return 1
	}
	if width >= 320 && height >= 180 {
		return 0.5
	}
	return 0
}

func engineNames(r search.MediaResult) []string {
	var names []string
	for _, name := range append([]string{r.Engine}, r.Engines...) {
		if name != "" && !contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// diversify picks greedily, so it looks at the remaining tail for every pick.
// Sites are resolved once up front: the engine ranks pools of hundreds while it
// holds its lock.
func diversify(ranked []search.MediaResult, limit int) []search.MediaResult {
	type candidate struct {
		index, site int
		video       int // 1 for a video, 0 for an image
		score       float64
	}
	rest := make([]candidate, len(ranked))
	sites := make(map[string]int)
	var present [2]bool
	for i, r := range ranked {
		name := siteOf(r.PageURL)
		site, ok := sites[name]
		if !ok {
			site = len(sites)
			sites[name] = site
		}
		c := candidate{index: i, site: site, score: r.RankScore}
		if r.Category == search.CatVideo {
			c.video = 1
		}
		present[c.video] = true
		rest[i] = c
	}
	out := make([]search.MediaResult, 0, min(limit, len(ranked)))
	fromSite := make([]int, len(sites))
	var picked [2]int
	for len(rest) > 0 && len(out) < limit {
		pick, best := 0, -1.0
		for i, c := range rest {
			// Do not displace a much more relevant result solely for diversity.
			if c.score < rest[0].score-0.20 {
				break
			}
			score := c.score - 0.09*float64(fromSite[c.site])
			if present[0] && present[1] {
				score -= 0.08 * float64(max(picked[c.video]-picked[1-c.video], 0))
			}
			if score > best {
				pick, best = i, score
			}
		}
		c := rest[pick]
		fromSite[c.site]++
		picked[c.video]++
		out = append(out, ranked[c.index])
		rest = append(rest[:pick], rest[pick+1:]...)
	}
	return out
}

func siteOf(page string) string {
	u, err := url.Parse(page)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func coverage(query, title string) float64 {
	tokens := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(tokens) == 0 {
		return 0
	}
	words := make(map[string]bool)
	for _, word := range strings.FieldsFunc(strings.ToLower(title), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		words[word] = true
	}
	seen, matches := make(map[string]bool), 0
	for _, token := range tokens {
		if seen[token] {
			continue
		}
		seen[token] = true
		if words[token] || (isCJK(token) && strings.Contains(strings.ToLower(title), token)) {
			matches++
		}
	}
	return float64(matches) / float64(len(seen))
}

func isCJK(token string) bool {
	for _, r := range token {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			return true
		}
	}
	return false
}
