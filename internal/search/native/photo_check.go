package native

import (
	"context"
	"image/jpeg"
	"io"
	"mime"
	"net/http"
	"time"

	"searchy/internal/search"
)

const (
	// A plain client on purpose: a site that serves one is likely to serve
	// Telegram, while a browser's name could open a page that Telegram is refused.
	photoAgent     = "Mozilla/5.0 (compatible; MediaSearchBot/1.0)"
	photoRedirects = 3
	// Telegram takes photos of up to 5 MB from a URL.
	maxPhotoBytes = 5_000_000
	// The size usually sits in the first kilobytes, but a camera's metadata and
	// colour profiles come before it.
	maxPhotoHeader = 256 << 10
	// A backstop for callers without a deadline of their own.
	photoTimeout = 3 * time.Second
)

type photoChecker struct{ client http.Client }

// NewPhotoChecker returns a checker that reads the head of a JPEG and stops.
// The addresses come from the open web, so client must refuse to connect to
// private networks; only the shape of each URL is checked here. Without a
// client every photo is refused.
func NewPhotoChecker(client *http.Client) search.PhotoChecker {
	if client == nil {
		return refuseAll{}
	}
	c := *client
	c.Jar = nil
	previous := c.CheckRedirect
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > photoRedirects || !validHTTPS(r.URL.String()) {
			return errRedirect
		}
		r.Header.Del("Referer") // Telegram arrives without one
		if previous != nil {
			return previous(r, via)
		}
		return nil
	}
	return &photoChecker{client: c}
}

type refuseAll struct{}

func (refuseAll) CheckPhoto(context.Context, string) (int, int, bool) { return 0, 0, false }

// CheckPhoto accepts only what Telegram documents for a photo URL: a JPEG that
// is declared as one, at most 5 MB, with sides it allows. The returned size is
// the one stored in the picture, before any EXIF rotation.
func (c *photoChecker) CheckPhoto(ctx context.Context, raw string) (int, int, bool) {
	if photoURL(raw) == "" {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, photoTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return 0, 0, false
	}
	req.Header.Set("User-Agent", photoAgent)
	// Without this Go asks for gzip, and a compressed answer hides its size.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || kind != "image/jpeg" || resp.ContentLength > maxPhotoBytes {
		return 0, 0, false
	}
	// DecodeConfig trusts the bytes, not the header above. It steps over
	// metadata by length, so an embedded thumbnail is never mistaken for the
	// picture. Baseline, progressive, grey and CMYK files pass; ImageIO, ffmpeg
	// and libjpeg read all of them. Lossless, arithmetic and 12-bit ones do not.
	head := &io.LimitedReader{R: resp.Body, N: maxPhotoHeader}
	config, err := jpeg.DecodeConfig(head)
	if err != nil || !photoGeometry(config.Width, config.Height) {
		return 0, 0, false
	}
	if resp.ContentLength < 0 {
		// The size is not announced. It becomes known if the file ends within
		// the same cap; reading megabytes to find out is not worth a picture
		// that already has a preview.
		if _, err := io.Copy(io.Discard, head); err != nil || head.N == 0 {
			return 0, 0, false
		}
	}
	return config.Width, config.Height, true
}
