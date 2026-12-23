package stream

import (
	"context"
	"time"
)

// Sources return a preview that always loads and, separately, an original that
// may not. Waiting to find out would double the time to a first page, so
// originals are checked in the background for results nobody has seen yet:
// pages prepared ahead and pages after the first usually get them.
const (
	maxPhotoChecks    = 24 // across all sessions; one check costs about 45 KB
	photoCheckTimeout = 2 * time.Second
	// Most guesses are never looked at, so they get the pictures a user would
	// see first and at most half of the slots.
	maxAheadPhotos      = 8
	maxAheadPhotoChecks = maxPhotoChecks / 2
)

// checkPhotosLocked checks the originals on the page that comes next.
func (e *Engine) checkPhotosLocked(s *session) {
	// A grid downloads the picked original itself and can fall back.
	if e.options.Photos == nil || s.waitAll || s.evicted || e.closed {
		return
	}
	count, slots := s.limit, maxPhotoChecks
	if s.ahead {
		count, slots = min(count, maxAheadPhotos), maxAheadPhotoChecks
	}
	for _, r := range s.pool[:min(count, len(s.pool))] {
		if e.photoChecks >= slots {
			return
		}
		if _, done := s.checked[r.ID]; done || r.OriginalURL == "" || r.ID == "" {
			continue
		}
		s.checked[r.ID] = struct{}{}
		e.photoChecks++
		go e.checkPhoto(s, r.ID, r.OriginalURL)
	}
}

func (e *Engine) checkPhoto(s *session, id, original string) {
	ctx, cancel := context.WithTimeout(e.ctx, photoCheckTimeout)
	width, height, ok := e.options.Photos.CheckPhoto(ctx, original)
	cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.photoChecks--
	// The result may have been shown meanwhile. A page never changes after it
	// was returned, so then the preview stays.
	for i := range s.pool {
		if r := &s.pool[i]; r.ID == id {
			if ok {
				r.MediaURL, r.Width, r.Height = original, width, height
			}
			r.OriginalURL, r.OriginalWidth, r.OriginalHeight = "", 0, 0
			break
		}
	}
	e.checkPhotosLocked(s)
}
