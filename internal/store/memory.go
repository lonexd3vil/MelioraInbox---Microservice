package store

import (
	"context"
	"sync"
	"time"
)

// Memory is the development and test store. It has the same semantics as
// Redis and no persistence: restarting the process loses every event, which is
// acceptable on a laptop and unacceptable in production. The README says so.
type Memory struct {
	mu       sync.Mutex
	lists    map[string]*memList
	events   map[string]memEvent
	values   map[string]memValue
	counters map[string]memCounter
	now      func() time.Time
}

type memList struct {
	items   []string // newest first
	expires time.Time
}

type memEvent struct {
	event   Event
	expires time.Time
}

type memValue struct {
	value   string
	expires time.Time
}

type memCounter struct {
	value   int64
	expires time.Time
}

// NewMemory builds an empty memory store.
func NewMemory() *Memory {
	return &Memory{
		lists:    make(map[string]*memList),
		events:   make(map[string]memEvent),
		values:   make(map[string]memValue),
		counters: make(map[string]memCounter),
		now:      time.Now,
	}
}

// Ping always succeeds.
func (m *Memory) Ping(context.Context) error { return nil }

// Push stores one event unless its id is already present.
func (m *Memory) Push(ctx context.Context, userID string, event Event, ttl time.Duration, maxEvents int64) (bool, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.prune(now)

	eventKey := "inbox:ev:" + userID + ":" + event.ID
	if _, exists := m.events[eventKey]; exists {
		return false, m.versionLocked(userID), nil
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = now
	}
	m.events[eventKey] = memEvent{event: event, expires: now.Add(ttl)}
	list := m.lists[userID]
	if list == nil {
		list = &memList{}
		m.lists[userID] = list
	}
	list.items = append([]string{event.ID}, list.items...)
	if int64(len(list.items)) > maxEvents {
		for _, dropped := range list.items[maxEvents:] {
			delete(m.events, "inbox:ev:"+userID+":"+dropped)
		}
		list.items = list.items[:maxEvents]
	}
	list.expires = now.Add(ttl)
	version := m.bumpVersionLocked(userID, ttl, now)
	return true, version, nil
}

// Read returns the newest events that have not expired.
func (m *Memory) Read(ctx context.Context, userID string, limit int) ([]Event, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.prune(now)
	list := m.lists[userID]
	out := make([]Event, 0, limit)
	if list != nil {
		for _, id := range list.items {
			if len(out) >= limit {
				break
			}
			stored, ok := m.events["inbox:ev:"+userID+":"+id]
			if !ok {
				continue
			}
			out = append(out, stored.event)
		}
	}
	return out, m.versionLocked(userID), nil
}

// Ack removes ids and reports how many were present.
func (m *Memory) Ack(ctx context.Context, userID string, ids []string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune(m.now())
	list := m.lists[userID]
	if list == nil {
		return 0, nil
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	kept := list.items[:0]
	removed := 0
	for _, id := range list.items {
		if wanted[id] {
			removed++
			continue
		}
		kept = append(kept, id)
	}
	list.items = kept
	for _, id := range ids {
		delete(m.events, "inbox:ev:"+userID+":"+id)
	}
	return removed, nil
}

// Rebuild replaces a list from the authority's outbox.
func (m *Memory) Rebuild(ctx context.Context, userID string, events []Event, ttl time.Duration, maxEvents int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.prune(now)
	if int64(len(events)) > maxEvents {
		events = events[:maxEvents]
	}
	list := &memList{expires: now.Add(ttl)}
	for _, event := range events {
		list.items = append(list.items, event.ID)
		m.events["inbox:ev:"+userID+":"+event.ID] = memEvent{event: event, expires: now.Add(ttl)}
	}
	m.lists[userID] = list
	return m.bumpVersionLocked(userID, ttl, now), nil
}

// Increment is a fixed-window counter.
func (m *Memory) Increment(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	counter, ok := m.counters[key]
	if !ok || !counter.expires.After(now) {
		counter = memCounter{value: 0, expires: now.Add(ttl)}
	}
	counter.value += delta
	m.counters[key] = counter
	return counter.value, counter.expires.Sub(now), nil
}

// Claim takes a lease that nobody else holds.
func (m *Memory) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if value, ok := m.values[key]; ok && value.expires.After(now) {
		return false, nil
	}
	m.values[key] = memValue{value: "1", expires: now.Add(ttl)}
	return true, nil
}

// SetEndpoint refreshes a device endpoint mapping.
func (m *Memory) SetEndpoint(ctx context.Context, endpointID, userID string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values["endpoint:"+endpointID] = memValue{value: userID, expires: m.now().Add(ttl)}
	return nil
}

// EndpointUser resolves a device endpoint mapping.
func (m *Memory) EndpointUser(ctx context.Context, endpointID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values["endpoint:"+endpointID]
	if !ok || !value.expires.After(m.now()) {
		return "", ErrNotFound
	}
	return value.value, nil
}

// DeleteEndpoint forgets a mapping.
func (m *Memory) DeleteEndpoint(ctx context.Context, endpointID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, "endpoint:"+endpointID)
	return nil
}

// Close does nothing.
func (m *Memory) Close() error { return nil }

// Now injects a clock for tests.
func (m *Memory) Now(fn func() time.Time) *Memory {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = fn
	return m
}

func (m *Memory) versionLocked(userID string) int64 {
	return m.counters["inbox:ver:"+userID].value
}

func (m *Memory) bumpVersionLocked(userID string, ttl time.Duration, now time.Time) int64 {
	counter := m.counters["inbox:ver:"+userID]
	counter.value++
	counter.expires = now.Add(ttl)
	m.counters["inbox:ver:"+userID] = counter
	return counter.value
}

// prune drops everything past its expiry. Lazy expiry keeps the methods free of
// a background goroutine, which a short-lived test binary would leak.
func (m *Memory) prune(now time.Time) {
	for key, value := range m.events {
		if !value.expires.After(now) {
			delete(m.events, key)
		}
	}
	for key, value := range m.values {
		if !value.expires.After(now) {
			delete(m.values, key)
		}
	}
	for key, value := range m.counters {
		if !value.expires.After(now) {
			delete(m.counters, key)
		}
	}
	for key, list := range m.lists {
		if !list.expires.After(now) {
			delete(m.lists, key)
		}
	}
}
