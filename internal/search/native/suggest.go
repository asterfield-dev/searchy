package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"searchy/internal/search"
)

const (
	maxSuggestions     = 8
	maxSuggestionRunes = 256 // the longest inline query Telegram accepts
	maxSuggestionBody  = 64 << 10
	// A suggestion is only useful while the user is still typing. Bing answers
	// in 100 to 140 ms.
	suggestTimeout = 700 * time.Millisecond
)

type suggester struct {
	http  *fetcher
	pause pause
}

// NewSuggester completes queries with Bing's search suggestions. It has its own
// budget of Options.MaxConcurrent requests, so suggestions never take a slot
// from a search. Nothing about a query is kept.
func NewSuggester(o Options) search.Suggester {
	return &suggester{http: newFetcher(o.HTTP, o.MaxConcurrent), pause: pause{usual: 30 * time.Second, longest: 2 * time.Minute}}
}

// Suggest returns completions, best first. One equal to the query is kept: it
// says that the query is already a likely final one.
func (s *suggester) Suggest(ctx context.Context, query, language string) ([]string, error) {
	if strings.TrimSpace(query) == "" || utf8.RuneCountInString(query) > maxSuggestionRunes {
		return nil, nil
	}
	if s.pause.active() {
		return nil, search.ErrSourcePaused
	}
	l := resolveLocale(language)
	params := url.Values{"query": {query}}
	if l.market != "" {
		params.Set("mkt", l.market)
		params.Set("setlang", l.language)
	}
	ctx, cancel := context.WithTimeout(ctx, suggestTimeout)
	defer cancel()
	body, err := s.http.read(ctx, "https://www.bing.com/osjson.aspx?"+params.Encode(), l.acceptLanguage(), "", maxSuggestionBody, nil)
	var status statusError
	if errors.As(err, &status) && status.code == http.StatusNoContent {
		return nil, nil
	}
	if err != nil {
		return nil, s.pause.after(err)
	}
	return parseSuggestions(body)
}

// parseSuggestions reads the OpenSearch form: [query, [completion, ...], ...].
func parseSuggestions(body []byte) ([]string, error) {
	body = bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\ufeff")))
	if len(body) == 0 {
		return nil, nil
	}
	var parts []json.RawMessage
	if json.Unmarshal(body, &parts) != nil {
		return nil, errResponse
	}
	if len(parts) < 2 {
		return nil, nil
	}
	var values []any
	if json.Unmarshal(parts[1], &values) != nil {
		return nil, errResponse
	}
	out := make([]string, 0, min(maxSuggestions, len(values)))
	seen := make(map[string]bool)
	for _, value := range values {
		raw, _ := value.(string)
		text := cleanSuggestion(raw)
		if key := strings.ToLower(text); text != "" && !seen[key] {
			seen[key] = true
			out = append(out, text)
		}
		if len(out) == maxSuggestions {
			break
		}
	}
	return out, nil
}

// cleanSuggestion drops Bing's highlight marks and extra spaces. Text that was
// not valid UTF-8 has lost letters by now and would search for something else.
func cleanSuggestion(raw string) string {
	if strings.ContainsRune(raw, utf8.RuneError) {
		return ""
	}
	raw = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Co, r), r == '\ufeff':
			return -1
		}
		return r
	}, raw)
	raw = strings.Join(strings.Fields(raw), " ")
	if utf8.RuneCountInString(raw) > maxSuggestionRunes {
		return ""
	}
	return raw
}
