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
	maxPhotoChecks    = 24 // for searches somebody made; one check costs about 45 KB
	photoCheckTimeout = 2 * time.Second
	// Most guesses are never looked at, so only the pictures a user would see
	// first are checked. The slots are their own: the search shown right now
	// fills the ones above at the very moment a guess needs some.
	maxAheadPhotos      = 8
	maxAheadPhotoChecks = 12
)

// checkPhotosLocked checks the originals on the page that comes next.
func (e *Engine) checkPhotosLocked(s *session) {
	// A grid downloads the picked original itself and can fall back.
	if e.options.Photos == nil || s.waitAll || s.evicted || e.closed {
		return
	}
	count, slots, used := s.limit, maxPhotoChecks, &e.photoChecks
	if s.ahead {
		count, slots, used = min(count, maxAheadPhotos), maxAheadPhotoChecks, &e.ahead.photoChecks
	}
	for _, r := range s.pool[:min(count, len(s.pool))] {
		if *used >= slots {
			if !s.queued {
				s.queued = true
				e.photoQueue = append(e.photoQueue, s)
			}
			return
		}
		if _, done := s.checked[r.ID]; done || r.OriginalURL == "" || r.ID == "" {
			continue
		}
		s.checked[r.ID] = struct{}{}
		*used++
		go e.checkPhoto(s, r.ID, r.OriginalURL, used)
	}
}

func (e *Engine) checkPhoto(s *session, id, original string, used *int) {
	ctx, cancel := context.WithTimeout(e.ctx, photoCheckTimeout)
	width, height, ok := e.options.Photos.CheckPhoto(ctx, original)
	cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	*used--
	if !ok {
		s.refused[original] = struct{}{}
	}
	// The result may have been shown meanwhile. A page never changes after it
	// was returned, so then the preview stays.
	for i := range s.pool {
		if r := &s.pool[i]; r.ID == id {
			// A duplicate that arrived meanwhile may have brought a better photo and
			// withdrawn this one.
			if r.OriginalURL != original {
				break
			}
			if ok && width*height > r.Width*r.Height && sameShape(width, height, r.OriginalWidth, r.OriginalHeight) {
				r.MediaURL, r.Width, r.Height = original, width, height
			}
			r.OriginalURL, r.OriginalWidth, r.OriginalHeight = "", 0, 0
			break
		}
	}
	e.checkPhotosLocked(s)
	// Whoever found no slot gets the ones left over.
	waiting := e.photoQueue
	e.photoQueue = nil
	for _, other := range waiting {
		other.queued = false
		e.checkPhotosLocked(other)
	}
}

// sameShape tells the announced picture from a stand-in, such as a pixel or a
// "no hotlinking" sign. A camera's picture may be stored on its side.
func sameShape(width, height, claimedWidth, claimedHeight int) bool {
	near := func(a, b int) bool { return 20*max(a-b, b-a) <= max(a, b) }
	return near(width*claimedHeight, height*claimedWidth) || near(width*claimedWidth, height*claimedHeight)
}
