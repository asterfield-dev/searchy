package search

import (
	"strings"
	"testing"
)

func TestMergeMediaPrefersBetterQualityAndKeepsBestScore(t *testing.T) {
	dst := MediaResult{
		ID: "x", Engine: "bing", Engines: []string{"bing"}, Score: 0.5, SourceOrder: 2,
		MediaURL: "https://low.example/s.jpg", ThumbURL: "https://low.example/t.jpg", TileURL: "https://low.example/tile.jpg",
		PageURL: "https://low.example/p", Width: 100, Height: 100,
		Positions: []int{1},
	}
	src := MediaResult{
		ID: "x", Engine: "ddg", Engines: []string{"ddg"}, Score: 0.9, SourceOrder: 1,
		MediaURL: "https://hi.example/big.jpg", ThumbURL: "https://hi.example/t.jpg",
		PageURL: "https://hi.example/p", Width: 1920, Height: 1080,
		Positions: []int{3, 1}, // 1 duplicates dst's
	}
	mergeMedia(&dst, src)
	if dst.Score != 0.9 || dst.Engine != "ddg" {
		t.Errorf("best score/engine not taken: %+v", dst)
	}
	if dst.SourceOrder != 1 {
		t.Errorf("SourceOrder = %d, want 1", dst.SourceOrder)
	}
	if dst.MediaURL != "https://hi.example/big.jpg" || dst.Width != 1920 {
		t.Errorf("higher-quality media not preferred: %+v", dst)
	}
	// A tile belongs to the picture it was made from.
	if dst.Tile() != "https://hi.example/t.jpg" {
		t.Errorf("tile = %q, want the new picture's thumbnail", dst.Tile())
	}
	if len(dst.Engines) != 2 || dst.Engines[0] != "bing" || dst.Engines[1] != "ddg" {
		t.Errorf("Engines = %v", dst.Engines)
	}
	if len(dst.Positions) != 2 {
		t.Errorf("Positions = %v, want deduped [1 3]", dst.Positions)
	}

	// A worse src must not overwrite the better dst media.
	src2 := MediaResult{ID: "x", Engine: "bing", Score: 0.1, MediaURL: "https://low.example/2.jpg", Width: 50, Height: 50}
	mergeMedia(&dst, src2)
	if dst.MediaURL != "https://hi.example/big.jpg" || dst.Score != 0.9 {
		t.Errorf("worse src overwrote dst: %+v", dst)
	}
}

func TestMediaQualityTiers(t *testing.T) {
	if got := mediaQuality(MediaResult{Category: CatVideo}); got != 0.6 {
		t.Errorf("video without dimensions = %v, want 0.6", got)
	}
	if got := mediaQuality(MediaResult{Category: CatImage}); got != 0.5 {
		t.Errorf("image without dimensions = %v, want 0.5", got)
	}
	cases := map[int]float64{100: 0.25, 319: 0.25, 320: 0.75, 719: 0.75, 720: 1, 4000: 1}
	for side, want := range cases {
		got := mediaQuality(MediaResult{Category: CatImage, Width: side * 2, Height: side})
		if got != want {
			t.Errorf("short side %d → %v, want %v", side, got, want)
		}
	}
	// Negative dimensions fall back to the no-dimension tier.
	if got := mediaQuality(MediaResult{Category: CatImage, Width: -5, Height: -5}); got != 0.5 {
		t.Errorf("negative dims = %v, want 0.5", got)
	}
}

func TestClampPercent(t *testing.T) {
	cases := map[int]int{-5: 0, 0: 0, 30: 30, 100: 100, 101: 100, 1000: 100}
	for in, want := range cases {
		if got := clampPercent(in); got != want {
			t.Errorf("clampPercent(%d) = %d, want %d", in, got, want)
		}
	}
}

// The cache key must identify a search without containing the query text
// (privacy invariant), and must be stable per (query, cats, page, language).
func TestCacheKeyIsHMACAndQueryFree(t *testing.T) {
	k1 := cacheKey("Secret Query", []Category{CatImage}, 0, "EN")
	k2 := cacheKey("secret query ", []Category{CatImage}, 0, "en")
	if k1 != k2 {
		t.Fatal("cache key must be case/space-insensitive on query and language")
	}
	if strings.Contains(k1, "secret") || strings.Contains(k1, "query") {
		t.Fatalf("cache key leaks the query text: %q", k1)
	}
	if len(k1) != 64 { // hex sha256
		t.Fatalf("cache key len = %d, want 64 hex chars", len(k1))
	}
	if cacheKey("a", []Category{CatImage}, 0, "en") == cacheKey("b", []Category{CatImage}, 0, "en") {
		t.Fatal("different queries share a cache key")
	}
	if cacheKey("a", []Category{CatImage}, 0, "en") == cacheKey("a", []Category{CatVideo}, 0, "en") {
		t.Fatal("different categories share a cache key")
	}
	if cacheKey("a", []Category{CatImage}, 0, "en") == cacheKey("a", []Category{CatImage}, 1, "en") {
		t.Fatal("different pages share a cache key")
	}
	if cacheKey("a", []Category{CatImage}, 0, "en") == cacheKey("a", []Category{CatImage}, 0, "ru") {
		t.Fatal("different languages share a cache key")
	}
}

func TestUniqueStringsAndInts(t *testing.T) {
	// Empty/whitespace strings are dropped (engine lists must not carry "").
	got := uniqueStrings([]string{"a", "b", "a", "", " b ", "c", "  "})
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Errorf("uniqueStrings = %v, want [a b c] (trimmed, deduped, non-empty)", got)
	}
	// Non-positive positions are dropped (RRF only counts rank > 0).
	if got := uniqueInts([]int{3, 1, 3, 0, -1, 1}); len(got) != 2 {
		t.Errorf("uniqueInts = %v, want [3 1]", got)
	}
	if got := uniqueStrings(nil); len(got) != 0 {
		t.Errorf("uniqueStrings(nil) = %v", got)
	}
}
