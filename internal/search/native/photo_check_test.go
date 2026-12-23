package native

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
)

// segment is one JPEG marker segment with its length field.
func segment(marker byte, payload []byte) []byte {
	out := []byte{0xff, marker}
	out = binary.BigEndian.AppendUint16(out, uint16(len(payload)+2))
	return append(out, payload...)
}

// jpegHead is a JPEG up to its first scan. sof selects the coding process:
// 0xc0 baseline, 0xc2 progressive, 0xc3 lossless, 0xc9 arithmetic.
func jpegHead(sof, precision byte, width, height, components int, before ...[]byte) []byte {
	out := []byte{0xff, 0xd8}
	for _, b := range before {
		out = append(out, b...)
	}
	frame := []byte{precision, byte(height >> 8), byte(height), byte(width >> 8), byte(width), byte(components)}
	scan := []byte{byte(components)}
	for i := range components {
		frame = append(frame, byte(i+1), 0x11, 0)
		scan = append(scan, byte(i+1), 0)
	}
	out = append(out, segment(sof, frame)...)
	return append(out, segment(0xda, append(scan, 0, 63, 0))...)
}

func encoded(t *testing.T, width, height int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// photoServer serves example.com over TLS and returns a client that reaches it.
func photoServer(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	client := server.Client()
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, server.Listener.Addr().String())
	}
	return client
}

const photo = "https://example.com/photo.jpg"

func TestPhotoCheckerAcceptsWhatTelegramTakes(t *testing.T) {
	adobe := segment(0xee, append([]byte("Adobe"), 0, 100, 0, 0, 0, 0, 0))
	thumbnail := segment(0xe1, append([]byte("Exif\x00\x00"), encoded(t, 160, 120)...))
	filler := segment(0xe2, make([]byte, 65000))
	var pngBody bytes.Buffer
	_ = png.Encode(&pngBody, image.NewGray(image.Rect(0, 0, 8, 8)))
	baseline := jpegHead(0xc0, 8, 1600, 1200, 3)
	padded := func(size int) []byte { return append(bytes.Clone(baseline), make([]byte, size-len(baseline))...) }
	for _, c := range []struct {
		name          string
		body          []byte
		kind          string
		status        int
		chunked       bool
		width, height int // 0 means refused
	}{
		{name: "real file", body: encoded(t, 640, 480), width: 640, height: 480},
		{name: "baseline", body: baseline, width: 1600, height: 1200},
		{name: "progressive", body: jpegHead(0xc2, 8, 1600, 1200, 3), width: 1600, height: 1200},
		{name: "grey", body: jpegHead(0xc0, 8, 1600, 1200, 1), width: 1600, height: 1200},
		{name: "CMYK", body: jpegHead(0xc0, 8, 1600, 1200, 4, adobe), width: 1600, height: 1200},
		{name: "progressive CMYK", body: jpegHead(0xc2, 8, 1600, 1200, 4, adobe), width: 1600, height: 1200},
		{name: "thumbnail inside the metadata", body: jpegHead(0xc0, 8, 3000, 2000, 3, thumbnail), width: 3000, height: 2000},
		{name: "long metadata", body: jpegHead(0xc0, 8, 3000, 2000, 3, filler, filler, filler), width: 3000, height: 2000},
		{name: "type with a parameter", body: baseline, kind: "image/jpeg; charset=binary", width: 1600, height: 1200},
		{name: "largest allowed file", body: padded(maxPhotoBytes), width: 1600, height: 1200},
		{name: "small file of unknown length", body: padded(200 << 10), chunked: true, width: 1600, height: 1200},

		{name: "file over the limit", body: padded(maxPhotoBytes + 1)},
		{name: "long file of unknown length", body: padded(300 << 10), chunked: true},
		{name: "size beyond the cap", body: jpegHead(0xc0, 8, 3000, 2000, 3, filler, filler, filler, filler, filler)},
		{name: "lossless", body: jpegHead(0xc3, 8, 1600, 1200, 3)},
		{name: "arithmetic coding", body: jpegHead(0xc9, 8, 1600, 1200, 3)},
		{name: "12 bits", body: jpegHead(0xc1, 12, 1600, 1200, 3)},
		{name: "sides over 10000 together", body: jpegHead(0xc0, 8, 6000, 4001, 3)},
		{name: "longer than 20 to 1", body: jpegHead(0xc0, 8, 2001, 100, 3)},
		{name: "no height", body: jpegHead(0xc0, 8, 1600, 0, 3)},
		{name: "PNG called JPEG", body: pngBody.Bytes()},
		{name: "page called JPEG", body: []byte("<html>not found</html>")},
		{name: "JPEG called something else", body: baseline, kind: "application/octet-stream"},
		{name: "JPEG called WebP", body: baseline, kind: "image/webp"},
		{name: "empty", body: nil},
		{name: "cut off", body: baseline[:20]},
		{name: "not found", body: baseline, status: 404},
		{name: "forbidden", body: baseline, status: 403},
		{name: "partial content", body: baseline, status: 206},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := photoServer(t, func(w http.ResponseWriter, _ *http.Request) {
				kind := c.kind
				if kind == "" {
					kind = "image/jpeg"
				}
				w.Header().Set("Content-Type", kind)
				if !c.chunked {
					w.Header().Set("Content-Length", strconv.Itoa(len(c.body)))
				}
				w.WriteHeader(max(c.status, http.StatusOK))
				if c.chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = w.Write(c.body)
			})
			width, height, ok := NewPhotoChecker(client).CheckPhoto(context.Background(), photo)
			if ok != (c.width > 0) || width != c.width || height != c.height {
				t.Fatalf("got %dx%d ok=%v, want %dx%d", width, height, ok, c.width, c.height)
			}
		})
	}
}

