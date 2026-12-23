package bot

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/asterfield-dev/tg"

	"searchy/internal/collage"
	"searchy/internal/search"
)

const (
	// coverDeadline is the longest a page waits for its covers.
	coverDeadline = 6 * time.Second
	// coverGrace is what the last covers get once most of the page is in and
	// somebody is waiting: one slow host must not hold back nine good tiles.
	coverGrace = 500 * time.Millisecond
	// maxWarming bounds the pages rendered before anybody asked for them.
	maxWarming = 4
	// warmFor is how long such a page is kept. Paging on takes seconds; a page
	// still unseen after this is only memory.
	warmFor = 5 * time.Minute
)

// gridSession is the transient, in-memory state behind one search's buttons. ctx
// ends when the session does, and takes unfinished renders with it.
type gridSession struct {
	results []search.MediaResult
	lang    string
	ctx     context.Context
	cancel  context.CancelFunc

	mu    sync.Mutex
	pages map[int]*gridPage // finished, or being rendered
}

func newGridSession(ctx context.Context, results []search.MediaResult, lang string) *gridSession {
	s := &gridSession{results: results, lang: lang, pages: make(map[int]*gridPage)}
	s.ctx, s.cancel = context.WithCancel(ctx)
	return s
}

func (s *gridSession) hasPage(page int) bool {
	return page >= 0 && page < pageCount(len(s.results))
}

func pageCount(results int) int { return (results + gridPageSize - 1) / gridPageSize }

// pageResults returns the results on a page and the index of the first.
func (s *gridSession) pageResults(page int) ([]search.MediaResult, int) {
	start := page * gridPageSize
	return s.results[start:min(start+gridPageSize, len(s.results))], start
}

// gridPage is one page's picture, shared by everyone who asks for that page.
type gridPage struct {
	wanted chan struct{} // closed when somebody waits for the page
	want   sync.Once
	done   chan struct{} // closed when the render is over

	// Guarded by the session. img is nil after a failed render, and once
	// Telegram has the picture and a file id is enough to show it again.
	img    []byte
	fileID string
	// once marks an incomplete page nobody was waiting for: it is good for the
	// first look, and the next one renders the page again.
	once bool
}

// openPage returns a page of the session, starting its render if there is none.
// The render belongs to the session: whoever asked first may leave.
func (h *Handlers) openPage(s *gridSession, page int) *gridPage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.pages[page]; ok {
		return p
	}
	p := &gridPage{wanted: make(chan struct{}), done: make(chan struct{})}
	s.pages[page] = p
	go func() {
		var img []byte
		var complete bool
		defer close(p.done)
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			p.img = img
			if complete || s.pages[page] != p {
				return
			}
			select {
			case <-p.wanted:
			default:
				if p.once = img != nil; p.once {
					return
				}
			}
			// Whoever waits gets what there is. The next visit tries again.
			delete(s.pages, page)
		}()
		defer h.survive("grid render")
		img, complete = h.renderPage(s, page, p.wanted)
	}()
	return p
}

