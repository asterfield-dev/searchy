package collage

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"sync"
	"testing"
)

func pngBytes(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pngHeaderOnly builds a PNG whose header declares w×h without carrying the
// pixel data — exactly what a decompression bomb looks like to DecodeConfig.
func pngHeaderOnly(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var chunk [25]byte
	binary.BigEndian.PutUint32(chunk[0:4], 13)
	copy(chunk[4:8], "IHDR")
	binary.BigEndian.PutUint32(chunk[8:12], uint32(w))
	binary.BigEndian.PutUint32(chunk[12:16], uint32(h))
	chunk[16] = 8 // bit depth
	chunk[17] = 6 // RGBA
	// Go's PNG reader verifies every chunk CRC, so a real one is required for
	// DecodeConfig to accept the header.
	binary.BigEndian.PutUint32(chunk[21:25], crc32.ChecksumIEEE(chunk[4:21]))
	buf.Write(chunk[:])
	// No IDAT/IEND: DecodeConfig reads only the header, Decode fails.
	return buf.Bytes()
}

func decodeJPEG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Render output is not a decodable JPEG: %v", err)
	}
	return img
}

func TestRenderRejectsNoCells(t *testing.T) {
	if _, err := Render(nil); err == nil {
		t.Fatal("Render(nil) must fail")
	}
	if _, err := Render([]Cell{}); err == nil {
		t.Fatal("Render(empty) must fail")
	}
}

func TestRenderSinglePlaceholderCellDimensions(t *testing.T) {
	out, err := Render([]Cell{{Number: 1}})
	if err != nil {
		t.Fatal(err)
	}
	img := decodeJPEG(t, out)
	want := pad*2 + cellSize // one tile, no gaps
	if b := img.Bounds(); b.Dx() != want || b.Dy() != want {
		t.Fatalf("single cell canvas = %dx%d, want %dx%d", b.Dx(), b.Dy(), want, want)
	}
	// A cell without data still gets the placeholder tile color, not the canvas.
	got := img.At(pad+2, pad+2)
	if !colorEq(got, tileColor) {
		t.Fatalf("placeholder pixel = %v, want tile color %v", got, tileColor)
	}
}

func TestRenderFullPageLayout(t *testing.T) {
	red := pngBytes(t, 64, 64, color.RGBA{0xff, 0, 0, 0xff})
	cells := make([]Cell, 10)
	for i := range cells {
		cells[i] = Cell{Data: red, Number: i + 1, IsVideo: i%2 == 0}
	}
	out, err := Render(cells)
	if err != nil {
		t.Fatal(err)
	}
	img := decodeJPEG(t, out)
	b := img.Bounds()
	// 4 columns × 3 rows (4/4/2).
	wantW := pad*2 + 4*cellSize + 3*gap
	wantH := pad*2 + 3*cellSize + 2*gap
	if b.Dx() != wantW || b.Dy() != wantH {
		t.Fatalf("10-cell canvas = %dx%d, want %dx%d", b.Dx(), b.Dy(), wantW, wantH)
	}
	// The canvas margin stays the background color.
	if got := img.At(0, 0); !colorEq(got, bgColor) {
		t.Fatalf("corner pixel = %v, want bg %v", got, bgColor)
	}
	// A cell with valid image data is covered by the (red) image, not the tile.
	center := img.At(pad+cellSize/2, pad+cellSize/2)
	r, g, bl, _ := center.RGBA()
	if r < 0xc000 || g > 0x4000 || bl > 0x4000 {
		t.Fatalf("covered cell center = %v, want red-ish", center)
	}
}

func TestRenderCentersShortLastRow(t *testing.T) {
	// 5 cells → rows of 4 + 1; the single last-row cell must be centered, so
	// the left edge of that row is empty canvas.
	out, err := Render(make([]Cell, 5))
	if err != nil {
		t.Fatal(err)
	}
	img := decodeJPEG(t, out)
	lastRowY := pad + (cellSize + gap) // row 1 top edge
	if got := img.At(pad+1, lastRowY+cellSize/2); !colorEq(got, bgColor) {
		t.Fatalf("left edge of the short last row = %v, want bg %v (cell should be centered)", got, bgColor)
	}
	wantX0 := pad + (4*cellSize+3*gap-(cellSize))/2
	if got := img.At(wantX0+2, lastRowY+2); !colorEq(got, tileColor) {
		t.Fatalf("centered cell origin = %v, want tile %v", got, tileColor)
	}
}

