package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/lonexd3vil/meliora-inbox/internal/api"
	"github.com/lonexd3vil/meliora-inbox/internal/auth"
	"github.com/lonexd3vil/meliora-inbox/internal/config"
	"github.com/lonexd3vil/meliora-inbox/internal/store"
)

const testSecret = "test-secret-not-for-production"

func newServer(t *testing.T) http.Handler {
	t.Helper()
	cfg := config.Config{
		Env:              "development",
		Backend:          config.BackendMemory,
		Secrets:          []string{testSecret},
		SignatureSkew:    time.Minute,
		InboxTTL:         time.Hour,
		InboxMaxEvents:   5,
		EndpointTTL:      time.Hour,
		MaxBodyBytes:     1 << 20,
		ReadLimitDefault: 20,
		ReadLimitMax:     100,
		LogLevel:         "error",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return api.New(cfg, store.NewMemory(), logger, "test")
}

func call(t *testing.T, h http.Handler, method, uri string, payload any) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	request := httptest.NewRequest(method, "http://inbox.local"+uri, bytes.NewReader(body))
	now := time.Now()
	request.Header.Set(auth.TimestampHeader, strconv.FormatInt(now.Unix(), 10))
	request.Header.Set(auth.SignatureHeader, auth.Sign(testSecret, now, method, uri, body))
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.Bytes()
}

func decodeInto[T any](t *testing.T, status int, body []byte, want int) T {
	t.Helper()
	if status != want {
		t.Fatalf("status %d, want %d: %s", status, want, body)
	}
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return out
}

type pushResult struct {
	Stored  bool  `json:"stored"`
	Version int64 `json:"version"`
}

type readResult struct {
	Events  []store.Event `json:"events"`
	Version int64         `json:"version"`
}

func pushEvent(t *testing.T, h http.Handler, userID, id, kind string) pushResult {
	t.Helper()
	status, body := call(t, h, "POST", "/internal/push", map[string]any{
		"user_id": userID,
		"event": map[string]any{
			"id":      id,
			"kind":    kind,
			"payload": map[string]string{"title": "hello"},
		},
	})
	return decodeInto[pushResult](t, status, body, http.StatusOK)
}

func readInbox(t *testing.T, h http.Handler, userID string) readResult {
	t.Helper()
	status, body := call(t, h, "POST", "/internal/read", map[string]any{"user_id": userID})
	return decodeInto[readResult](t, status, body, http.StatusOK)
}

func TestPushReadAckRoundTrip(t *testing.T) {
	h := newServer(t)

	first := pushEvent(t, h, "user-a", "e1", "notice")
	if !first.Stored || first.Version != 1 {
		t.Fatalf("first push: %+v", first)
	}
	second := pushEvent(t, h, "user-a", "e2", "plan_changed")
	if second.Version != 2 {
		t.Fatalf("second push did not advance the version: %+v", second)
	}

	inbox := readInbox(t, h, "user-a")
	if len(inbox.Events) != 2 {
		t.Fatalf("want 2 events, got %d", len(inbox.Events))
	}
	if inbox.Events[0].ID != "e2" {
		t.Fatalf("events are not newest-first: %s first", inbox.Events[0].ID)
	}
	if inbox.Version != 2 {
		t.Fatalf("version %d, want 2", inbox.Version)
	}

	status, body := call(t, h, "POST", "/internal/ack", map[string]any{
		"user_id": "user-a",
		"ids":     []string{"e2"},
	})
	ack := decodeInto[map[string]int](t, status, body, http.StatusOK)
	if ack["removed"] != 1 {
		t.Fatalf("removed %d, want 1", ack["removed"])
	}
	after := readInbox(t, h, "user-a")
	if len(after.Events) != 1 || after.Events[0].ID != "e1" {
		t.Fatalf("after ack: %+v", after.Events)
	}
}

func TestDuplicatePushIsIdempotent(t *testing.T) {
	h := newServer(t)
	pushEvent(t, h, "user-b", "same-id", "notice")
	again := pushEvent(t, h, "user-b", "same-id", "notice")
	if again.Stored {
		t.Fatal("a repeated event id was stored twice")
	}
	if again.Version != 1 {
		t.Fatalf("a duplicate advanced the version to %d", again.Version)
	}
	if inbox := readInbox(t, h, "user-b"); len(inbox.Events) != 1 {
		t.Fatalf("want one event, got %d", len(inbox.Events))
	}
}

func TestListsAreSeparatePerUser(t *testing.T) {
	h := newServer(t)
	pushEvent(t, h, "user-c", "c1", "notice")
	if inbox := readInbox(t, h, "user-d"); len(inbox.Events) != 0 {
		t.Fatalf("another user's inbox leaked %d events", len(inbox.Events))
	}
}

