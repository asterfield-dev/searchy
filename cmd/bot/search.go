package main

import (
	"context"
	"log/slog"
	"net/http"

	"searchy/internal/config"
	"searchy/internal/httpx"
	"searchy/internal/search"
	"searchy/internal/search/native"
	"searchy/internal/search/searxng"
	"searchy/internal/search/stream"
)

func searchBackend(cfg *config.Config, client *http.Client, logger *slog.Logger) (search.Backend, func()) {
	var legacy search.Backend
	if cfg.SearchBackend == "searxng" || cfg.SearchFallback == "searxng" {
		provider := searxng.New(searxng.Options{
			BaseURL: cfg.SearxngURL, HTTP: client, Logger: logger,
			EnginesImages: cfg.EnginesImages, EnginesVideos: cfg.EnginesVideos,
			EnginesImagesDiscovery: cfg.EnginesImagesDiscovery, EnginesVideosDiscovery: cfg.EnginesVideosDiscovery,
			SafeSearch: cfg.SafeSearch, ImageProxy: cfg.ImageProxy, Language: cfg.Language,
		})
		legacy = search.LegacyBackend{Shared: cfg.SearchBackend == "searxng", Aggregator: search.NewAggregator(provider, search.AggregatorOptions{
			CacheSize: cfg.CacheSize, CacheTTL: cfg.CacheTTL, MaxResults: cfg.MaxResults,
			Timeout: cfg.RequestTimeout, DiscoveryPercent: cfg.DiscoveryPercent,
			DiscoveryWeakPercent: cfg.DiscoveryWeakPercent, Logger: logger,
		})}
	}
	if cfg.SearchBackend == "searxng" {
		return legacy, func() {}
	}
	// Suggestions and guessed searches must not queue behind real requests, so
	// the sources get a few slots more than real searches may use.
	const guessSlots = 4
	var suggester search.Suggester
	if cfg.SearchAhead {
		suggester = native.NewSuggester(native.Options{HTTP: client, MaxConcurrent: guessSlots})
	}
	engine := stream.New(stream.Options{
		Sources: native.NewSources(native.Options{HTTP: client, SafeSearch: cfg.SafeSearch, MaxConcurrent: cfg.SearchMaxConcurrent + guessSlots}),
		Rank:    native.Rank, Fallback: native.NewFallback(legacy), Suggester: suggester,
		// Anybody can put any address into a search result, so originals are only
		// opened through the client that refuses private networks.
		Photos:        native.NewPhotoChecker(httpx.NewPublic()),
		FirstPageWait: cfg.NativeFirstPageWait, NativeTimeout: cfg.NativeTimeout,
		Timeout: cfg.RequestTimeout, CacheTTL: cfg.CacheTTL, CacheSize: cfg.CacheSize,
		// Pool for scrolling: ten pages of up to 50. The engine cuts it to ten
		// pages of the actual page size (MAX_RESULTS, at most 24).
		MaxResults: 500, MaxConcurrent: cfg.SearchMaxConcurrent, Logger: logger,
	})
	var backend search.Backend = engine
	if cfg.Language != "" {
		backend = languageBackend{Backend: backend, language: cfg.Language}
	}
	return backend, engine.Close
}

type languageBackend struct {
	search.Backend
	language string
}

// SearchAhead has to be passed on by hand: embedding the Backend interface
// hides what else the engine can do.
func (b languageBackend) SearchAhead(request search.PageRequest) {
	if ahead, ok := b.Backend.(search.AheadBackend); ok {
		request.Language = b.language
		ahead.SearchAhead(request)
	}
}

func (b languageBackend) SearchPage(ctx context.Context, request search.PageRequest) (search.Page, error) {
	request.Language = b.language
	return b.Backend.SearchPage(ctx, request)
}
