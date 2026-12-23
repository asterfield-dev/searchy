package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"searchy/internal/search"
	"searchy/internal/search/searxng"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// runLegacy drives the SearXNG client over HTTP; point it at a stub and check
// the request shape and result mapping end to end.
func TestRunLegacyAgainstStubSearxng(t *testing.T) {
	var gotForm string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.Form.Encode()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[
			{"template":"images.html","title":"Red Panda grapes","url":"https://pages.example/1","img_src":"https://media.example/1.jpg","thumbnail_src":"https://media.example/t1.jpg","engine":"bing images"},
			{"template":"images.html","title":"unrelated","url":"https://pages.example/2","img_src":"https://media.example/2.jpg","engine":"duckduckgo images"}
		],"unresponsive_engines":[]}`)
	}))
	defer server.Close()

	client := searxng.New(searxng.Options{
		BaseURL: server.URL, HTTP: http.DefaultClient, Logger: discardLogger(),
		EnginesImages: "bing images,duckduckgo images", EnginesVideos: "youtube",
	})
	benchmark := benchmarkCase{ID: "exact-x", Query: "red panda grapes", Language: "en",
		Categories: []search.Category{search.CatImage}, Expected: []string{"red panda", "grapes"}}
	r, err := runLegacy(client, benchmark, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotForm, "format=json") || !strings.Contains(gotForm, "engines=") {
		t.Errorf("form = %q", gotForm)
	}
	if strings.Contains(gotForm, "categories=") {
		t.Errorf("form must never send categories: %q", gotForm)
	}
	if r.Count == 0 {
		t.Fatal("no results mapped")
	}
	if r.RelevantAt10 != 1 {
		t.Errorf("RelevantAt10 = %d, want 1 (first title matches both terms)", r.RelevantAt10)
	}
	if len(r.Top) != r.Count || r.Top[0].Rank != 1 {
		t.Errorf("Top = %+v", r.Top)
	}
}

func TestRunLegacySurfaces403AsJSONFormatError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	client := searxng.New(searxng.Options{
		BaseURL: server.URL, HTTP: http.DefaultClient, Logger: discardLogger(),
		EnginesImages: "bing images", EnginesVideos: "youtube",
	})
	_, err := runLegacy(client, benchmarkCase{ID: "x", Query: "q", Categories: []search.Category{search.CatImage}}, 5*time.Second, false)
	if err == nil || !strings.Contains(err.Error(), "json") {
		t.Fatalf("err = %v, want the enable-JSON-format message", err)
	}
}

type stubProvider struct {
	calls atomic.Int32
}

func (s *stubProvider) Search(ctx context.Context, req search.SearchRequest) (search.SearchResponse, error) {
	s.calls.Add(1) // the aggregator calls pools concurrently
	if req.Pool == search.PoolDiscovery {
		return search.SearchResponse{}, nil
	}
	return search.SearchResponse{Results: []search.MediaResult{{
		ID: "c1", Category: search.CatImage, Title: "red panda grapes pic",
		MediaURL: "https://media.example/c1.jpg", ThumbURL: "https://media.example/t1.jpg",
		PageURL: "https://pages.example/c1", Engine: "stub", Pool: search.PoolCore,
	}}}, nil
}

func TestRunCandidateThroughAggregator(t *testing.T) {
	provider := &stubProvider{}
	aggregator := search.NewAggregator(provider, search.AggregatorOptions{
		CacheSize: 16, CacheTTL: time.Minute, MaxResults: 50, Timeout: 2 * time.Second,
		DiscoveryPercent: 30, DiscoveryWeakPercent: 50, Logger: discardLogger(),
	})
	benchmark := benchmarkCase{ID: "exact-x", Query: "red panda", Language: "en",
		Categories: []search.Category{search.CatImage}, Expected: []string{"red panda"}}
	r, err := runCandidate(aggregator, benchmark, 3*time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Count == 0 {
		t.Fatal("candidate returned nothing")
	}
	if r.Top != nil {
		t.Error("summaryOnly must omit Top")
	}
	if provider.calls.Load() == 0 {
		t.Error("provider never called")
	}
}
