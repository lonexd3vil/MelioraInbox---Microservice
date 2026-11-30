// Package api wires the Inbox service's HTTP surface.
//
// Two kinds of route exist:
//
//   - /healthz and /readyz are public and reveal nothing but liveness.
//   - everything under /internal is signed. There is no user-facing route:
//     desktops reach the inbox through Meliora Edge, and the authority is the
//     only writer.
package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/lonexd3vil/meliora-inbox/internal/auth"
	"github.com/lonexd3vil/meliora-inbox/internal/config"
	"github.com/lonexd3vil/meliora-inbox/internal/httpx"
	"github.com/lonexd3vil/meliora-inbox/internal/store"
)

// Server holds the service's dependencies.
type Server struct {
	cfg     config.Config
	store   store.Store
	log     *slog.Logger
	verify  *auth.Verifier
	version string
	started time.Time
}

// New builds the HTTP handler.
func New(cfg config.Config, st store.Store, log *slog.Logger, version string) http.Handler {
	server := &Server{
		cfg:     cfg,
		store:   st,
		log:     log,
		verify:  auth.New(cfg.Secrets, cfg.SignatureSkew),
		version: version,
		started: time.Now().UTC(),
	}
	server.verify.AllowBearer = cfg.AllowBearer
	return server.routes()
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)

	mux.Handle("POST /internal/push", s.guard(s.push))
	mux.Handle("POST /internal/read", s.guard(s.read))
	mux.Handle("POST /internal/ack", s.guard(s.ack))
	mux.Handle("POST /internal/rebuild", s.guard(s.rebuild))
	mux.Handle("POST /internal/counters", s.guard(s.counter))
	mux.Handle("POST /internal/idempotency", s.guard(s.idempotency))

	mux.Handle("PUT /internal/endpoints/{id}", s.guard(s.setEndpoint))
	mux.Handle("GET /internal/endpoints/{id}", s.guard(s.getEndpoint))
	mux.Handle("DELETE /internal/endpoints/{id}", s.guard(s.deleteEndpoint))

	var handler http.Handler = mux
	handler = httpx.Timeout(20*time.Second, handler)
	handler = httpx.AccessLog(s.log, handler)
	handler = httpx.Recover(s.log, handler)
	handler = httpx.WithRequestID(handler)
	return handler
}

// signedHandler is a handler that has already had its body read and its
// signature verified. The body is handed over because the signature covers it
// and rereading a stream twice is how request bodies disappear.
type signedHandler func(w http.ResponseWriter, r *http.Request, body []byte)

func (s *Server) guard(next signedHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, s.cfg.MaxBodyBytes+1))
		if err != nil {
			httpx.WriteError(w, r, http.StatusBadRequest, "bad_request", "the request body could not be read")
			return
		}
		if int64(len(body)) > s.cfg.MaxBodyBytes {
			httpx.WriteError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large",
				"the request body is larger than this service accepts")
			return
		}
		if err := s.verify.Verify(r, body); err != nil {
			s.log.Warn("rejected an unsigned call", "path", r.URL.Path,
				"request_id", httpx.RequestIDFrom(r.Context()), "error", err)
			httpx.WriteError(w, r, http.StatusUnauthorized, "unauthorized",
				"signed internal requests only")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next(w, r, body)
	})
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"service":        "meliora-inbox",
		"version":        s.version,
		"env":            s.cfg.Env,
		"backend":        s.cfg.Backend,
		"uptime_seconds": int(time.Since(s.started).Seconds()),
	})
}

// ready checks the store. /healthz stays green when Redis is down so an
// orchestrator does not kill a process that is merely unlucky right now; /readyz
// answers the question a load balancer actually asks.
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.Error("store is not ready", "error", err)
		httpx.JSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "unready",
			"service": "meliora-inbox",
			"error":   "the store is unreachable",
		})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status":  "ready",
		"service": "meliora-inbox",
	})
}

// errStatus maps a store error to an HTTP answer without leaking a Redis
// command trace to the caller.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		httpx.WriteError(w, r, http.StatusNotFound, "not_found", "no such record")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		httpx.WriteError(w, r, http.StatusGatewayTimeout, "timeout", "the store took too long")
		return
	}
	s.log.Error("store failure", "error", err, "path", r.URL.Path,
		"request_id", httpx.RequestIDFrom(r.Context()))
	httpx.WriteError(w, r, http.StatusBadGateway, "store_failure",
		"the inbox store could not answer")
}
