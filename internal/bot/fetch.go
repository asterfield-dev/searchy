package bot

import (
	"context"
	"io"
	"net/http"
	"strings"
)

const (
	// maxCoverBytes caps one grid cover. Covers are thumbnails; anything near
	// this size is not one.
	maxCoverBytes = 5 << 20
	// maxPhotoBytes is Telegram's own limit for an uploaded photo.
	maxPhotoBytes = 10 << 20
	// maxDrainBytes is read from a refused response so its connection can be
	// reused. A longer body is not worth the wait: the connection is dropped.
	maxDrainBytes = 64 << 10
)

// mediaFetcher downloads pictures a search found. Third parties choose those
// URLs, so its client is one from httpx.NewPublic.
type mediaFetcher struct {
	client *http.Client
}

// fetch downloads one picture, at most limit bytes of it. Sending bytes instead
// of handing Telegram the URL avoids WEBPAGE_CURL_FAILED and lets the grid be
// composed here.
func (f *mediaFetcher) fetch(ctx context.Context, url string, limit int64) ([]byte, bool) {
	if f == nil {
		return nil, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; searchy-bot/1.0)")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		_, _ = io.CopyN(io.Discard, resp.Body, maxDrainBytes)
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return nil, false
	}
	return data, true
}
