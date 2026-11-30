// Package store holds the inbox projection: per-user event lists, the
// endpoint→user map, counters and idempotency keys.
//
// The interface is deliberately small and the semantics are documented on each
// method, because there are two implementations (Redis and an in-memory one for
// development) and they have to be interchangeable.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ErrNotFound is returned by lookups that name a key that is not there.
var ErrNotFound = errors.New("not found")

// Event is one queued notification, the same shape the authority returns from
// its authenticated pull. Payload is kept raw: this service never interprets a
// notification, it only stores and orders it.
type Event struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Revision  string          `json:"revision,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// Store is what the API needs. Every method is safe for concurrent use.
type Store interface {
	// Ping proves the store is reachable. /readyz uses it; /healthz does not,
	// so a load balancer can tell "process up" from "can serve".
	Ping(ctx context.Context) error

	// Push adds one event to a user's list, newest first, and returns the new
	// version. A repeated event id is not stored twice: stored is false and
	// the version is unchanged. That is what makes the authority's outbox
	// mirror safe to retry.
	Push(ctx context.Context, userID string, event Event, ttl time.Duration, maxEvents int64) (stored bool, version int64, err error)

	// Read returns up to limit events, newest first, with the list version. A
	// missing list is empty, not an error: no events is the normal state.
	Read(ctx context.Context, userID string, limit int) ([]Event, int64, error)

	// Ack removes events by id and reports how many were actually removed.
	// Removing twice is not an error.
	Ack(ctx context.Context, userID string, ids []string) (int, error)

	// Rebuild replaces a user's list from the authority's outbox after a cache
	// miss. events are newest-first, exactly as Read returns them.
	Rebuild(ctx context.Context, userID string, events []Event, ttl time.Duration, maxEvents int64) (version int64, err error)

	// Increment adds delta to a counter and returns the new value plus the
	// time until it expires. The expiry is set on first use, never extended,
	// so a fixed window cannot be pushed forward by traffic.
	Increment(ctx context.Context, key string, delta int64, ttl time.Duration) (value int64, remaining time.Duration, err error)

	// Claim takes a single-holder lease. It returns true only for the caller
	// that created it, and the key disappears after ttl. This is idempotency.
	Claim(ctx context.Context, key string, ttl time.Duration) (bool, error)

	// SetEndpoint maps a device endpoint id to its user so the edge can
	// resolve a device token's owner without asking the authority per pull.
	SetEndpoint(ctx context.Context, endpointID, userID string, ttl time.Duration) error

	// EndpointUser resolves that map.
	EndpointUser(ctx context.Context, endpointID string) (string, error)

	// DeleteEndpoint forgets a revoked endpoint.
	DeleteEndpoint(ctx context.Context, endpointID string) error

	// Close releases client resources.
	Close() error
}
