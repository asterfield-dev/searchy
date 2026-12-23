// Package db is searchy's private search-analytics store (counts/timing of
// searches and selections — never query text). Shared identity, presence and
// language live in internal/core instead. Every method is nil-safe — if the bot
// runs without a database (DATABASE_URL unset or unreachable), the Store is nil
// and all calls become harmless no-ops, so search keeps working.
package db

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaSQL string

type Store struct {
	pool *pgxpool.Pool
}

// Open prepares the connection pool. Returns (nil, nil) if url is empty
// (persistence disabled) and an error only for a url it cannot parse. It does
// not wait for Postgres: a host reboot starts the bot and the database
// together, and a database that answers a few seconds later must not cost the
// analytics of the whole process lifetime. Call Connect to apply the schema.
func Open(ctx context.Context, url string) (*Store, error) {
	if url == "" {
		return nil, nil
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 8
	cfg.MinConns = 1 // keep one warm so an interactive /stats doesn't pay a cold connect
	cfg.MaxConnIdleTime = 5 * time.Minute
	// Without it a dial to a host that drops packets holds its pool slot for two
	// minutes, long after the query that asked for it gave up.
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Connect checks that Postgres answers and applies the schema. It is
// idempotent, so the caller can repeat it until it succeeds.
func (s *Store) Connect(ctx context.Context) error {
	if !s.ready() {
		return nil
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.pool.Ping(pingCtx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	// Bound schema application: schema.sql also sets lock_timeout/statement_timeout,
	// but a context deadline guarantees startup can't wedge on a held lock.
	schemaCtx, scancel := context.WithTimeout(ctx, 15*time.Second)
	defer scancel()
	if _, err := s.pool.Exec(schemaCtx, schemaSQL); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func (s *Store) ready() bool { return s != nil && s.pool != nil }
