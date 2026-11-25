package store

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCollector_ExportsPoolMetrics(t *testing.T) {
	tests := []struct {
		name      string
		readURL   string
		wantCount int
		wantMax   string
	}{
		{
			name:      "write pool only",
			wantCount: 9,
			wantMax:   `db_pool_max_conns{pool="write"} 7` + "\n",
		},
		{
			name:      "write and read pools",
			readURL:   "postgres://lab@127.0.0.1:2/lab",
			wantCount: 18,
			wantMax:   `db_pool_max_conns{pool="read"} 3` + "\n" + `db_pool_max_conns{pool="write"} 7` + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The pools are lazy: no Postgres is needed to read their stats.
			s, err := New(t.Context(), Config{
				URL:          "postgres://lab@127.0.0.1:1/lab",
				ReadURL:      tt.readURL,
				MaxConns:     7,
				ReadMaxConns: 3,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			t.Cleanup(s.Close)

			c := s.Collector()

			if got := testutil.CollectAndCount(c); got != tt.wantCount {
				t.Errorf("collected %d metrics, want %d", got, tt.wantCount)
			}
			if err := testutil.CollectAndCompare(c, strings.NewReader(`
# HELP db_pool_max_conns Maximum size of the connection pool.
# TYPE db_pool_max_conns gauge
`+tt.wantMax), "db_pool_max_conns"); err != nil {
				t.Errorf("db_pool_max_conns: %v", err)
			}
		})
	}
}

func TestNew_InvalidReadURL(t *testing.T) {
	t.Parallel()

	_, err := New(t.Context(), Config{
		URL:          "postgres://lab@127.0.0.1:1/lab",
		ReadURL:      "postgres://lab@127.0.0.1:notaport/lab",
		MaxConns:     1,
		ReadMaxConns: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "read pool") {
		t.Errorf("New() error = %v, want a read pool error", err)
	}
}