// awaitPage returns a page's picture in the form Telegram takes it, or nil when
// there is none.
func (h *Handlers) awaitPage(ctx context.Context, s *gridSession, page int) (*gridPage, tg.InputFile) {
	p := h.openPage(s, page)
	p.want.Do(func() { close(p.wanted) })
	select {
	case <-p.done:
	case <-ctx.Done():
		return p, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.once && s.pages[page] == p {
		delete(s.pages, page)
	}
	switch {
	case p.fileID != "":
		return p, tg.InputFileString{Data: p.fileID}
	case p.img != nil:
		return p, tg.InputFileUpload{Filename: "results.jpg", Data: bytes.NewReader(p.img)}
	default:
		return p, nil
	}
}

// pageShown swaps a page's picture for the file id Telegram gave it, so paging
// back uploads nothing.
func (s *gridSession) pageShown(page int, p *gridPage, sizes []tg.Photo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(sizes) > 0 && s.pages[page] == p {
		p.fileID, p.img = sizes[len(sizes)-1].FileID, nil
	}
}

func (s *gridSession) forgetPage(page int, p *gridPage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pages[page] == p {
		delete(s.pages, page)
	}
}

// warmPage renders a page nobody asked for yet, so the button that leads to it
// answers at once. It gives way when enough of them are under way.
func (h *Handlers) warmPage(s *gridSession, page int) {
	if !s.hasPage(page) {
		return
	}
	select {
	case h.warming <- struct{}{}:
	default:
		return
	}
	p := h.openPage(s, page)
	go func() {
		<-p.done
		<-h.warming
		time.AfterFunc(warmFor, func() {
			s.mu.Lock()
			unseen := p.fileID == ""
			s.mu.Unlock()
			if unseen {
				s.forgetPage(page, p)
			}
		})
	}()
}

// renderPage downloads the covers of a page and composes the collage. complete
// is false when covers were still on their way, or the render failed.
func (h *Handlers) renderPage(s *gridSession, page int, wanted <-chan struct{}) (img []byte, complete bool) {
	start := time.Now()
	results, first := s.pageResults(page)
	covers, complete := h.fetchCovers(s.ctx, results, wanted)
	if s.ctx.Err() != nil {
		return nil, false
	}
	loaded := 0
	cells := make([]collage.Cell, len(results))
	for i, r := range results {
		if covers[i] != nil {
			loaded++
		}
		cells[i] = collage.Cell{Data: covers[i], IsVideo: r.Category == search.CatVideo, Number: first + i + 1}
	}
	coversTime := time.Since(start)
	img, err := collage.Render(cells)
	if err != nil {
		h.log.Warn("collage render failed", "err", err)
		return nil, false
	}
	h.log.Info("grid page", "page", page, "covers", loaded, "of", len(results), "complete", complete,
		"covers_ms", coversTime.Milliseconds(), "ms", time.Since(start).Milliseconds())
	return img, complete
}

// fetchCovers downloads the covers of one page at once, aligned by index: nil
// where there is none, which the collage shows as a numbered tile.
//
// Until wanted is closed it waits for every cover. Then the last few get
// coverGrace, and complete reports whether any of them was given up on. A cover
// that is simply missing does not make a page incomplete.
func (h *Handlers) fetchCovers(ctx context.Context, results []search.MediaResult, wanted <-chan struct{}) (covers [][]byte, complete bool) {
	ctx, cancel := context.WithTimeout(ctx, coverDeadline)
	defer cancel() // drops the downloads that were given up on
	type cover struct {
		index int
		data  []byte
	}
	arrived := make(chan cover, len(results))
	for i, r := range results {
		go func() { arrived <- cover{i, h.fetchCover(ctx, r)} }()
	}
	covers = make([][]byte, len(results))
	var grace <-chan time.Time
	for loaded, pending := 0, len(results); pending > 0; {
		if wanted == nil && grace == nil && loaded*10 >= (loaded+pending)*7 {
			timer := time.NewTimer(coverGrace)
			defer timer.Stop()
			grace = timer.C
		}
		select {
		case c := <-arrived:
			pending--
			if c.data != nil {
				covers[c.index] = c.data
				loaded++
			}
		case <-wanted:
			wanted = nil
		case <-grace:
			return covers, false
		case <-ctx.Done():
			return covers, false
		}
	}
	return covers, ctx.Err() == nil
}

func (h *Handlers) fetchCover(ctx context.Context, r search.MediaResult) []byte {
	for _, url := range coverURLs(r) {
		if data, ok := h.media.fetch(ctx, url, maxCoverBytes); ok {
			return data
		}
	}
	return nil
}

// coverURLs lists what can fill a grid cell, the lightest first. The original of
// an image can be a hundred times the size of its tile, so it only serves when
// there is nothing else.
func coverURLs(r search.MediaResult) []string {
	urls := distinctURLs(r.Tile(), r.ThumbURL)
	if len(urls) == 0 && r.Category == search.CatImage {
		urls = distinctURLs(r.MediaURL)
	}
	return urls
}

func distinctURLs(urls ...string) []string {
	out := make([]string, 0, len(urls))
	for _, url := range urls {
		if url != "" && !slices.Contains(out, url) {
			out = append(out, url)
		}
	}
	return out
}
