package native

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"searchy/internal/search"
)

func validHTTPS(raw string) bool {
	if len(raw) == 0 || len(raw) > 4096 || strings.ContainsAny(raw, "\\ \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Host == "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasSuffix(host, ".") || !strings.Contains(host, ".") {
		return false
	}
	// Providers never need literal hosts. Reject them, including IPv4-mapped IPv6,
	// rather than let Telegram or an image downloader reach a private endpoint.
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, suffix := range []string{".local", ".localhost", ".internal", ".lan", ".home", ".onion", ".test", ".invalid"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	numeric := true
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if r < '0' || r > '9' {
				numeric = false
			}
			if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-') {
				return false
			}
		}
	}
	return !numeric && len(host) <= 253
}

func photoURL(raw string) string {
	if !validHTTPS(raw) {
		return ""
	}
	u, _ := url.Parse(raw)
	ext := strings.ToLower(path.Ext(u.Path))
	query := u.Query()
	for _, key := range []string{"format", "fm", "fmt", "ext"} {
		if v := strings.ToLower(query.Get(key)); v != "" && v != "jpg" && v != "jpeg" && v != "pjpg" {
			return ""
		}
	}
	switch ext {
	case ".svg", ".gif", ".webp", ".avif", ".png", ".bmp", ".tif", ".tiff", ".pdf", ".mp4", ".webm":
		return ""
	case ".jpg", ".jpeg":
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if bingThumbnail(u) || bingSignedCopy(u) {
		return raw
	}
	if strings.HasSuffix(host, ".ytimg.com") || host == "i.ytimg.com" {
		return raw
	}
	// These origins explicitly negotiate JPEG through a documented format flag.
	if (host == "images.unsplash.com" || host == "images.pexels.com") && (query.Get("fm") == "jpg" || query.Get("format") == "jpg") {
		return raw
	}
	return ""
}

func firstPhoto(values ...string) string {
	for _, v := range values {
		if photo := photoURL(v); photo != "" {
			return photo
		}
	}
	return ""
}

func providerJPEGPreview(raw string) bool {
	if photoURL(raw) == "" {
		return false
	}
	u, _ := url.Parse(raw)
	return bingThumbnail(u)
}

// bingThumbnail matches Bing's JPEG thumbnail service in both of its URL shapes:
// /th?id=OIP.x (Bing Images) and /th/id/OVP.x (Bing video covers, also used by
// DuckDuckGo Videos).
func bingThumbnail(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	if !strings.HasSuffix(host, ".mm.bing.net") && !strings.HasSuffix(host, explicitHost) {
		return false
	}
	if u.Path == "/th" || u.Path == "/th/" {
		return u.Query().Get("id") != ""
	}
	id, ok := strings.CutPrefix(u.Path, "/th/id/")
	return ok && id != "" && !strings.Contains(id, "/")
}

// explicitHost serves the thumbs of pictures that Bing marks as explicit. It
// turns up even in answers to moderate searches.
const explicitHost = ".explicit.bing.net"

func explicitPhoto(r search.MediaResult) bool {
	for _, raw := range []string{r.ThumbURL, r.MediaURL} {
		if u, err := url.Parse(raw); err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), explicitHost) {
			return true
		}
	}
	return false
}

// safeResults drops explicit pictures unless the operator turned filtering off.
func safeResults(results []search.MediaResult, safe int) []search.MediaResult {
	if safe == 0 {
		return results
	}
	return slices.DeleteFunc(results, explicitPhoto)
}

// bingSignedCopy matches Bing's copy of an http original, and only when that
// original is a JPEG: /th/id/R.<md5>?riu=<original>&ehk=<signature>&pid=ImgRaw.
// Copies without a signature mostly answer 404.
func bingSignedCopy(u *url.URL) bool {
	hash, ok := strings.CutPrefix(u.Path, "/th/id/R.")
	if !ok || len(hash) != 32 || strings.Trim(hash, "0123456789abcdef") != "" || strings.ToLower(u.Host) != "th.bing.com" {
		return false
	}
	q := u.Query()
	if q.Get("pid") != "ImgRaw" || q.Get("ehk") == "" || q.Has("w") || q.Has("h") {
		return false
	}
	original, err := url.Parse(q.Get("riu"))
	if err != nil || original.Host == "" || (original.Scheme != "http" && original.Scheme != "https") {
		return false
	}
	ext := strings.ToLower(path.Ext(original.Path))
	return ext == ".jpg" || ext == ".jpeg"
}

