package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/fortega2/system-design-lab/app/internal/store"
)

// maxItemBody caps the size of a POST /items body.
const maxItemBody = 1 << 20

// Bounds of the limit query parameter of GET /items.
const (
	defaultListLimit = 20
	maxListLimit     = 100
)

// minLSNCookie carries the client's last commit LSN for read-your-writes.
const minLSNCookie = "min_lsn"

// ItemStore is what the items handlers need from the persistence layer.
type ItemStore interface {
	Get(ctx context.Context, id int64, minLSN store.LSN) (store.Item, error)
	Create(ctx context.Context, name, value string) (store.Item, store.LSN, error)
	ListByName(ctx context.Context, name string, limit int) ([]store.Item, error)
}

type createItemRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// handleGetItem serves GET /items/{id}.
func (s *Server) handleGetItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id must be a positive integer"})
		return
	}

	item, err := s.items.Get(r.Context(), id, minLSN(r))
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// handleListItems serves GET /items?name=X&limit=N: the newest items with that name.
func (s *Server) handleListItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	if strings.TrimSpace(name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	limit := defaultListLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxListLimit {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 100"})
			return
		}
		limit = n
	}

	items, err := s.items.ListByName(r.Context(), name, limit)
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// handleCreateItem serves POST /items.
func (s *Server) handleCreateItem(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxItemBody)

	var req createItemRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}

	item, lsn, err := s.items.Create(r.Context(), req.Name, req.Value)
	switch {
	case errors.Is(err, store.ErrNoLSN):
		// Committed: a 500 would make the client retry and duplicate the item.
		s.logger.WarnContext(r.Context(), "created item without read-your-writes token", "error", err)
	case err != nil:
		s.writeStoreError(w, r, err)
		return
	case lsn != "":
		http.SetCookie(w, &http.Cookie{ //nolint:gosec // no Secure: the lab serves plain HTTP, like the session cookie
			Name: minLSNCookie, Value: string(lsn), Path: "/items",
			HttpOnly: true, SameSite: http.SameSiteLaxMode,
		})
	}
	writeJSON(w, http.StatusCreated, item)
}

// minLSN returns the request's LSN cookie; a missing or malformed one means none.
func minLSN(r *http.Request) store.LSN {
	c, err := r.Cookie(minLSNCookie)
	if err != nil {
		return ""
	}
	lsn, _ := store.ParseLSN(c.Value)
	return lsn
}

// writeStoreError maps a store error to an HTTP response. Technical details
// are logged here, once, and never sent to the client.
func (s *Server) writeStoreError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
	case r.Context().Err() != nil:
		// The client is gone: nothing to answer. The metrics record a 499.
	case errors.Is(err, context.DeadlineExceeded):
		s.logger.WarnContext(r.Context(), "database timeout", "error", err)
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "database timeout"})
	default:
		s.logger.ErrorContext(r.Context(), "store operation failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}
}
