// Package store is the Postgres access layer of the lab app.
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when the requested item does not exist.
var ErrNotFound = errors.New("item not found")

// ErrNoLSN means the item was created but its commit LSN could not be read.
var ErrNoLSN = errors.New("commit lsn unavailable")

// Item is a row of the items table.
type Item struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
}

// LSN is a WAL position as Postgres prints it (e.g. "0/3000148"); empty means none.
type LSN string

var lsnPattern = regexp.MustCompile(`^[0-9A-Fa-f]{1,8}/[0-9A-Fa-f]{1,8}$`)

// ParseLSN validates s as an LSN.
func ParseLSN(s string) (LSN, bool) {
	if !lsnPattern.MatchString(s) {
		return "", false
	}
	return LSN(s), true
}

// Config configures the store's connection pools.
type Config struct {
	URL            string // primary: writes, and reads when ReadURL is empty
	ReadURL        string // optional: every read goes to its own pool
	MaxConns       int32
	ReadMaxConns   int32
	Timeout        time.Duration // 0 = no timeout, on purpose
	ReadYourWrites bool          // Create returns the commit LSN; Get honors it
}

// Store runs queries against Postgres through connection pools.
type Store struct {
	write          *pgxpool.Pool
	read           *pgxpool.Pool // same as write without ReadURL
	timeout        time.Duration
	readYourWrites bool
	readFallbacks  atomic.Uint64
}

// New creates lazy pools: the app starts even while Postgres is down.
func New(ctx context.Context, cfg Config) (*Store, error) {
	write, err := newPool(ctx, cfg.URL, cfg.MaxConns)
	if err != nil {
		return nil, fmt.Errorf("write pool: %w", err)
	}
	s := &Store{write: write, read: write, timeout: cfg.Timeout, readYourWrites: cfg.ReadYourWrites}

	if cfg.ReadURL != "" {
		read, err := newPool(ctx, cfg.ReadURL, cfg.ReadMaxConns)
		if err != nil {
			write.Close()
			return nil, fmt.Errorf("read pool: %w", err)
		}
		s.read = read
	}
	return s, nil
}

func newPool(ctx context.Context, url string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parsing database url: %w", err)
	}
	cfg.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("creating pool: %w", err)
	}
	return pool, nil
}

// Get returns the item with the given id, or ErrNotFound; a minLSN the read pool lacks sends it to the primary.
func (s *Store) Get(ctx context.Context, id int64, minLSN LSN) (Item, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()

	if minLSN == "" || !s.readYourWrites || !s.hasReadPool() {
		return getItem(ctx, s.read, id)
	}

	it, caughtUp, err := getItemIfCaughtUp(ctx, s.read, id, minLSN)
	if err != nil || caughtUp {
		return it, err
	}
	s.readFallbacks.Add(1)
	return getItem(ctx, s.write, id)
}

func getItem(ctx context.Context, pool *pgxpool.Pool, id int64) (Item, error) {
	var it Item
	err := pool.QueryRow(ctx,
		`SELECT id, name, value, created_at FROM items WHERE id = $1`, id,
	).Scan(&it.ID, &it.Name, &it.Value, &it.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("getting item %d: %w", id, err)
	}
	return it, nil
}

// ListByName returns the newest items with the given name, up to limit, from the read pool.
func (s *Store) ListByName(ctx context.Context, name string, limit int) ([]Item, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()

	rows, err := s.read.Query(ctx,
		`SELECT id, name, value, created_at FROM items WHERE name = $1 ORDER BY created_at DESC LIMIT $2`,
		name, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("listing items named %q: %w", name, err)
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Item])
	if err != nil {
		return nil, fmt.Errorf("listing items named %q: %w", name, err)
	}
	if items == nil {
		items = []Item{}
	}
	return items, nil
}

// getItemIfCaughtUp checks replay, then reads: one batch, so one connection even via lab_ro.
func getItemIfCaughtUp(ctx context.Context, pool *pgxpool.Pool, id int64, minLSN LSN) (Item, bool, error) {
	// Two statements, not one: a statement's snapshot predates the functions it evaluates.
	batch := &pgx.Batch{}
	// On a primary pg_last_wal_replay_lsn() is NULL: everything up to the current LSN is visible.
	batch.Queue(`SELECT coalesce(pg_last_wal_replay_lsn(), pg_current_wal_lsn()) >= $1::pg_lsn`, string(minLSN))
	batch.Queue(`SELECT id, name, value, created_at FROM items WHERE id = $1`, id)
	br := pool.SendBatch(ctx, batch)
	defer br.Close()

	var caughtUp bool
	if err := br.QueryRow().Scan(&caughtUp); err != nil {
		return Item{}, false, fmt.Errorf("checking replay of item %d: %w", id, err)
	}
	if !caughtUp {
		return Item{}, false, nil
	}

	var it Item
	err := br.QueryRow().Scan(&it.ID, &it.Name, &it.Value, &it.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, true, ErrNotFound
	}
	if err != nil {
		return Item{}, true, fmt.Errorf("getting item %d: %w", id, err)
	}
	return it, true, nil
}

// Create inserts a new item; with ReadYourWrites it also returns its commit LSN.
func (s *Store) Create(ctx context.Context, name, value string) (Item, LSN, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()

	var it Item
	err := s.write.QueryRow(ctx,
		`INSERT INTO items (name, value) VALUES ($1, $2) RETURNING id, name, value, created_at`, name, value,
	).Scan(&it.ID, &it.Name, &it.Value, &it.CreatedAt)
	if err != nil {
		return Item{}, "", fmt.Errorf("creating item: %w", err)
	}
	if !s.readYourWrites || !s.hasReadPool() {
		return it, "", nil
	}

	// Read after the commit: an LSN taken inside the INSERT precedes its commit record.
	var lsn string
	if err := s.write.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn); err != nil {
		return it, "", fmt.Errorf("%w: %w", ErrNoLSN, err)
	}
	return it, LSN(lsn), nil
}

// Ping checks only the primary: a dead replica must not fail readiness.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.write.Ping(ctx); err != nil {
		return fmt.Errorf("pinging postgres: %w", err)
	}
	return nil
}

// Close closes every connection of both pools.
func (s *Store) Close() {
	if s.hasReadPool() {
		s.read.Close()
	}
	s.write.Close()
}

// hasReadPool reports whether reads go to their own pool.
func (s *Store) hasReadPool() bool {
	return s.read != s.write
}

func (s *Store) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, s.timeout)
}
