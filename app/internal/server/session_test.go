package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type sessionResponse struct {
	Cart     int    `json:"cart"`
	Instance string `json:"instance"`
}

func doSession(t *testing.T, h http.Handler, method, path, sid string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	if sid != "" {
		req.Header.Set("Cookie", sessionCookie+"="+sid)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func createSession(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := doSession(t, h, http.MethodPost, "/session", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /session status = %d, want %d", rec.Code, http.StatusCreated)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			if !c.HttpOnly {
				t.Error("session cookie is not HttpOnly")
			}
			return c.Value
		}
	}
	t.Fatalf("POST /session did not set the %s cookie", sessionCookie)
	return ""
}

func TestSession_CartFlow(t *testing.T) {
	h := newTestServer(nil).Handler()
	sid := createSession(t, h)

	for range 3 {
		if rec := doSession(t, h, http.MethodPost, "/session/cart", sid); rec.Code != http.StatusOK {
			t.Fatalf("POST /session/cart status = %d, want 200", rec.Code)
		}
	}

	rec := doSession(t, h, http.MethodGet, "/session", sid)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /session status = %d, want 200", rec.Code)
	}
	var got sessionResponse
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decoding body: %v", err)
	}
	if got.Cart != 3 || got.Instance != "test-1" {
		t.Errorf("session = %+v, want cart 3 on test-1", got)
	}
}

func TestSession_UnknownOrMissing(t *testing.T) {
	tests := []struct {
		name       string
		sid        string
		want       int
		wantMisses float64
	}{
		{name: "session from another instance", sid: "elsewhere", want: http.StatusNotFound, wantMisses: 1},
		{name: "no cookie", want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := newTestServer(nil)
			rec := doSession(t, s.Handler(), http.MethodPost, "/session/cart", tt.sid)

			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if got := testutil.ToFloat64(s.sessions.misses); got != tt.wantMisses {
				t.Errorf("session_misses_total = %v, want %v", got, tt.wantMisses)
			}
		})
	}
}

func TestSessionStore_Expiry(t *testing.T) {
	now := time.Unix(0, 0)
	reg := prometheus.NewRegistry()
	st := newSessionStore(reg, func() time.Time { return now })

	idle := st.create()
	active := st.create()

	now = now.Add(sessionTTL / 2)
	if _, ok := st.update(active, nil); !ok {
		t.Fatal("active session missing before its TTL")
	}

	now = now.Add(sessionTTL / 2)
	if _, ok := st.update(idle, nil); ok {
		t.Error("idle session still served after its TTL")
	}
	if _, ok := st.update(active, nil); !ok {
		t.Error("session used within its TTL expired")
	}

	st.create() // a create past sessionSweepEvery drops expired sessions
	want := `
# HELP sessions_active Sessions held in this instance's memory.
# TYPE sessions_active gauge
sessions_active 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "sessions_active"); err != nil {
		t.Errorf("want active + new session only: %v", err)
	}
}

func TestSessionStore_ConcurrentUpdates(t *testing.T) {
	st := newSessionStore(prometheus.NewRegistry(), time.Now)
	id := st.create()

	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { st.update(id, func(s *session) { s.cart++ }) })
	}
	wg.Wait()

	if cart, _ := st.update(id, nil); cart != 100 {
		t.Errorf("cart = %d, want 100", cart)
	}
}
