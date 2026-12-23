package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"searchy/internal/search"
)

func TestGroupOf(t *testing.T) {
	cases := map[string]string{
		"exact-red-panda-grapes": "exact",
		"rare-cursed-cake":       "rare",
		"lang-ru-mosaic":         "multilingual",
		"":                       "exact",
	}
	for in, want := range cases {
		if got := groupOf(in); got != want {
			t.Errorf("groupOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLegacyRoundRobin(t *testing.T) {
	results := []search.MediaResult{
		{ID: "a1", Engine: "bing"}, {ID: "d1", Engine: "ddg"}, {ID: "a2", Engine: "bing"},
		{ID: "a1", Engine: "bing"}, // duplicate id: dropped
		{ID: "d2", Engine: "ddg"}, {ID: "y1", Engine: "youtube"},
	}
	got := legacyRoundRobin(results, 50)
	// First appearance order of engines: bing, ddg, youtube; round-robin
	// interleaves them and never repeats an id.
	wantIDs := []string{"a1", "d1", "y1", "a2", "d2"}
	if len(got) != len(wantIDs) {
		t.Fatalf("round robin produced %d results, want %d: %v", len(got), len(wantIDs), got)
	}
	for i, id := range wantIDs {
		if got[i].ID != id {
			t.Fatalf("position %d = %q, want %q (full: %v)", i, got[i].ID, id, got)
		}
	}
	// The limit caps the interleave mid-round.
	got = legacyRoundRobin(results, 2)
	if len(got) != 2 || got[0].ID != "a1" || got[1].ID != "d1" {
		t.Fatalf("limit=2 = %v", got)
	}
	if got := legacyRoundRobin(nil, 50); len(got) != 0 {
		t.Fatalf("empty input produced %v", got)
	}
}

func TestRelevant(t *testing.T) {
	// At least half the expected terms must appear (case-insensitive) in the title.
	if !relevant("Red Panda eating GRAPES", []string{"red panda", "grapes"}) {
		t.Error("both terms present → relevant")
	}
	if !relevant("Red Panda", []string{"red panda", "grapes"}) {
		t.Error("one of two terms (half) → relevant")
	}
	if relevant("Red Panda", []string{"red panda", "grapes", "zoo"}) {
		t.Error("one of three terms (< half) → not relevant")
	}
	if relevant("anything", nil) {
		t.Error("empty expected list must never be relevant")
	}
}

func TestHost(t *testing.T) {
	cases := []struct {
		r    search.MediaResult
		want string
	}{
		{search.MediaResult{PageURL: "https://www.Example.COM/watch?v=1"}, "example.com"},
		{search.MediaResult{MediaURL: "https://cdn.other.net/img.jpg"}, "cdn.other.net"},
		{search.MediaResult{ThumbURL: "https://i.third.org/t.jpg"}, "i.third.org"},
		{search.MediaResult{}, ""},
		{search.MediaResult{PageURL: "://bad"}, ""},
	}
	for _, c := range cases {
		if got := host(c.r); got != c.want {
			t.Errorf("host(%+v) = %q, want %q", c.r, got, c.want)
		}
	}
}

func TestUsableHTTPS(t *testing.T) {
	img := search.MediaResult{Category: search.CatImage, MediaURL: "https://cdn.example/i.jpg"}
	if !usableHTTPS(img) {
		t.Error("https image media url should be usable")
	}
	img.MediaURL = "http://cdn.example/i.jpg"
	if usableHTTPS(img) {
		t.Error("http image must not be usable")
	}
	vid := search.MediaResult{Category: search.CatVideo, ThumbURL: "https://t.example/c.jpg", PageURL: "https://v.example/w"}
	if !usableHTTPS(vid) {
		t.Error("https video thumb+page should be usable")
	}
	vid.PageURL = ""
	if usableHTTPS(vid) {
		t.Error("video without a page url must not be usable")
	}
}

func TestMeasureCounts(t *testing.T) {
	results := make([]search.MediaResult, 25)
	for i := range results {
		results[i] = search.MediaResult{
			ID: fmt.Sprint(i), Title: fmt.Sprintf("title %d", i),
			PageURL:  fmt.Sprintf("https://host%d.example/page", i%3),
			MediaURL: "https://media.example/m.jpg",
			ThumbURL: "https://media.example/t.jpg",
			Category: search.CatImage,
		}
	}
	results[0].Title = "red panda grapes" // relevant to both terms
	results[1].Pool = search.PoolDiscovery
	results[21].Pool = search.PoolDiscovery               // beyond the at-20 window
	results[2].MediaURL = "http://insecure.example/m.jpg" // not usable https

	r := measure(results, []string{"red panda", "grapes"}, 123*time.Millisecond, false)
	if r.Count != 25 || r.ElapsedMillis != 123 {
		t.Fatalf("count/elapsed = %d/%d", r.Count, r.ElapsedMillis)
	}
	if r.RelevantAt10 != 1 {
		t.Errorf("RelevantAt10 = %d, want 1", r.RelevantAt10)
	}
	if r.UniqueHostsAt10 != 3 {
		t.Errorf("UniqueHostsAt10 = %d, want 3", r.UniqueHostsAt10)
	}
	if r.DiscoveryAt20 != 1 {
		t.Errorf("DiscoveryAt20 = %d, want 1 (index 21 is outside the window)", r.DiscoveryAt20)
	}
	if r.UsableHTTPSAt20 != 19 {
		t.Errorf("UsableHTTPSAt20 = %d, want 19", r.UsableHTTPSAt20)
	}
	if len(r.Top) != 10 {
		t.Errorf("Top has %d entries, want 10", len(r.Top))
	}
	if r.Top[0].Rank != 1 || r.Top[0].Engine != "" || r.Top[0].Host != "host0.example" {
		t.Errorf("Top[0] = %+v", r.Top[0])
	}

	r = measure(results, []string{"x"}, time.Millisecond, true)
	if r.Top != nil {
		t.Errorf("summaryOnly must omit Top, got %d entries", len(r.Top))
	}
}

func TestSummarizeEdgeCases(t *testing.T) {
	if got := summarize(nil, false); got.Cases != 0 || got.P95Millis != 0 || got.UsableHTTPSRatio != 0 {
		t.Fatalf("empty summary = %+v", got)
	}
	rows := []caseReport{
		{ID: "a", Group: "exact", Candidate: &runResult{Count: 0, ElapsedMillis: 5}},
		{ID: "b", Group: "exact", Legacy: &runResult{Count: 10, ElapsedMillis: 15, UsableHTTPSAt20: 10}},
		{ID: "c", Group: "rare"}, // no result at all → failed
	}
	// Only row "a" has a Candidate; its Count is 0, so it counts as empty.
	got := summarize(rows, false)
	if got.Cases != 1 || got.Failed != 2 || got.Empty != 1 {
		t.Fatalf("candidate summary = %+v", got)
	}
	// Legacy reads row "b": 10 results, all usable https → ratio 1.
	legacy := summarize(rows, true)
	if legacy.Cases != 1 || legacy.Failed != 2 || legacy.Empty != 0 || legacy.UsableHTTPSRatio != 1 {
		t.Fatalf("legacy summary = %+v", legacy)
	}
}

func TestSummarizeGroups(t *testing.T) {
	rows := []caseReport{
		{ID: "a", Group: "exact", Candidate: &runResult{Count: 5, ElapsedMillis: 10}},
		{ID: "b", Group: "rare", Candidate: &runResult{Count: 7, ElapsedMillis: 20}},
		{ID: "c", Group: "exact", Candidate: &runResult{Count: 9, ElapsedMillis: 30}},
	}
	groups := summarizeGroups(rows, false)
	if len(groups) != 2 {
		t.Fatalf("groups = %v", groups)
	}
	if groups["exact"].Cases != 2 || groups["exact"].MaxMillis != 30 {
		t.Fatalf("exact group = %+v", groups["exact"])
	}
	if groups["rare"].Cases != 1 || groups["rare"].AverageRelevantAt10 != 0 {
		t.Fatalf("rare group = %+v", groups["rare"])
	}
}

func TestAppendError(t *testing.T) {
	if got := appendError("", "legacy", errors.New("boom")); got != "legacy: boom" {
		t.Errorf("appendError empty = %q", got)
	}
	if got := appendError("legacy: boom", "native", errors.New("crash")); got != "legacy: boom; native: crash" {
		t.Errorf("appendError join = %q", got)
	}
}

// Transport errors quote the URL they failed on, and the query is in it.
func TestAppendErrorLeavesTheQueryOut(t *testing.T) {
	err := fmt.Errorf("fetch: %w", &url.Error{Op: "Get", URL: "https://example.com/?q=red+panda", Err: errors.New("connection reset")})
	if got := appendError("", "native", err); got != "native: Get: connection reset" {
		t.Errorf("appendError = %q", got)
	}
	err = &url.Error{Op: "Get", URL: "https://example.com/?q=red+panda", Err: context.DeadlineExceeded}
	if got := appendError("", "native", err); got != "native: timeout" {
		t.Errorf("appendError = %q", got)
	}
}

func TestEnv(t *testing.T) {
	if got := env("SEARCHY_TEST_DEFINITELY_UNSET", "fallback"); got != "fallback" {
		t.Errorf("env unset = %q", got)
	}
	t.Setenv("SEARCHY_TEST_SET_VAR", "value")
	if got := env("SEARCHY_TEST_SET_VAR", "fallback"); got != "value" {
		t.Errorf("env set = %q", got)
	}
	t.Setenv("SEARCHY_TEST_EMPTY_VAR", "")
	if got := env("SEARCHY_TEST_EMPTY_VAR", "fallback"); got != "fallback" {
		t.Errorf("env empty = %q, want fallback", got)
	}
}

func TestCorpusIsWellFormed(t *testing.T) {
	cases := corpus()
	if len(cases) < 30 {
		t.Fatalf("corpus has %d cases, expected the full fixed set", len(cases))
	}
	ids := map[string]bool{}
	for _, c := range cases {
		if ids[c.ID] {
			t.Errorf("duplicate case id %q", c.ID)
		}
		ids[c.ID] = true
		if strings.TrimSpace(c.Query) == "" {
			t.Errorf("case %q has an empty query", c.ID)
		}
		if len(c.Categories) == 0 {
			t.Errorf("case %q has no category", c.ID)
		}
		for _, cat := range c.Categories {
			if cat != search.CatImage && cat != search.CatVideo {
				t.Errorf("case %q has invalid category %q", c.ID, cat)
			}
		}
		if len(c.Expected) == 0 {
			t.Errorf("case %q has no expected keywords", c.ID)
		}
		if g := groupOf(c.ID); g != "exact" && g != "rare" && g != "multilingual" {
			t.Errorf("case %q maps to unknown group %q", c.ID, g)
		}
	}
}

type stubBackend struct {
	page search.Page
	err  error
	got  search.PageRequest
}

func (s *stubBackend) SearchPage(_ context.Context, req search.PageRequest) (search.Page, error) {
	s.got = req
	return s.page, s.err
}

func TestRunNativeMapsPageAndRequest(t *testing.T) {
	backend := &stubBackend{page: search.Page{
		Results:    []search.MediaResult{{ID: "x", Title: "t", Category: search.CatImage}},
		NextOffset: "next", Degraded: true,
	}}
	benchmark := benchmarkCase{ID: "exact-x", Query: "cats", Language: "ru", Categories: []search.Category{search.CatImage}, Expected: []string{"cats"}}
	r, err := runNative(backend, benchmark, 5*time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Count != 1 || !r.Degraded || !r.HasMore {
		t.Fatalf("runResult = %+v", r)
	}
	if backend.got.Query != "cats" || backend.got.Limit != 24 || backend.got.UserID != 1 || backend.got.Scope != "benchmark" {
		t.Fatalf("request = %+v", backend.got)
	}
	if backend.got.Language != "ru" || len(backend.got.Categories) != 1 {
		t.Fatalf("language/categories = %q %v", backend.got.Language, backend.got.Categories)
	}
}

func TestRunNativePropagatesError(t *testing.T) {
	backend := &stubBackend{err: search.ErrBusy}
	if _, err := runNative(backend, benchmarkCase{ID: "x", Query: "q"}, time.Second, false); !errors.Is(err, search.ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}
