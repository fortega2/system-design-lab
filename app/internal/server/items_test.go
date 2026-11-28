package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/fortega2/system-design-lab/app/internal/store"
)

// fakeStore returns the configured item/lsn/error and records the last call.
type fakeStore struct {
	item store.Item
	lsn  store.LSN
	err  error

	gotID     int64
	gotMinLSN store.LSN
	gotName   string
	gotValue  string
	gotLimit  int
}

func (f *fakeStore) Get(_ context.Context, id int64, minLSN store.LSN) (store.Item, error) {
	f.gotID, f.gotMinLSN = id, minLSN
	return f.item, f.err
}

func (f *fakeStore) Create(_ context.Context, name, value string) (store.Item, store.LSN, error) {
	f.gotName, f.gotValue = name, value
	return f.item, f.lsn, f.err
}

func (f *fakeStore) ListByName(_ context.Context, name string, limit int) ([]store.Item, error) {
	f.gotName, f.gotLimit = name, limit
	if f.err != nil {
		return nil, f.err
	}
	return []store.Item{f.item}, nil
}

func newItemsServer(items ItemStore) http.Handler {
	return New(Deps{
		Instance: "test-1",
		Logger:   slog.New(slog.DiscardHandler),
		Registry: prometheus.NewRegistry(),
		Items:    items,
	}).Handler()
}

func doBody(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
	return rec
}

func TestGetItem(t *testing.T) {
	item := store.Item{ID: 7, Name: "widget", Value: "blue", CreatedAt: time.Unix(0, 0).UTC()}

	tests := []struct {
		name string
		path string
		err  error
		want int
	}{
		{name: "found", path: "/items/7", want: http.StatusOK},
		{name: "not found", path: "/items/7", err: store.ErrNotFound, want: http.StatusNotFound},
		{name: "database timeout", path: "/items/7", err: context.DeadlineExceeded, want: http.StatusGatewayTimeout},
		{name: "database error", path: "/items/7", err: errors.New("boom"), want: http.StatusInternalServerError},
		{name: "non numeric id", path: "/items/abc", want: http.StatusBadRequest},
		{name: "zero id", path: "/items/0", want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := &fakeStore{item: item, err: tt.err}
			rec := do(t, newItemsServer(fs), http.MethodGet, tt.path)

			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tt.want, rec.Body)
			}
			if tt.want != http.StatusOK {
				return
			}
			var got store.Item
			if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
				t.Fatalf("decoding body: %v", err)
			}
			if got != item || fs.gotID != 7 {
				t.Errorf("got item %+v (store asked for id %d), want %+v", got, fs.gotID, item)
			}
		})
	}
}

func TestCreateItem(t *testing.T) {
	tests := []struct {
		name string
		body string
		err  error
		want int
	}{
		{name: "created", body: `{"name":"widget","value":"blue"}`, want: http.StatusCreated},
		{name: "missing name", body: `{"value":"blue"}`, want: http.StatusBadRequest},
		{name: "blank name", body: `{"name":"   "}`, want: http.StatusBadRequest},
		{name: "invalid json", body: `{"name":`, want: http.StatusBadRequest},
		{name: "unknown field", body: `{"name":"w","color":"red"}`, want: http.StatusBadRequest},
		{name: "database error", body: `{"name":"widget"}`, err: errors.New("boom"), want: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := &fakeStore{item: store.Item{ID: 1, Name: "widget", Value: "blue"}, err: tt.err}
			rec := doBody(t, newItemsServer(fs), http.MethodPost, "/items", tt.body)

			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tt.want, rec.Body)
			}
			if tt.want == http.StatusCreated && (fs.gotName != "widget" || fs.gotValue != "blue") {
				t.Errorf("store got (%q, %q), want (widget, blue)", fs.gotName, fs.gotValue)
			}
		})
	}
}

func TestCreateItem_LSNCookie(t *testing.T) {
	tests := []struct {
		name       string
		lsn        store.LSN
		err        error
		wantCookie string
	}{
		{name: "token", lsn: "0/3000148", wantCookie: "0/3000148"},
		{name: "read-your-writes off", wantCookie: ""},
		{name: "lsn unavailable still creates", err: store.ErrNoLSN, wantCookie: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := &fakeStore{item: store.Item{ID: 1, Name: "widget"}, lsn: tt.lsn, err: tt.err}
			rec := doBody(t, newItemsServer(fs), http.MethodPost, "/items", `{"name":"widget"}`)

			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
			}
			var got string
			for _, c := range rec.Result().Cookies() {
				if c.Name == minLSNCookie {
					got = c.Value
				}
			}
			if got != tt.wantCookie {
				t.Errorf("min_lsn cookie = %q, want %q", got, tt.wantCookie)
			}
		})
	}
}

func TestGetItem_PassesLSNCookie(t *testing.T) {
	tests := []struct {
		name   string
		cookie string
		want   store.LSN
	}{
		{name: "valid", cookie: "16/B374D848", want: "16/B374D848"},
		{name: "malformed is ignored", cookie: "zz/top", want: ""},
		{name: "no cookie", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := &fakeStore{item: store.Item{ID: 7}}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/items/7", nil)
			if tt.cookie != "" {
				req.Header.Set("Cookie", minLSNCookie+"="+tt.cookie)
			}
			rec := httptest.NewRecorder()
			newItemsServer(fs).ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if fs.gotMinLSN != tt.want {
				t.Errorf("store got minLSN %q, want %q", fs.gotMinLSN, tt.want)
			}
		})
	}
}

func TestItems_NotRegisteredWithoutStore(t *testing.T) {
	rec := do(t, newItemsServer(nil), http.MethodGet, "/items/1")

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when no store is configured", rec.Code)
	}
}

func TestListItems(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		err       error
		want      int
		wantName  string
		wantLimit int
	}{
		{name: "default limit", path: "/items?name=user-1", want: http.StatusOK, wantName: "user-1", wantLimit: 20},
		{name: "explicit limit", path: "/items?name=user-1&limit=100", want: http.StatusOK, wantName: "user-1", wantLimit: 100},
		{name: "missing name", path: "/items", want: http.StatusBadRequest},
		{name: "blank name", path: "/items?name=%20", want: http.StatusBadRequest},
		{name: "zero limit", path: "/items?name=a&limit=0", want: http.StatusBadRequest},
		{name: "limit too big", path: "/items?name=a&limit=101", want: http.StatusBadRequest},
		{name: "non numeric limit", path: "/items?name=a&limit=x", want: http.StatusBadRequest},
		{name: "database timeout", path: "/items?name=a", err: context.DeadlineExceeded, want: http.StatusGatewayTimeout},
		{name: "database error", path: "/items?name=a", err: errors.New("boom"), want: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fs := &fakeStore{item: store.Item{ID: 7, Name: tt.wantName}, err: tt.err}
			rec := do(t, newItemsServer(fs), http.MethodGet, tt.path)

			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.want, rec.Body.String())
			}
			if tt.want != http.StatusOK {
				return
			}
			if fs.gotName != tt.wantName || fs.gotLimit != tt.wantLimit {
				t.Errorf("ListByName(%q, %d), want (%q, %d)", fs.gotName, fs.gotLimit, tt.wantName, tt.wantLimit)
			}
			var got []store.Item
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 1 || got[0].ID != 7 {
				t.Errorf("body = %s, want one item with id 7", rec.Body.String())
			}
		})
	}
}