// tileWidth is the width of a picker tile. A tile is about 100dp high, 275 to
// 300 pixels on a phone. For 24 previews the mean was 10 KB at 240 pixels, 18 KB
// at 320 and 22 KB at 360, against 42 KB in full: 320 more than halves the
// download, and 240 would be enlarged almost twice.
const tileWidth = "320"

// tileURL returns a lighter JPEG of the same picture and shape, or "" when the
// provider is not known to have one.
func tileURL(thumb string) string {
	if photoURL(thumb) == "" {
		return ""
	}
	u, err := url.Parse(thumb)
	if err != nil {
		return ""
	}
	switch host := strings.ToLower(u.Hostname()); {
	case bingThumbnail(u):
		for key := range u.Query() {
			// Already sized, possibly cropped: a second width could distort it.
			if strings.EqualFold(key, "w") || strings.EqualFold(key, "h") {
				return ""
			}
		}
		// Bing scales by width, keeps the shape and never enlarges.
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += "w=" + tileWidth
		return u.String()
	case host == "i.ytimg.com":
		// mqdefault exists for every video and is 16:9 like these two covers.
		// hqdefault is 4:3 and has no smaller copy of that shape worth showing.
		dir, name := path.Split(u.Path)
		if strings.HasPrefix(dir, "/vi/") && (name == "maxresdefault.jpg" || name == "hq720.jpg") {
			return "https://i.ytimg.com" + dir + "mqdefault.jpg"
		}
	case host == "thumb.wikimedia.org":
		// Wikimedia serves only fixed widths; 330 is the one nearest to a tile.
		// A 1280 thumb proves that the original is wide enough for it.
		address, _, _ := strings.Cut(thumb, "?")
		slash := strings.LastIndex(address, "/")
		if name, ok := strings.CutPrefix(address[slash+1:], "1280px-"); ok && strings.Contains(address, "/thumb/") {
			return address[:slash+1] + "330px-" + name
		}
	}
	return ""
}

func resultID(category search.Category, raw string) string {
	identity := canonicalURL(raw)
	if category == search.CatVideo {
		identity = canonicalVideoURL(raw)
	}
	sum := sha256.Sum256([]byte(string(category) + "\x00" + identity))
	return hex.EncodeToString(sum[:12])
}

func canonicalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Host = strings.ToLower(u.Host)
	if u.Port() == "443" && u.Scheme == "https" {
		u.Host = u.Hostname()
	}
	u.Fragment = ""
	q := u.Query()
	for key := range q {
		if strings.HasPrefix(strings.ToLower(key), "utm_") || key == "fbclid" || key == "gclid" {
			q.Del(key)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func canonicalVideoURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if validHTTPS(raw) {
		id := ""
		switch strings.ToLower(u.Hostname()) {
		case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com":
			if u.Path == "/watch" {
				q, err := url.ParseQuery(u.RawQuery)
				if err == nil && len(q["v"]) == 1 {
					id = q.Get("v")
				}
			} else {
				parts := strings.Split(u.Path, "/")
				if len(parts) == 3 && (parts[1] == "shorts" || parts[1] == "embed" || parts[1] == "live") {
					id = parts[2]
				}
			}
		case "youtu.be":
			id = strings.TrimPrefix(u.Path, "/")
		}
		if validYouTubeID(id) {
			return "https://www.youtube.com/watch?v=" + id
		}
	}
	// Unknown platforms and routes may use any query parameter or fragment as
	// content identity. Preserve them rather than applying YouTube's rules.
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

func validYouTubeID(id string) bool {
	if len(id) != 11 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func photoGeometry(width, height int) bool {
	return width > 0 && height > 0 && width <= 10000 && height <= 10000 && width+height <= 10000 && max(width, height) <= 20*min(width, height)
}

// bingPreviewSize returns the size of Bing's preview of an original: 474 pixels
// wide, never enlarged. It matched 60 of 60 previews to the pixel, none of them
// taller than twice its width, so taller pictures stay without a size.
func bingPreviewSize(width, height int) (int, int) {
	if width <= 0 || height <= 0 || width > 1<<20 || height > 2*width || width > 20*height {
		return 0, 0
	}
	if width <= 474 {
		return width, height
	}
	return 474, 474 * height / width
}

func mediaResult(category search.Category, engine, title, original, thumb, page string, order, width, height int) (search.MediaResult, bool) {
	// Providers quote some addresses with raw spaces, such as the search pages
	// of photo stocks. They are valid once encoded.
	page = strings.ReplaceAll(page, " ", "%20")
	originalPhoto := ""
	if category == search.CatImage {
		if photoGeometry(width, height) {
			originalPhoto = photoURL(original)
		}
		thumb = photoURL(thumb)
		if originalPhoto == "" && thumb != "" && canonicalURL(thumb) == canonicalURL(original) {
			thumb = ""
		}
		thumb = firstPhoto(thumb, originalPhoto)
	} else {
		thumb = firstPhoto(thumb, original)
	}
	if thumb == "" || !validHTTPS(page) {
		return search.MediaResult{}, false
	}
	media := thumb
	key := strings.ReplaceAll(original, " ", "%20")
	var unchecked search.MediaResult // carries only the Original fields
	switch {
	case category == search.CatVideo:
		key = page
	case category != search.CatImage:
		return search.MediaResult{}, false
	case providerJPEGPreview(thumb):
		// Telegram downloads the photo itself when a card is picked and sends
		// nothing if that fails. A plain GET failed for 10 of 54 JPEG originals
		// (dead links, refusals, lost connections, WebP under a .jpg name) and
		// for none of 60 Bing previews. The preview is sent until a PhotoChecker
		// has seen the original.
		previewWidth, previewHeight := bingPreviewSize(width, height)
		if originalPhoto != "" && (previewWidth != width || previewHeight != height) {
			unchecked.OriginalURL, unchecked.OriginalWidth, unchecked.OriginalHeight = originalPhoto, width, height
		}
		width, height = previewWidth, previewHeight
	case originalPhoto != "":
		media = originalPhoto
	default:
		// Source dimensions describe the original, not this separate preview.
		width, height = 0, 0
	}
	if !validHTTPS(key) {
		// An http original cannot be sent but still identifies the picture,
		// while the preview's host changes from one answer to the next.
		if rest, ok := strings.CutPrefix(key, "http://"); ok && validHTTPS("https://"+rest) {
			key = "https://" + rest
		} else {
			key = media
		}
	}
	title = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\ue000' || r == '\ue001' {
			return -1
		}
		return r
	}, title))
	if title == "" {
		title = "Image"
		if category == search.CatVideo {
			title = "Video"
		}
	}
	if runes := []rune(title); len(runes) > 120 {
		title = string(runes[:120])
	}
	u, _ := url.Parse(page)
	return search.MediaResult{
		Category: category, ID: resultID(category, key), Title: title,
		MediaURL: media, ThumbURL: thumb, TileURL: tileURL(thumb), PageURL: page, Author: u.Hostname(),
		Engine: engine, Engines: []string{engine}, SourceOrder: max(order, 0),
		Width: max(width, 0), Height: max(height, 0), Pool: search.PoolCore,
		OriginalURL: unchecked.OriginalURL, OriginalWidth: unchecked.OriginalWidth, OriginalHeight: unchecked.OriginalHeight,
	}, true
}

func duration(raw string) int {
	if len(raw) > 12 {
		return 0
	}
	total := 0
	for _, part := range strings.Split(raw, ":") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 0 || n > 86400 {
			return 0
		}
		total = total*60 + n
		if total > 86400 {
			return 0
		}
	}
	return total
}
