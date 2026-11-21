package server

import (
	"crypto/rand"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	sessionCookie = "lab_sid"
	// sessionTTL drops sessions idle this long, so load tests cannot grow
	// memory without bound.
	sessionTTL = 10 * time.Minute
	// sessionSweepEvery spaces out full scans for expired sessions.
	sessionSweepEvery = time.Minute
)

// session is a shopping cart that lives only in this process: other replicas
// do not know it and a restart loses it. That is what phase 1 E4 measures.
type session struct {
	cart     int
	lastSeen time.Time
}

type sessionStore struct {
	mu        sync.Mutex
	sessions  map[string]*session
	lastSweep time.Time
	now       func() time.Time
	misses    prometheus.Counter
}

func newSessionStore(reg prometheus.Registerer, now func() time.Time) *sessionStore {
	s := &sessionStore{sessions: map[string]*session{}, now: now, lastSweep: now()}
	f := promauto.With(reg)
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "sessions_active",
		Help: "Sessions held in this instance's memory.",
	}, func() float64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return float64(len(s.sessions))
	})
	s.misses = f.NewCounter(prometheus.CounterOpts{
		Name: "session_misses_total",
		Help: "Requests carrying a session this instance does not know.",
	})
	return s
}

func (s *sessionStore) create() string {
	id := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Sub(s.lastSweep) >= sessionSweepEvery {
		for k, v := range s.sessions {
			if now.Sub(v.lastSeen) >= sessionTTL {
				delete(s.sessions, k)
			}
		}
		s.lastSweep = now
	}
	s.sessions[id] = &session{lastSeen: now}
	return id
}

// update applies fn to the session and returns its cart, or false if this
// instance does not hold a live session with that id.
func (s *sessionStore) update(id string, fn func(*session)) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sess, ok := s.sessions[id]
	if !ok || now.Sub(sess.lastSeen) >= sessionTTL {
		s.misses.Inc()
		return 0, false
	}
	sess.lastSeen = now
	if fn != nil {
		fn(sess)
	}
	return sess.cart, true
}

// handleCreateSession serves POST /session.
func (s *Server) handleCreateSession(w http.ResponseWriter, _ *http.Request) {
	id := s.sessions.create()
	// No Secure: the lab serves plain HTTP, and clients would never send it back.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // see above
		Name:     sessionCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusCreated, map[string]any{"cart": 0, "instance": s.instance})
}

// handleAddToCart serves POST /session/cart.
func (s *Server) handleAddToCart(w http.ResponseWriter, r *http.Request) {
	s.withSession(w, r, func(sess *session) { sess.cart++ })
}

// handleGetSession serves GET /session.
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	s.withSession(w, r, nil)
}

func (s *Server) withSession(w http.ResponseWriter, r *http.Request, fn func(*session)) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing session cookie"})
		return
	}
	cart, ok := s.sessions.update(c.Value, fn)
	if !ok {
		// A real app would often start an empty session here, silently.
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cart": cart, "instance": s.instance})
}