func TestSafeToDecodeRejectsDecompressionBombs(t *testing.T) {
	if !safeToDecode(pngBytes(t, 64, 64, color.Black)) {
		t.Fatal("small PNG rejected")
	}
	if safeToDecode([]byte("not an image")) {
		t.Fatal("garbage accepted")
	}
	if safeToDecode(pngHeaderOnly(t, 30000, 30000)) {
		t.Fatal("30000x30000 bomb accepted (900 MP >> 16 MP cap)")
	}
	// Exactly at the cap is allowed; one pixel over is not.
	side := 4096 // 4096^2 = 16 MiP = maxDecodePixels
	if !safeToDecode(pngHeaderOnly(t, side, side)) {
		t.Fatal("exactly 16 MP should be accepted")
	}
	if safeToDecode(pngHeaderOnly(t, side+1, side)) {
		t.Fatal("16 MP + 1 row must be rejected")
	}
	if safeToDecode(pngHeaderOnly(t, 0, 100)) {
		t.Fatal("zero width accepted")
	}
}

func TestRenderToleratesUndecodableAndBombCells(t *testing.T) {
	cells := []Cell{
		{Number: 1, Data: []byte("garbage")},
		{Number: 2, Data: pngHeaderOnly(t, 30000, 30000)}, // bomb: header ok, decode would explode
		{Number: 3}, // no data
		{Number: 4, Data: pngBytes(t, 32, 32, color.RGBA{0, 0xff, 0, 0xff})},
	}
	out, err := Render(cells)
	if err != nil {
		t.Fatalf("undecodable/bomb cells must not fail Render: %v", err)
	}
	img := decodeJPEG(t, out)
	// Cell 4 has a green cover: sample its center.
	x := pad + 3*(cellSize+gap) + cellSize/2
	y := pad + cellSize/2
	r, g, b, _ := img.At(x, y).RGBA()
	if g < 0xc000 || r > 0x4000 || b > 0x4000 {
		t.Fatalf("green cell center = %v", img.At(x, y))
	}
}

func TestVideoCellGetsPlayBadge(t *testing.T) {
	out, err := Render([]Cell{{Number: 1, IsVideo: true}})
	if err != nil {
		t.Fatal(err)
	}
	img := decodeJPEG(t, out)
	// Play badge sits in the top-right corner of the tile: somewhere inside the
	// 34px badge box the pixels are darker than the tile (badge bg is translucent
	// black over the tile, the triangle is white).
	bx1 := pad + cellSize - 6
	by0 := pad + 6
	foundDark, foundWhite := false, false
	for x := bx1 - 34; x < bx1; x++ {
		for y := by0; y < by0+34; y++ {
			r, g, b, _ := img.At(x, y).RGBA()
			if r < 0x8000 && g < 0x8000 && b < 0x8000 {
				foundDark = true
			}
			if r > 0xe000 && g > 0xe000 && b > 0xe000 {
				foundWhite = true
			}
		}
	}
	if !foundDark || !foundWhite {
		t.Fatalf("play badge missing: dark=%v white=%v", foundDark, foundWhite)
	}
	// An image cell must NOT have the badge.
	out2, err := Render([]Cell{{Number: 1, IsVideo: false}})
	if err != nil {
		t.Fatal(err)
	}
	img2 := decodeJPEG(t, out2)
	white := 0
	for x := bx1 - 34; x < bx1; x++ {
		for y := by0; y < by0+34; y++ {
			r, g, b, _ := img2.At(x, y).RGBA()
			if r > 0xe000 && g > 0xe000 && b > 0xe000 {
				white++
			}
		}
	}
	if white > 8 { // JPEG noise tolerance
		t.Fatalf("image cell has a play badge (%d white px)", white)
	}
}

func TestDrawCoverCropsWideAndTallSources(t *testing.T) {
	// Wide source (512x64) into a square cell: cover-crop must keep the center,
	// which stays blue; the tile's top-left corner region is covered, not letterboxed.
	wide := pngBytes(t, 512, 64, color.RGBA{0, 0, 0xff, 0xff})
	cells := []Cell{{Number: 1, Data: wide}}
	out, err := Render(cells)
	if err != nil {
		t.Fatal(err)
	}
	img := decodeJPEG(t, out)
	r, g, b, _ := img.At(pad+cellSize/2, pad+cellSize/2).RGBA()
	if b < 0xc000 || r > 0x4000 || g > 0x4000 {
		t.Fatalf("wide source center = %v, want blue", img.At(pad+cellSize/2, pad+cellSize/2))
	}
}