func TestPhotoCheckerStopsReadingAtTheSize(t *testing.T) {
	released := make(chan struct{})
	client := photoServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", "4000000")
		_, _ = w.Write(append(jpegHead(0xc0, 8, 1600, 1200, 3), make([]byte, 4096)...))
		w.(http.Flusher).Flush()
		<-r.Context().Done() // the rest never comes
		close(released)
	})
	start := time.Now()
	if width, _, ok := NewPhotoChecker(client).CheckPhoto(context.Background(), photo); !ok || width != 1600 {
		t.Fatal("checker waited for the whole picture")
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("download left running")
	}
	if took := time.Since(start); took > photoTimeout {
		t.Fatalf("took %v", took)
	}
}

func TestPhotoCheckerRedirects(t *testing.T) {
	good := jpegHead(0xc0, 8, 1600, 1200, 3)
	hop := func(n int) string { return "https://example.com/hop?n=" + strconv.Itoa(n) }
	for _, c := range []struct {
		name, first string
		ok          bool
		requests    int32
	}{
		{"three hops", hop(2), true, 4},
		{"four hops", hop(3), false, 4},
		{"plain http", "http://example.com/end.jpg", false, 1},
		{"private address", "https://10.0.0.1/end.jpg", false, 1},
		{"local name", "https://router.local/end.jpg", false, 1},
		{"other port", "https://example.com:8443/end.jpg", false, 1},
		{"credentials", "https://user@example.com/end.jpg", false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var requests atomic.Int32
			client := photoServer(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
					t.Errorf("cookie=%q referer=%q", r.Header.Get("Cookie"), r.Header.Get("Referer"))
				}
				http.SetCookie(w, &http.Cookie{Name: "id", Value: "1", Path: "/"})
				switch r.URL.Path {
				case "/photo.jpg":
					http.Redirect(w, r, c.first, http.StatusFound)
				case "/hop":
					next := "https://example.com/end.jpg"
					if n, _ := strconv.Atoi(r.URL.Query().Get("n")); n > 1 {
						next = hop(n - 1)
					}
					http.Redirect(w, r, next, http.StatusMovedPermanently)
				default:
					w.Header().Set("Content-Type", "image/jpeg")
					_, _ = w.Write(good)
				}
			})
			// A jar on the caller's client must not reach the checker.
			client.Jar, _ = cookiejar.New(nil)
			site, _ := url.Parse("https://example.com/")
			client.Jar.SetCookies(site, []*http.Cookie{{Name: "session", Value: "secret"}})
			if _, _, ok := NewPhotoChecker(client).CheckPhoto(context.Background(), photo); ok != c.ok || requests.Load() != c.requests {
				t.Fatalf("ok=%v after %d requests", ok, requests.Load())
			}
			if client.Jar == nil || client.CheckRedirect != nil {
				t.Fatal("caller's client was changed")
			}
		})
	}
}

func TestPhotoCheckerRequest(t *testing.T) {
	var requests atomic.Int32
	client := photoServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		agent := strings.ToLower(r.UserAgent())
		if r.Method != http.MethodGet || r.Header.Get("Range") != "" || agent == "" || strings.Contains(agent, "searchy") || strings.Contains(agent, "http") || strings.Contains(agent, "@") {
			t.Errorf("%s agent=%q", r.Method, agent)
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpegHead(0xc0, 8, 1600, 1200, 3))
	})
	checker := NewPhotoChecker(client)
	for _, raw := range []string{"", "http://example.com/a.jpg", "https://example.com/a.png", "https://example.com/a", "https://127.0.0.1/a.jpg", "https://example.com:8443/a.jpg", "https://localhost/a.jpg", "https://example.com/a.jpg?format=webp"} {
		if _, _, ok := checker.CheckPhoto(context.Background(), raw); ok {
			t.Errorf("accepted %q", raw)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("asked for a URL that could never be sent")
	}
	if _, _, ok := checker.CheckPhoto(context.Background(), photo); !ok {
		t.Fatal("valid photo refused")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, ok := checker.CheckPhoto(ctx, photo); ok {
		t.Fatal("cancelled check succeeded")
	}
	if _, _, ok := NewPhotoChecker(nil).CheckPhoto(context.Background(), photo); ok {
		t.Fatal("checker without a client connected")
	}
}

func TestPhotoCheckerKeepsTheCallersGuards(t *testing.T) {
	refused := errors.New("private address")
	blocked := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, refused }}}
	if _, _, ok := NewPhotoChecker(blocked).CheckPhoto(context.Background(), photo); ok {
		t.Fatal("guarded dial ignored")
	}
	client := photoServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/photo.jpg" {
			http.Redirect(w, r, "https://example.com/end.jpg", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpegHead(0xc0, 8, 1600, 1200, 3))
	})
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return refused }
	if _, _, ok := NewPhotoChecker(client).CheckPhoto(context.Background(), photo); ok {
		t.Fatal("caller's redirect policy ignored")
	}
}

var _ search.PhotoChecker = (*photoChecker)(nil)
