package bot

import (
	"net/url"
	"path"
	"strings"

	"searchy/internal/httpx"
	"searchy/internal/search"
)

const (
	maxInlineResults  = 50 // Telegram's limits for one answer and one result id
	maxInlineResultID = 64
)

// inlineReady returns the results Telegram will accept in one inline answer,
// whichever backend found them. Telegram refuses the whole answer for a single
// bad URL or a repeated id, so what cannot be repaired from the result's own
// URLs is left out.
//
// The native sources already meet these rules. SearXNG passes on what its
// engines return.
func inlineReady(results []search.MediaResult) []search.MediaResult {
	out := make([]search.MediaResult, 0, min(len(results), maxInlineResults))
	seen := make(map[string]struct{}, len(results))
	for _, r := range results {
		if len(out) == maxInlineResults {
			break
		}
		if _, repeated := seen[r.ID]; repeated || r.ID == "" || len(r.ID) > maxInlineResultID {
			continue
		}
		r.ThumbURL, r.TileURL = bestPhoto(r.ThumbURL, r.TileURL), bestPhoto(r.TileURL)
		switch r.Category {
		case search.CatImage:
			fits := r.Width <= 0 || r.Height <= 0 || photoFits(r.Width, r.Height)
			photo := r.ThumbURL
			if fits {
				photo = bestPhoto(r.MediaURL, r.ThumbURL)
			}
			if !fits || photo != r.MediaURL {
				r.MediaURL, r.Width, r.Height = photo, 0, 0 // the size was the original's
			}
			if r.ThumbURL == "" {
				r.ThumbURL = photo
			}
		case search.CatVideo:
			if !httpx.PublicURL(r.PageURL) {
				continue
			}
		default:
			continue
		}
		if r.ThumbURL == "" {
			continue
		}
		seen[r.ID] = struct{}{}
		out = append(out, r)
	}
	return out
}

// bestPhoto picks the first URL that names a JPEG, the only format Telegram
// takes in an inline photo. Failing that it settles for one that does not say:
// some CDNs, Dailymotion's among them, serve JPEG covers from bare paths.
func bestPhoto(urls ...string) string {
	unnamed := ""
	for _, raw := range urls {
		if !httpx.PublicURL(raw) {
			continue
		}
		switch formatOf(raw) {
		case formatJPEG:
			return raw
		case formatUnnamed:
			if unnamed == "" {
				unnamed = raw
			}
		}
	}
	return unnamed
}

type mediaFormat int

const (
	formatUnnamed mediaFormat = iota // nothing in the URL tells
	formatJPEG
	formatOther
)

func formatOf(raw string) mediaFormat {
	u, err := url.Parse(raw)
	if err != nil {
		return formatOther
	}
	host, query := strings.ToLower(u.Hostname()), u.Query()
	asksForJPEG := false
	for _, key := range []string{"format", "fm", "fmt", "ext"} {
		switch strings.ToLower(query.Get(key)) {
		case "":
		case "jpg", "jpeg", "pjpg":
			asksForJPEG = true
		default:
			return formatOther
		}
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".jpg", ".jpeg":
		return formatJPEG
	case ".svg", ".gif", ".webp", ".avif", ".png", ".bmp", ".tif", ".tiff", ".pdf", ".mp4", ".webm":
		return formatOther
	}
	switch {
	case bingCopy(host, u), strings.HasSuffix(host, ".ytimg.com"),
		asksForJPEG && (host == "images.unsplash.com" || host == "images.pexels.com"):
		return formatJPEG
	}
	return formatUnnamed
}

// bingCopy matches the pictures Bing serves itself, always as JPEG: thumbnails
// on *.mm.bing.net or *.explicit.bing.net and full-size copies on th.bing.com, as /th?id=X or /th/id/X.
func bingCopy(host string, u *url.URL) bool {
	if host != "th.bing.com" && !strings.HasSuffix(host, ".mm.bing.net") && !strings.HasSuffix(host, ".explicit.bing.net") {
		return false
	}
	if u.Path == "/th" || u.Path == "/th/" {
		return u.Query().Get("id") != ""
	}
	id, ok := strings.CutPrefix(u.Path, "/th/id/")
	return ok && id != "" && !strings.Contains(id, "/")
}

// photoFits reports whether Telegram accepts a photo of this size: the sides add
// up to 10000 at most and differ no more than twentyfold.
func photoFits(width, height int) bool {
	return width > 0 && height > 0 && width <= 10000 && height <= 10000 &&
		width+height <= 10000 && max(width, height) <= 20*min(width, height)
}
