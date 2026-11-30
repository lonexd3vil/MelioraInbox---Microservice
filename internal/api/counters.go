package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/lonexd3vil/meliora-inbox/internal/httpx"
	"github.com/lonexd3vil/meliora-inbox/internal/store"
)

const (
	minWindow = time.Second
	maxWindow = 7 * 24 * time.Hour
)

// counterRequest is one fixed-window counter. Quota reservations send the
// amount they are about to spend; rate limits send delta 1. They are the same
// operation, so they are the same endpoint: one thing to test, one thing to get
// wrong.
type counterRequest struct {
	// Key names the counter ("quota:user:2026-11", "rate:ip:1.2.3.4:minute").
	// The service namespaces it, so callers cannot collide with inbox keys.
	Key           string `json:"key"`
	Delta         int64  `json:"delta"`
	WindowSeconds int    `json:"window_seconds"`
	// Limit of 0 means "count only"; the caller decides what to do with the
	// number.
	Limit int64 `json:"limit"`
}

type counterResponse struct {
	Used       int64 `json:"used"`
	Limit      int64 `json:"limit"`
	Remaining  int64 `json:"remaining"`
	Allowed    bool  `json:"allowed"`
	ResetMS    int64 `json:"reset_ms"`
	WindowSecs int   `json:"window_seconds"`
}

func (s *Server) counter(w http.ResponseWriter, r *http.Request, body []byte) {
	var request counterRequest
	if !decode(w, r, body, &request) {
		return
	}
	if !validCounterKey(request.Key) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request",
			"key is required and may contain letters, digits and : _ - . / @")
		return
	}
	if request.Delta == 0 {
		request.Delta = 1
	}
	if request.Delta < 0 {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "delta must be positive")
		return
	}
	window := time.Duration(request.WindowSeconds) * time.Second
	if window <= 0 {
		window = time.Minute
	}
	window = clampDuration(window, minWindow, maxWindow)
	if request.Limit < 0 {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "limit must be zero or positive")
		return
	}

	used, remaining, err := s.store.Increment(r.Context(), "ctr:"+request.Key, request.Delta, window)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	response := counterResponse{
		Used:       used,
		Limit:      request.Limit,
		ResetMS:    remaining.Milliseconds(),
		WindowSecs: int(window.Seconds()),
		Allowed:    true,
	}
	if request.Limit > 0 {
		response.Remaining = request.Limit - used
		if response.Remaining < 0 {
			response.Remaining = 0
		}
		response.Allowed = used <= request.Limit
	}
	httpx.JSON(w, http.StatusOK, response)
}

// idempotency gives a caller a single-holder lease for one operation. The
// authority uses it to make "mirror this outbox row" safe to retry.
type idempotencyRequest struct {
	Key        string `json:"key"`
	TTLSeconds int    `json:"ttl_seconds"`
}

type idempotencyResponse struct {
	Claimed bool `json:"claimed"`
}

func (s *Server) idempotency(w http.ResponseWriter, r *http.Request, body []byte) {
	var request idempotencyRequest
	if !decode(w, r, body, &request) {
		return
	}
	if !validCounterKey(request.Key) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "key is required")
		return
	}
	ttl := s.cfg.InboxTTL
	if request.TTLSeconds > 0 {
		ttl = clampDuration(time.Duration(request.TTLSeconds)*time.Second, time.Minute, maxTTL)
	}
	claimed, err := s.store.Claim(r.Context(), "idem:"+request.Key, ttl)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, idempotencyResponse{Claimed: claimed})
}

type endpointRequest struct {
	UserID     string `json:"user_id"`
	TTLSeconds int    `json:"ttl_seconds"`
}

type endpointResponse struct {
	EndpointID string `json:"endpoint_id"`
	UserID     string `json:"user_id"`
}

// setEndpoint records which user owns a device endpoint. The edge resolves a
// device token to this map instead of trusting a user id it was handed.
func (s *Server) setEndpoint(w http.ResponseWriter, r *http.Request, body []byte) {
	endpointID := strings.TrimSpace(r.PathValue("id"))
	if !validToken(endpointID, 128) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "endpoint id is required")
		return
	}
	var request endpointRequest
	if !decode(w, r, body, &request) {
		return
	}
	if message, ok := validUserID(request.UserID); !ok {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", message)
		return
	}
	ttl := s.cfg.EndpointTTL
	if request.TTLSeconds > 0 {
		ttl = clampDuration(time.Duration(request.TTLSeconds)*time.Second, time.Minute, maxTTL)
	}
	if err := s.store.SetEndpoint(r.Context(), endpointID, request.UserID, ttl); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, endpointResponse{EndpointID: endpointID, UserID: request.UserID})
}

func (s *Server) getEndpoint(w http.ResponseWriter, r *http.Request, _ []byte) {
	endpointID := strings.TrimSpace(r.PathValue("id"))
	if !validToken(endpointID, 128) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "endpoint id is required")
		return
	}
	userID, err := s.store.EndpointUser(r.Context(), endpointID)
	if err != nil {
		if err == store.ErrNotFound {
			httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no such endpoint")
			return
		}
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, endpointResponse{EndpointID: endpointID, UserID: userID})
}

func (s *Server) deleteEndpoint(w http.ResponseWriter, r *http.Request, _ []byte) {
	endpointID := strings.TrimSpace(r.PathValue("id"))
	if !validToken(endpointID, 128) {
		httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "endpoint id is required")
		return
	}
	if err := s.store.DeleteEndpoint(r.Context(), endpointID); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"deleted": endpointID})
}

func validCounterKey(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 200 {
		return false
	}
	for _, ch := range value {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
		case ch == ':', ch == '_', ch == '-', ch == '.', ch == '/', ch == '@':
		default:
			return false
		}
	}
	return true
}
