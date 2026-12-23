package db

import "context"

// Identity, presence and language live in the shared "core" store (internal/core),
// keyed on the global Telegram id. This Store keeps only searchy's private search
// analytics (searches/selections) — no users table, no language column.

// RecordSearch logs one answered search — counts and time only, NO query text.
func (s *Store) RecordSearch(ctx context.Context, userID int64, category string, resultCount, durationMs int, source string) {
	if !s.ready() {
		return
	}
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO searches (user_id, category, result_count, duration_ms, source)
		VALUES ($1, $2, $3, $4, $5)`,
		userID, nz(category), resultCount, durationMs, nz(source))
}

// RecordSelection logs a result the user picked/sent — type + engine only.
func (s *Store) RecordSelection(ctx context.Context, userID int64, resultType, engine string) {
	if !s.ready() {
		return
	}
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO selections (user_id, result_type, engine) VALUES ($1, $2, $3)`,
		userID, nz(resultType), nz(engine))
}

// Stats holds the numbers shown on a /stats panel (personal or global).
type Stats struct {
	Searches  int64
	Users     int64 // global only
	Sent      int64
	PhotoSent int64
	VideoSent int64
	PeakHour  int // 0-23, or -1 if there's no data
}

// UserStats computes one user's stats. ok is false when there is no database or
// it did not answer; the zeros returned then are not the user's numbers.
func (s *Store) UserStats(ctx context.Context, userID int64) (st Stats, ok bool) {
	return s.stats(ctx, `
		SELECT (SELECT count(*) FROM searches WHERE user_id=$1),
		       0::bigint,
		       sent, photos, videos,
		       COALESCE((SELECT EXTRACT(HOUR FROM created_at AT TIME ZONE 'Europe/Kyiv')::int
		                 FROM searches WHERE user_id=$1
		                 GROUP BY 1 ORDER BY count(*) DESC, 1 LIMIT 1), -1)
		FROM (SELECT count(*) AS sent,
		             count(*) FILTER (WHERE result_type='photo') AS photos,
		             count(*) FILTER (WHERE result_type='video') AS videos
		      FROM selections WHERE user_id=$1) picked`, userID)
}

// GlobalStats computes all-users aggregate stats. ok is false as in UserStats.
func (s *Store) GlobalStats(ctx context.Context) (st Stats, ok bool) {
	return s.stats(ctx, `
		SELECT searches, users,
		       sent, photos, videos,
		       COALESCE((SELECT EXTRACT(HOUR FROM created_at AT TIME ZONE 'Europe/Kyiv')::int
		                 FROM searches
		                 GROUP BY 1 ORDER BY count(*) DESC, 1 LIMIT 1), -1)
		FROM (SELECT count(*) AS searches, count(DISTINCT user_id) AS users FROM searches) made,
		     (SELECT count(*) AS sent,
		             count(*) FILTER (WHERE result_type='photo') AS photos,
		             count(*) FILTER (WHERE result_type='video') AS videos
		      FROM selections) picked`)
}

// stats reads one panel in one statement: one round trip, and numbers that
// belong to the same moment.
func (s *Store) stats(ctx context.Context, query string, args ...any) (Stats, bool) {
	if !s.ready() {
		return Stats{PeakHour: -1}, false
	}
	var st Stats
	err := s.pool.QueryRow(ctx, query, args...).
		Scan(&st.Searches, &st.Users, &st.Sent, &st.PhotoSent, &st.VideoSent, &st.PeakHour)
	if err != nil {
		return Stats{PeakHour: -1}, false
	}
	return st, true
}

// nz maps "" to nil so empty strings store as SQL NULL.
func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}
