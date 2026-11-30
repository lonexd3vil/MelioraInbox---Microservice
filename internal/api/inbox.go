package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/lonexd3vil/meliora-inbox/internal/httpx"
	"github.com/lonexd3vil/meliora-inbox/internal/store"
)

const (
	// maxPayloadBytes bounds one notification's payload. A push event carries
	// a title and a hint to refresh; anything larger belongs behind a URL.
	maxPayloadBytes = 64 << 10
	// maxAcknowledgements bounds one ack so a bad client cannot ask for an
	// unbounded pipeline.
	maxAcknowledgements = 100
	// maxTTL keeps a caller from writing a key that never expires.
	maxTTL = 30 * 24 * time.Hour
)

type pushRequest struct {
	UserID     string      `json:"user_id"`
	Event      store.Event `json:"event"`
	TTLSeconds int         `json:"ttl_seconds"`
	MaxEvents  int64       `json:"max_events"`
}

type pushResponse struct {
	Stored  bool  `json:"stored"`
	Version int64 `json:"version"`
}

func (s *Server) push(w http.ResponseWriter, r *http.Request, body []byte) {
	var request pushRequest
	if !decode(w, r, body, &request) {
		return
	}
	if message, ok := validUserID(request.UserID); !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", message)
		return
	}
	if strings.TrimSpace(request.Event.ID) == "" || !validToken(request.Event.ID, 128) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "event.id is required")
		return
	}
	if strings.TrimSpace(request.Event.Kind) == "" || len(request.Event.Kind) > 64 {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "event.kind is required")
		return
	}
	if len(request.Event.Payload) > maxPayloadBytes {
		httpx.WriteError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large",
			"event.payload is larger than the inbox accepts")
		return
	}
	if len(request.Event.Payload) > 0 && !json.Valid(request.Event.Payload) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "event.payload must be valid JSON")
		return
	}
	if request.Event.CreatedAt.IsZero() {
		request.Event.CreatedAt = time.Now().UTC()
	}

	ttl := s.cfg.InboxTTL
	if request.TTLSeconds > 0 {
		ttl = clampDuration(time.Duration(request.TTLSeconds)*time.Second, time.Minute, maxTTL)
	}
	maxEvents := s.cfg.InboxMaxEvents
	if request.MaxEvents > 0 {
		maxEvents = min(request.MaxEvents, s.cfg.InboxMaxEvents)
	}

	stored, version, err := s.store.Push(r.Context(), request.UserID, request.Event, ttl, maxEvents)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, pushResponse{Stored: stored, Version: version})
}

type readRequest struct {
	UserID string `json:"user_id"`
	Limit  int    `json:"limit"`
}

type readResponse struct {
	Events  []store.Event `json:"events"`
	Version int64         `json:"version"`
}

func (s *Server) read(w http.ResponseWriter, r *http.Request, body []byte) {
	var request readRequest
	if !decode(w, r, body, &request) {
		return
	}
	if message, ok := validUserID(request.UserID); !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", message)
		return
	}
	limit := request.Limit
	if limit <= 0 {
		limit = s.cfg.ReadLimitDefault
	}
	if limit > s.cfg.ReadLimitMax {
		limit = s.cfg.ReadLimitMax
	}
	events, version, err := s.store.Read(r.Context(), request.UserID, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if events == nil {
		events = []store.Event{}
	}
	httpx.JSON(w, http.StatusOK, readResponse{Events: events, Version: version})
}

type ackRequest struct {
	UserID string   `json:"user_id"`
	IDs    []string `json:"ids"`
}

type ackResponse struct {
	Removed int `json:"removed"`
}

func (s *Server) ack(w http.ResponseWriter, r *http.Request, body []byte) {
	var request ackRequest
	if !decode(w, r, body, &request) {
		return
	}
	if message, ok := validUserID(request.UserID); !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", message)
		return
	}
	if len(request.IDs) == 0 {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "ids is required")
		return
	}
	if len(request.IDs) > maxAcknowledgements {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "too many ids in one acknowledgement")
		return
	}
	for _, id := range request.IDs {
		if !validToken(id, 128) {
			httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "every id must be a plain identifier")
			return
		}
	}
	removed, err := s.store.Ack(r.Context(), request.UserID, request.IDs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, ackResponse{Removed: removed})
}

type rebuildRequest struct {
	UserID string        `json:"user_id"`
	Events []store.Event `json:"events"`
}

type rebuildResponse struct {
	Version int64 `json:"version"`
	Count   int   `json:"count"`
}

// rebuild restores a list from the authority's outbox after the projection was
// lost. It is idempotent by construction: it replaces, never appends.
func (s *Server) rebuild(w http.ResponseWriter, r *http.Request, body []byte) {
	var request rebuildRequest
	if !decode(w, r, body, &request) {
		return
	}
	if message, ok := validUserID(request.UserID); !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", message)
		return
	}
	if len(request.Events) > 0 && int64(len(request.Events)) > s.cfg.InboxMaxEvents {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "too many events to rebuild")
		return
	}
	for _, event := range request.Events {
		if strings.TrimSpace(event.ID) == "" || !validToken(event.ID, 128) {
			httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "every rebuilt event needs an id")
			return
		}
	}
	version, err := s.store.Rebuild(r.Context(), request.UserID, request.Events, s.cfg.InboxTTL, s.cfg.InboxMaxEvents)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, rebuildResponse{Version: version, Count: len(request.Events)})
}

func decode(w http.ResponseWriter, r *http.Request, body []byte, dst any) bool {
	if len(body) == 0 {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "a JSON body is required")
		return false
	}
	r.Body = http.NoBody
	if err := json.Unmarshal(body, dst); err != nil {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "the body is not valid JSON")
		return false
	}
	return true
}

func validUserID(value string) (string, bool) {
	if strings.TrimSpace(value) == "" {
		return "user_id is required", false
	}
	if !validToken(value, 128) {
		return "user_id must be a plain identifier", false
	}
	return "", true
}

// validToken accepts the shapes ids take in practice (uuid, base64url, digits,
// hyphens) and refuses anything that would change a Redis key's arity: spaces,
// colons and braces are not the only dangerous ones once a key is a prefix of
// another.
func validToken(value string, limit int) bool {
	if value == "" || len(value) > limit {
		return false
	}
	for _, ch := range value {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
		case ch == '-', ch == '_', ch == '.', ch == '@', ch == '+', ch == '/', ch == '=':
		default:
			return false
		}
	}
	return true
}

func clampDuration(value, low, high time.Duration) time.Duration {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}
