// Package httpx is the HTTP plumbing every Meliora microservice shares: the
// same error envelope the Go backend returns, request ids, panic recovery and
// an access log. Keeping the shape identical is what lets one client read all
// of them.
package httpx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// RequestIDHeader is both accepted and returned.
const RequestIDHeader = "X-Request-Id"

type requestIDKey struct{}

// ErrorBody is the payload inside the envelope.
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

// ErrorEnvelope is the single error shape used by every endpoint, identical to
// the Go backend's so clients branch on `code`, never on the sentence.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

// JSON writes a JSON response.
func JSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		// The status line is already sent; there is nothing left to correct.
		return
	}
}

// WriteError renders the shared envelope.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	JSON(w, status, ErrorEnvelope{Error: ErrorBody{
		Code:      code,
		Message:   message,
		RequestID: RequestIDFrom(r.Context()),
	}})
}

// Decode reads a bounded JSON body. It answers the error itself and reports
// false so the caller returns immediately.
func Decode(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	if r.Body == nil {
		WriteError(w, r, http.StatusBadRequest, "bad_request", "a JSON body is required")
		return false
	}
	if limit > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	// Unknown fields are allowed on purpose: the authority may deploy a
	// field before this service is redeployed, and refusing it would turn a
	// rolling deploy into an outage.
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxErr):
			WriteError(w, r, http.StatusRequestEntityTooLarge, "payload_too_large",
				"the request body is larger than this service accepts")
		case errors.Is(err, io.EOF):
			WriteError(w, r, http.StatusBadRequest, "bad_request", "a JSON body is required")
		default:
			WriteError(w, r, http.StatusBadRequest, "bad_request", "the body is not valid JSON: "+err.Error())
		}
		return false
	}
	// A second JSON value in one body is almost always a client bug; refusing
	// it keeps "what did I send" unambiguous.
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		WriteError(w, r, http.StatusBadRequest, "bad_request", "the body must contain exactly one JSON object")
		return false
	}
	return true
}

// WithRequestID assigns or forwards a request id.
func WithRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get(RequestIDHeader))
		if id == "" || len(id) > 128 {
			id = newID()
		}
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// RequestIDFrom reads the id assigned by RequestID.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func newID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(buf)
}

// Recover turns a panic into a 500 with the shared envelope and logs the stack
// once. A microservice that dies on one request takes every install's pull
// down with it.
func Recover(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error("panic recovered", "panic", recovered, "path", r.URL.Path,
					"request_id", RequestIDFrom(r.Context()))
				WriteError(w, r, http.StatusInternalServerError, "internal",
					"the service failed while handling the request")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// AccessLog records one line per request with the fields that diagnose a
// problem: status, duration and request id.
func AccessLog(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		log.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", recorder.status,
			"bytes", recorder.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", RequestIDFrom(r.Context()),
		)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusRecorder) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	n, err := s.ResponseWriter.Write(p)
	s.bytes += n
	return n, err
}

// Timeout bounds a whole request. A hung upstream is a slow pull on every
// desktop that talks to this service.
func Timeout(d time.Duration, next http.Handler) http.Handler {
	return http.TimeoutHandler(next, d, `{"error":{"code":"timeout","message":"the request took too long"}}`)
}
