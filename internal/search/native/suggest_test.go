package native

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"searchy/internal/search"
)

func suggesterWith(fn func(*http.Request) (*http.Response, error)) search.Suggester {
	return NewSuggester(Options{HTTP: &http.Client{Transport: transportFunc(fn)}})
}

func TestSuggestionsKeepOrderAndTolerateOddAnswers(t *testing.T) {
	long := strings.Repeat("a", maxSuggestionRunes+1)
	for _, c := range []struct {
		name, body string
		want       []string
		reason     string
	}{
		{"real shape", `["осенний л",["осенний лист","осенний лес","осенний листопад"],[],[],{"google:suggestrelevance":[1300,1299,1298]}]`, []string{"осенний лист", "осенний лес", "осенний листопад"}, ""},
		{"query itself stays first", `["red panda",["red panda","red panda habitat"]]`, []string{"red panda", "red panda habitat"}, ""},
		{"at most eight", `["a",["a1","a2","a3","a4","a5","a6","a7","a8","a9","a10"]]`, []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8"}, ""},
		{"duplicates, blanks and marks", `["a",["Red  Panda","red panda",""," ","\ue000red\ue001 fox\u0000","` + long + `"]]`, []string{"Red Panda", "red fox"}, ""},
		{"byte order mark", "\ufeff" + `["a",["a1"]]`, []string{"a1"}, ""},
		{"not UTF-8", "[\"a\",[\"\xee\xf1\xe5\xed\xfc\",\"a1\"]]", []string{"a1"}, ""},
		{"not only strings", `["a",[1,null,["x"],"a1"]]`, []string{"a1"}, ""},
		{"nothing found", `["zzqx",[],[],[]]`, nil, ""},
		{"null list", `["zzqx",null]`, nil, ""},
		{"query only", `["zzqx"]`, nil, ""},
		{"empty body", "", nil, ""},
		{"page instead of JSON", `<html>secret-query</html>`, nil, "bad_response"},
		{"list is an object", `["a",{"secret-query":1}]`, nil, "bad_response"},
		{"oversized", `["a",["` + strings.Repeat("x", maxSuggestionBody) + `"]]`, nil, "too_large"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := suggesterWith(func(*http.Request) (*http.Response, error) { return fixtureResponse(c.body), nil }).Suggest(context.Background(), "secret-query", "ru")
			if len(got) != len(c.want) || (len(got) > 0 && !reflect.DeepEqual(got, c.want)) || search.FailureReason(err) != c.reason {
				t.Fatalf("got %q err=%v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("query in error %v", err)
			}
		})
	}
}

func TestSuggestRequestFollowsLocaleAndLimits(t *testing.T) {
	for language, want := range map[string]string{
		"ru": "mkt=ru-RU&query=a+%26+b&setlang=ru", "en-GB": "mkt=en-GB&query=a+%26+b&setlang=en",
		"all": "query=a+%26+b", "xx": "mkt=en-US&query=a+%26+b&setlang=en",
	} {
		s := suggesterWith(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "www.bing.com" || r.URL.Path != "/osjson.aspx" || r.URL.RawQuery != want {
				t.Errorf("%s: %s%s?%s", language, r.URL.Host, r.URL.Path, r.URL.RawQuery)
			}
			if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > suggestTimeout {
				t.Errorf("%s: no short deadline", language)
			}
			return fixtureResponse(`["a",[]]`), nil
		})
		if _, err := s.Suggest(context.Background(), "a & b", language); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSuggesterFailures(t *testing.T) {
	calls, status := 0, http.StatusTooManyRequests
	s := suggesterWith(func(*http.Request) (*http.Response, error) {
		calls++
		response := fixtureResponse("secret-query")
		response.StatusCode = status
		return response, nil
	})
	for _, query := range []string{"", "  ", strings.Repeat("я", maxSuggestionRunes+1)} {
		if got, err := s.Suggest(context.Background(), query, "ru"); got != nil || err != nil || calls != 0 {
			t.Fatalf("%q asked Bing: %q %v", query, got, err)
		}
	}
	for range 3 {
		if _, err := s.Suggest(context.Background(), "secret-query", "ru"); !errors.Is(err, search.ErrSourcePaused) {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("paused suggester asked Bing %d times", calls)
	}
	s.(*suggester).pause.until = time.Time{}
	status = http.StatusNoContent
	if got, err := s.Suggest(context.Background(), "secret-query", "ru"); len(got) != 0 || err != nil {
		t.Fatalf("no content: %q %v", got, err)
	}
	status = http.StatusBadGateway
	if _, err := s.Suggest(context.Background(), "secret-query", "ru"); search.FailureReason(err) != "http_502" || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	slow := suggesterWith(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() })
	start := time.Now()
	if _, err := slow.Suggest(context.Background(), "secret-query", "ru"); search.FailureReason(err) != "timeout" || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}