func TestRebuildReplacesTheList(t *testing.T) {
	h := newServer(t)
	pushEvent(t, h, "user-e", "old", "notice")

	status, body := call(t, h, "POST", "/internal/rebuild", map[string]any{
		"user_id": "user-e",
		"events": []map[string]any{
			{"id": "n1", "kind": "notice", "created_at": "2026-01-02T00:00:00Z"},
			{"id": "n0", "kind": "notice", "created_at": "2026-01-01T00:00:00Z"},
		},
	})
	rebuilt := decodeInto[map[string]any](t, status, body, http.StatusOK)
	if rebuilt["count"].(float64) != 2 {
		t.Fatalf("rebuilt count: %v", rebuilt["count"])
	}

	inbox := readInbox(t, h, "user-e")
	if len(inbox.Events) != 2 || inbox.Events[0].ID != "n1" || inbox.Events[1].ID != "n0" {
		t.Fatalf("rebuild did not preserve order: %+v", inbox.Events)
	}
}

func TestMaxEventsTrimsTheOldest(t *testing.T) {
	h := newServer(t)
	for i := 0; i < 8; i++ {
		pushEvent(t, h, "user-f", "id-"+strconv.Itoa(i), "notice")
	}
	inbox := readInbox(t, h, "user-f")
	if len(inbox.Events) != 5 {
		t.Fatalf("want the configured maximum of 5, got %d", len(inbox.Events))
	}
	if inbox.Events[0].ID != "id-7" {
		t.Fatalf("newest event is %s", inbox.Events[0].ID)
	}
}

func TestUnsignedCallIsRefused(t *testing.T) {
	h := newServer(t)
	request := httptest.NewRequest("POST", "http://inbox.local/internal/read", bytes.NewReader([]byte(`{"user_id":"u"}`)))
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", recorder.Code)
	}
	if !bytes.Contains(recorder.Body.Bytes(), []byte(`"code":"unauthorized"`)) {
		t.Fatalf("unexpected envelope: %s", recorder.Body.String())
	}
}

func TestCounterWindowAndLimit(t *testing.T) {
	h := newServer(t)
	payload := map[string]any{"key": "rate:user:minute", "window_seconds": 60, "limit": 2}

	status, body := call(t, h, "POST", "/internal/counters", payload)
	first := decodeInto[map[string]any](t, status, body, http.StatusOK)
	if first["used"].(float64) != 1 || first["remaining"].(float64) != 1 || first["allowed"] != true {
		t.Fatalf("first counter: %+v", first)
	}
	status, body = call(t, h, "POST", "/internal/counters", payload)
	second := decodeInto[map[string]any](t, status, body, http.StatusOK)
	if second["used"].(float64) != 2 || second["remaining"].(float64) != 0 {
		t.Fatalf("second counter: %+v", second)
	}
	status, body = call(t, h, "POST", "/internal/counters", payload)
	third := decodeInto[map[string]any](t, status, body, http.StatusOK)
	if third["allowed"] != false {
		t.Fatalf("the limit did not deny the third call: %+v", third)
	}
	if third["reset_ms"].(float64) <= 0 {
		t.Fatalf("no window remaining: %+v", third)
	}
}

func TestIdempotencyClaimIsSingleUse(t *testing.T) {
	h := newServer(t)
	status, body := call(t, h, "POST", "/internal/idempotency",
		map[string]any{"key": "mirror:event-1"})
	first := decodeInto[map[string]bool](t, status, body, http.StatusOK)
	if !first["claimed"] {
		t.Fatal("the first claim was refused")
	}
	status, body = call(t, h, "POST", "/internal/idempotency",
		map[string]any{"key": "mirror:event-1"})
	second := decodeInto[map[string]bool](t, status, body, http.StatusOK)
	if second["claimed"] {
		t.Fatal("the same key was claimed twice")
	}
}

func TestEndpointMap(t *testing.T) {
	h := newServer(t)
	status, body := call(t, h, "PUT", "/internal/endpoints/device-1",
		map[string]any{"user_id": "user-g"})
	decodeInto[map[string]any](t, status, body, http.StatusOK)

	status, body = call(t, h, "GET", "/internal/endpoints/device-1", map[string]any{})
	endpoint := decodeInto[map[string]string](t, status, body, http.StatusOK)
	if endpoint["user_id"] != "user-g" {
		t.Fatalf("resolved %q", endpoint["user_id"])
	}

	status, body = call(t, h, "DELETE", "/internal/endpoints/device-1", map[string]any{})
	decodeInto[map[string]any](t, status, body, http.StatusOK)

	status, body = call(t, h, "GET", "/internal/endpoints/device-1", map[string]any{})
	decodeInto[map[string]any](t, status, body, http.StatusNotFound)
}

func TestValidationRefusesBadInput(t *testing.T) {
	h := newServer(t)
	status, body := call(t, h, "POST", "/internal/push", map[string]any{
		"user_id": "user h",
		"event":   map[string]any{"id": "x", "kind": "notice"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", status, body)
	}

	status, body = call(t, h, "POST", "/internal/ack", map[string]any{
		"user_id": "user-h",
		"ids":     []string{"a b"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", status, body)
	}
}
