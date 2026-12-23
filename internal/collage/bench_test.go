package collage

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"testing"
)

// photoJPEG encodes a deterministic photo-like picture: smooth light, texture
// at every scale and a few hard edges. Flat colours would decode and encode
// several times faster than a real cover and make the benchmark lie.
func photoJPEG(tb testing.TB, w, h int, seed uint64) []byte {
	tb.Helper()
	img := photo(w, h, seed)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

func photo(w, h int, seed uint64) *image.RGBA {
	rng := rand.New(rand.NewPCG(seed, 1))
	const grid = 64
	var lattice [grid * grid]float64
	for i := range lattice {
		lattice[i] = rng.Float64()
	}
	noise := func(x, y float64) float64 {
		x0, y0 := math.Floor(x), math.Floor(y)
		fx, fy := x-x0, y-y0
		at := func(dx, dy int) float64 {
			return lattice[((int(y0)+dy)&(grid-1))*grid+((int(x0)+dx)&(grid-1))]
		}
		top := at(0, 0)*(1-fx) + at(1, 0)*fx
		bottom := at(0, 1)*(1-fx) + at(1, 1)*fx
		return top*(1-fy) + bottom*fy
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			u, v := float64(x)/float64(w), float64(y)/float64(w)
			light, amp := 0.0, 0.5
			for freq := 4.0; freq <= float64(w)/2; freq *= 2 {
				light += amp * noise(u*freq, v*freq)
				amp *= 0.55
			}
			if math.Mod(u*7+v*3+float64(seed), 2) < 0.3 {
				light *= 0.45
			}
			c := func(gain float64) uint8 { return uint8(min(255, max(0, light*gain*255))) }
			img.SetRGBA(x, y, color.RGBA{c(1.1), c(0.6 + 0.6*u), c(1.2 - 0.7*v), 0xff})
		}
	}
	return img
}

func benchCells(tb testing.TB, w, h int) []Cell {
	cells := make([]Cell, 10)
	for i := range cells {
		cells[i] = Cell{Data: photoJPEG(tb, w, h, uint64(i)), Number: i + 1, IsVideo: i%2 == 0}
	}
	return cells
}

// One full DM/group page: ten covers as the sources deliver them.
func BenchmarkRender(b *testing.B) {
	for _, size := range []image.Point{{320, 180}, {480, 360}, {1280, 720}} {
		b.Run(fmt.Sprintf("%dx%d", size.X, size.Y), func(b *testing.B) {
			cells := benchCells(b, size.X, size.Y)
			b.ReportAllocs()
			var out []byte
			for b.Loop() {
				var err error
				if out, err = Render(cells); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(out)), "jpeg-bytes")
		})
	}
}
