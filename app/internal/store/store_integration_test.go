//go:build integration

package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// testURL returns DATABASE_URL, skipping the test when it is not set.
func testURL(t *testing.T) string {
	t.Helper()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set")
	}
	return url
}

// newTestStore applies the schema; empty URL and pool sizes default to DATABASE_URL and 4.
func newTestStore(t *testing.T, cfg Config) *Store {
	t.Helper()

	if cfg.URL == "" {
		cfg.URL = testURL(t)
	}
	if cfg.MaxConns == 0 {
		cfg.MaxConns = 4
	}
	if cfg.ReadMaxConns == 0 {
		cfg.ReadMaxConns = 4
	}
	applySchema(t, cfg.URL)

	s, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func applySchema(t *testing.T, url string) {
	t.Helper()

	pool, err := pgxpool.New(t.Context(), url)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	defer pool.Close()

	var exists bool
	if err := pool.QueryRow(t.Context(), `SELECT to_regclass('items') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("checking schema: %v", err)
	}
	if exists {
		return
	}

	schema, err := os.ReadFile("../../schema/001_items.sql")
	if err != nil {
		t.Fatalf("reading schema: %v", err)
	}
	if _, err := pool.Exec(t.Context(), string(schema)); err != nil {
		t.Fatalf("applying schema: %v", err)
	}
}

func TestStore_CreateAndGet(t *testing.T) {
	s := newTestStore(t, Config{})

	created, err := s.Create(t.Context(), "widget", "blue")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if created.ID <= 0 || created.CreatedAt.IsZero() {
		t.Fatalf("Create() = %+v, want generated id and created_at", created)
	}

	got, err := s.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.Name != "widget" || got.Value != "blue" {
		t.Errorf("Get() = %+v, want name=widget value=blue", got)
	}

	if n := s.write.Stat().AcquireCount(); n < 2 {
		t.Errorf("pool AcquireCount = %d, want >= 2 after two queries", n)
	}
	if n := testutil.CollectAndCount(s.Collector(), "db_pool_acquires_total"); n != 1 {
		t.Errorf("db_pool_acquires_total series = %d, want 1", n)
	}
}

func TestStore_GetNotFound(t *testing.T) {
	s := newTestStore(t, Config{})

	if _, err := s.Get(t.Context(), 1<<62); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestStore_TimeoutIsDeadlineExceeded(t *testing.T) {
	s := newTestStore(t, Config{Timeout: time.Nanosecond})

	if _, err := s.Get(t.Context(), 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Get() error = %v, want context.DeadlineExceeded", err)
	}
}

func TestStore_Ping(t *testing.T) {
	s := newTestStore(t, Config{})

	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() error = %v", err)
	}
}

func TestStore_ReadPoolServesReads(t *testing.T) {
	// Same Postgres behind both pools: the test checks which pool runs each query.
	s := newTestStore(t, Config{ReadURL: testURL(t)})

	created, err := s.Create(t.Context(), "widget", "green")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := s.Get(t.Context(), created.ID); err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if n := s.write.Stat().AcquireCount(); n != 1 {
		t.Errorf("write pool AcquireCount = %d, want 1 (the insert)", n)
	}
	if n := s.read.Stat().AcquireCount(); n != 1 {
		t.Errorf("read pool AcquireCount = %d, want 1 (the select)", n)
	}
}

func TestStore_ReadPoolDownKeepsWritesAndReadiness(t *testing.T) {
	// Nothing listens on port 1: the read pool cannot connect.
	s := newTestStore(t, Config{ReadURL: "postgres://lab@127.0.0.1:1/lab?connect_timeout=1"})

	created, err := s.Create(t.Context(), "widget", "red")
	if err != nil {
		t.Fatalf("Create() error = %v, want writes unaffected by the read pool", err)
	}
	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() error = %v, want readiness to check only the primary", err)
	}

	// No fallback to the primary.
	_, err = s.Get(t.Context(), created.ID)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Get() error = %v, want a connection error from the read pool", err)
	}
}