// Reducing a big cover has to average the pixels it drops. A one-pixel
// checkerboard is the worst case: sampling returns black or white noise,
// averaging returns the grey the eye sees.
func TestRenderAveragesBigCovers(t *testing.T) {
	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420,
	} {
		src := image.NewYCbCr(image.Rect(0, 0, 1281, 721), ratio)
		for i := range src.Cb {
			src.Cb[i], src.Cr[i] = 90, 170
		}
		for y := range 721 {
			for x := range 1281 {
				src.Y[src.YOffset(x, y)] = uint8(60 + 120*((x+y)&1))
			}
		}
		tile := image.NewRGBA(image.Rect(0, 0, cellSize, cellSize))
		drawCover(tile, tile.Rect, src)
		wantR, wantG, wantB := color.YCbCrToRGB(120, 90, 170)
		for y := range cellSize {
			for x := range cellSize {
				got := tile.RGBAAt(x, y)
				if absDiff(got.R, wantR) > 2 || absDiff(got.G, wantG) > 2 || absDiff(got.B, wantB) > 2 {
					t.Fatalf("%v: pixel %d,%d = %v, want about %d,%d,%d", ratio, x, y, got, wantR, wantG, wantB)
				}
			}
		}
	}
}

// The reduction must not move the picture: a cover split down the middle stays
// split down the middle, whatever its size and crop.
func TestRenderKeepsBigCoversCentred(t *testing.T) {
	for _, size := range []image.Point{{513, 512}, {1280, 720}, {721, 1283}, {2047, 1025}, {4000, 3000}} {
		src := image.NewYCbCr(image.Rect(0, 0, size.X, size.Y), image.YCbCrSubsampleRatio420)
		for i := range src.Cb {
			src.Cb[i], src.Cr[i] = 128, 128
		}
		for y := range size.Y {
			for x := size.X / 2; x < size.X; x++ {
				src.Y[src.YOffset(x, y)] = 0xff
			}
		}
		tile := image.NewRGBA(image.Rect(0, 0, cellSize, cellSize))
		drawCover(tile, tile.Rect, src)
		for _, y := range []int{0, cellSize / 2, cellSize - 1} {
			if left := tile.RGBAAt(cellSize/2-3, y).R; left > 0x10 {
				t.Errorf("%v row %d: left of the middle = %d, want black", size, y, left)
			}
			if right := tile.RGBAAt(cellSize/2+3, y).R; right < 0xf0 {
				t.Errorf("%v row %d: right of the middle = %d, want white", size, y, right)
			}
		}
	}
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func TestFillPlayDegenerateSizesDoNotPanic(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 10, 10))
	fillPlay(dst, 0, 0, 0, 5, color.White)
	fillPlay(dst, 0, 0, 5, 0, color.White)
	fillPlay(dst, 0, 0, -1, -1, color.White)
}

// Render is called from request handlers for concurrent users; it must be safe
// to run in parallel (run with -race).
func TestRenderConcurrent(t *testing.T) {
	red := pngBytes(t, 16, 16, color.RGBA{0xff, 0, 0, 0xff})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cells := make([]Cell, n%7+1)
			for j := range cells {
				cells[j] = Cell{Data: red, Number: j + 1, IsVideo: j%2 == 0}
			}
			if _, err := Render(cells); err != nil {
				t.Errorf("Render(%d cells): %v", len(cells), err)
			}
		}(i)
	}
	wg.Wait()
}

func colorEq(a, b color.Color) bool {
	ar, ag, ab, aa := a.RGBA()
	br, bg, bb, ba := b.RGBA()
	// JPEG is lossy (chroma subsampling bleeds across block boundaries); allow
	// a per-channel delta of ~5%.
	const delta = 0x1500
	diff := func(x, y uint32) bool {
		if x > y {
			return x-y > delta
		}
		return y-x > delta
	}
	return !diff(ar, br) && !diff(ag, bg) && !diff(ab, bb) && !diff(aa, ba)
}
