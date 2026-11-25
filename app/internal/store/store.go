// Package store is the Postgres access layer of the lab app.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when the requested item does not exist.
var ErrNotFound = errors.New("item not found")

// Item is a row of the items table.
type Item struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
}

// Config configures the store's connection pools.
type Config struct {
	URL          string // primary: writes, and reads when ReadURL is empty
	ReadURL      string // optional: every read goes to its own pool
	MaxConns     int32
	ReadMaxConns int32
	Timeout      time.Duration // 0 = no timeout, on purpose
}

// Store runs queries against Postgres through connection pools.
type Store struct {
	write   *pgxpool.Pool
	read    *pgxpool.Pool // same as write without ReadURL
	timeout time.Duration
}

// New creates lazy pools: the app starts even while Postgres is down.
func New(ctx context.Context, cfg Config) (*Store, error) {
	write, err := newPool(ctx, cfg.URL, cfg.MaxConns)
	if err != nil {
		return nil, fmt.Errorf("write pool: %w", err)
	}
	s := &Store{write: write, read: write, timeout: cfg.Timeout}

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

// Get returns the item with the given id, or ErrNotFound. Reads from the read pool.
func (s *Store) Get(ctx context.Context, id int64) (Item, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()

	var it Item
	err := s.read.QueryRow(ctx,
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

// Create inserts a new item and returns it as stored.
func (s *Store) Create(ctx context.Context, name, value string) (Item, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()

	var it Item
	err := s.write.QueryRow(ctx,
		`INSERT INTO items (name, value) VALUES ($1, $2) RETURNING id, name, value, created_at`, name, value,
	).Scan(&it.ID, &it.Name, &it.Value, &it.CreatedAt)
	if err != nil {
		return Item{}, fmt.Errorf("creating item: %w", err)
	}
	return it, nil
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
