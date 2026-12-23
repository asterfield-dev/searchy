package db

import (
	"context"
	"os"
	"testing"
	"time"
)

// Same contract as internal/core: without DATABASE_URL every Store method is a
// harmless no-op, and stats read as "no data" rather than an error.

func TestOpenEmptyURLDisablesStore(t *testing.T) {
	s, err := Open(context.Background(), "")
	if err != nil || s != nil {
		t.Fatalf("Open(\"\") = %v, %v; want nil, nil", s, err)
	}
}

func TestOpenInvalidURLFails(t *testing.T) {
	if _, err := Open(context.Background(), "://not-a-url"); err == nil {
		t.Fatal("Open with an unparseable URL must fail")
	}
}

// Postgres that is down reads as "no stats", never as zeros that look like the
// user's numbers, and the store stays usable for when it comes up.
func TestStatsReportFailureWhenPostgresIsDown(t *testing.T) {
	// Port 1 on loopback refuses instantly; no real service is contacted.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Open(ctx, "postgres://searchy:unused@127.0.0.1:1/searchy")
	if err != nil || s == nil {
		t.Fatalf("Open = %v, %v; want a store that connects later", s, err)
	}
	defer s.Close()
	if err := s.Connect(ctx); err == nil {
		t.Fatal("Connect against a refused port must return the ping error")
	}
	s.RecordSearch(ctx, 42, "images", 10, 120, "inline")
	s.RecordSelection(ctx, 42, "photo", "bing")
	if st, ok := s.UserStats(ctx, 42); ok || st != (Stats{PeakHour: -1}) {
		t.Fatalf("UserStats without Postgres = %+v, %v; want ok=false", st, ok)
	}
	if st, ok := s.GlobalStats(ctx); ok || st != (Stats{PeakHour: -1}) {
		t.Fatalf("GlobalStats without Postgres = %+v, %v; want ok=false", st, ok)
	}
}

// Needs a disposable Postgres: it creates searchy's tables and writes rows for
// two made-up users.
func TestStatsAgainstPostgres(t *testing.T) {
	url := os.Getenv("SEARCHY_ANALYTICS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires a disposable Postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 2 { // the caller may repeat Connect
		if err := s.Connect(ctx); err != nil {
			t.Fatal(err)
		}
	}

	const busy, quiet = -9001, -9002
	clean := func() {
		for _, table := range []string{"searches", "selections"} {
			if _, err := s.pool.Exec(ctx, "DELETE FROM "+table+" WHERE user_id IN ($1,$2)", busy, quiet); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	defer clean()
	before, ok := s.GlobalStats(ctx)
	if !ok {
		t.Fatal("GlobalStats failed against a live Postgres")
	}

	// 20:30 UTC in January is 22:30 in Kyiv.
	for _, at := range []string{"2026-01-05 20:30+00", "2026-01-06 20:30+00", "2026-01-06 03:00+00"} {
		if _, err := s.pool.Exec(ctx, "INSERT INTO searches (user_id, created_at) VALUES ($1, $2::timestamptz)", busy, at); err != nil {
			t.Fatal(err)
		}
	}
	s.RecordSearch(ctx, quiet, "", 0, 5, "")
	for _, kind := range []string{"photo", "photo", "video", ""} {
		s.RecordSelection(ctx, busy, kind, "bing")
	}

	want := Stats{Searches: 3, Sent: 4, PhotoSent: 2, VideoSent: 1, PeakHour: 22}
	if st, ok := s.UserStats(ctx, busy); !ok || st != want {
		t.Errorf("UserStats = %+v, %v; want %+v", st, ok, want)
	}
	if st, ok := s.UserStats(ctx, -9003); !ok || st != (Stats{PeakHour: -1}) {
		t.Errorf("UserStats of a stranger = %+v, %v; want zeros and ok", st, ok)
	}
	after, ok := s.GlobalStats(ctx)
	if !ok {
		t.Fatal("GlobalStats failed against a live Postgres")
	}
	if after.Searches-before.Searches != 4 || after.Users-before.Users != 2 ||
		after.Sent-before.Sent != 4 || after.PhotoSent-before.PhotoSent != 2 ||
		after.VideoSent-before.VideoSent != 1 {
		t.Errorf("GlobalStats went from %+v to %+v", before, after)
	}
}

func TestNilStoreMethodsAreNoOps(t *testing.T) {
	var s *Store
	ctx := context.Background()
	s.Close()
	if err := s.Connect(ctx); err != nil {
		t.Fatalf("nil Store.Connect = %v, want nil", err)
	}
	s.RecordSearch(ctx, 42, "images", 10, 120, "inline")
	s.RecordSelection(ctx, 42, "photo", "bing")

	st, ok := s.UserStats(ctx, 42)
	if ok || st.PeakHour != -1 {
		t.Fatalf("nil Store.UserStats = %+v, %v; want zero Stats with PeakHour -1, false", st, ok)
	}
	st, ok = s.GlobalStats(ctx)
	if ok || st.PeakHour != -1 || st.Searches != 0 || st.Users != 0 {
		t.Fatalf("nil Store.GlobalStats = %+v, %v; want zero Stats with PeakHour -1, false", st, ok)
	}
	if s.ready() {
		t.Fatal("nil Store must not report ready")
	}
}

func TestZeroValueStoreIsNotReady(t *testing.T) {
	s := &Store{}
	ctx := context.Background()
	if s.ready() {
		t.Fatal("zero Store must not report ready")
	}
	s.RecordSearch(ctx, 1, "mixed", 0, 0, "grid")
	if _, ok := s.UserStats(ctx, 1); ok {
		t.Fatal("zero Store.UserStats must report not-found")
	}
	if _, ok := s.GlobalStats(ctx); ok {
		t.Fatal("zero Store.GlobalStats must report not-found")
	}
	s.Close()
}

func TestNzMapsEmptyToNULL(t *testing.T) {
	if got := nz(""); got != nil {
		t.Errorf("nz(\"\") = %v, want nil (SQL NULL)", got)
	}
	if got := nz("video"); got != "video" {
		t.Errorf("nz(\"video\") = %v", got)
	}
}
