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

	created, _, err := s.Create(t.Context(), "widget", "blue")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if created.ID <= 0 || created.CreatedAt.IsZero() {
		t.Fatalf("Create() = %+v, want generated id and created_at", created)
	}

	got, err := s.Get(t.Context(), created.ID, "")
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

func TestStore_ListByName(t *testing.T) {
	s := newTestStore(t, Config{})
	name := "list-" + time.Now().Format(time.RFC3339Nano)

	ids := make([]int64, 0, 3)
	for _, v := range []string{"a", "b", "c"} {
		it, _, err := s.Create(t.Context(), name, v)
		if err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		ids = append(ids, it.ID)
	}

	got, err := s.ListByName(t.Context(), name, 2)
	if err != nil {
		t.Fatalf("ListByName() error = %v", err)
	}
	if len(got) != 2 || got[0].ID != ids[2] || got[1].ID != ids[1] {
		t.Errorf("ListByName() ids = %v, want newest two %v", itemIDs(got), []int64{ids[2], ids[1]})
	}

	empty, err := s.ListByName(t.Context(), name+"-missing", 20)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("ListByName(missing) = %v, %v; want empty non-nil slice", empty, err)
	}
}

func itemIDs(items []Item) []int64 {
	ids := make([]int64, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return ids
}

func TestStore_GetNotFound(t *testing.T) {
	s := newTestStore(t, Config{})

	if _, err := s.Get(t.Context(), 1<<62, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestStore_TimeoutIsDeadlineExceeded(t *testing.T) {
	s := newTestStore(t, Config{Timeout: time.Nanosecond})

	if _, err := s.Get(t.Context(), 1, ""); !errors.Is(err, context.DeadlineExceeded) {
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

	created, _, err := s.Create(t.Context(), "widget", "green")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := s.Get(t.Context(), created.ID, ""); err != nil {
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

	created, _, err := s.Create(t.Context(), "widget", "red")
	if err != nil {
		t.Fatalf("Create() error = %v, want writes unaffected by the read pool", err)
	}
	if err := s.Ping(t.Context()); err != nil {
		t.Errorf("Ping() error = %v, want readiness to check only the primary", err)
	}

	// No fallback to the primary.
	_, err = s.Get(t.Context(), created.ID, "")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Get() error = %v, want a connection error from the read pool", err)
	}
}

func TestStore_ReadYourWrites(t *testing.T) {
	// Same Postgres behind both pools: on a primary the replay LSN is the current one.
	s := newTestStore(t, Config{ReadURL: testURL(t), ReadYourWrites: true})

	created, lsn, err := s.Create(t.Context(), "widget", "lsn")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, ok := ParseLSN(string(lsn)); !ok {
		t.Fatalf("Create() lsn = %q, want a valid LSN", lsn)
	}

	t.Run("caught up reads the read pool", func(t *testing.T) {
		got, err := s.Get(t.Context(), created.ID, lsn)
		if err != nil || got.Name != "widget" {
			t.Fatalf("Get() = (%+v, %v), want the item", got, err)
		}
		if n := s.readFallbacks.Load(); n != 0 {
			t.Errorf("readFallbacks = %d, want 0", n)
		}
	})

	t.Run("caught up and missing is not found", func(t *testing.T) {
		if _, err := s.Get(t.Context(), 1<<62, lsn); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get() error = %v, want ErrNotFound", err)
		}
	})

	t.Run("behind falls back to the primary", func(t *testing.T) {
		before := s.write.Stat().AcquireCount()
		got, err := s.Get(t.Context(), created.ID, "FFFFFFFF/0")
		if err != nil || got.ID != created.ID {
			t.Fatalf("Get() = (%+v, %v), want the item from the primary", got, err)
		}
		if n := s.readFallbacks.Load(); n != 1 {
			t.Errorf("readFallbacks = %d, want 1", n)
		}
		if n := s.write.Stat().AcquireCount() - before; n != 1 {
			t.Errorf("write pool acquires = %d, want 1 (the fallback)", n)
		}
	})
}

func TestStore_ReadYourWritesNeedsReadPool(t *testing.T) {
	s := newTestStore(t, Config{ReadYourWrites: true})

	_, lsn, err := s.Create(t.Context(), "widget", "no read pool")
	if err != nil || lsn != "" {
		t.Errorf("Create() = (%q, %v), want no LSN without a read pool", lsn, err)
	}
}
