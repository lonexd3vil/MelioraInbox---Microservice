package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Redis is the production store: Upstash's REST API, which is an ordinary
// Redis command set over HTTPS. Using REST instead of RESP keeps the binary
// dependency-free and works from Cloud Run, where a long-lived TCP pool to a
// free-tier Redis is the thing that breaks first.
//
// A `rediss://` endpoint works too — with a Redis client, not with this file.
// The README shows the two-line change for that path; it is deliberately not
// half-implemented here.
type Redis struct {
	base   string
	token  string
	prefix string
	client *http.Client
}

// NewRedis builds the Upstash-backed store.
func NewRedis(base, token, prefix string) *Redis {
	return &Redis{
		base:   strings.TrimRight(base, "/"),
		token:  token,
		prefix: prefix,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

// incrScript adds delta and sets the expiry exactly once. A plain INCR followed
// by EXPIRE counts as two commands and can leave a key with no expiry if the
// second one is lost; the script is also what makes the window fixed rather
// than sliding.
const incrScript = `local v = redis.call('INCRBY', KEYS[1], ARGV[1])
if tonumber(v) == tonumber(ARGV[1]) then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
local p = redis.call('PTTL', KEYS[1])
return {v, p}`

// Ping sends PING.
func (r *Redis) Ping(ctx context.Context) error {
	raw, err := r.do(ctx, "PING")
	if err != nil {
		return err
	}
	var answer string
	if err := json.Unmarshal(raw, &answer); err != nil || answer != "PONG" {
		return fmt.Errorf("redis answered %s", strings.TrimSpace(string(raw)))
	}
	return nil
}

// Push stores an event once and returns the list version.
func (r *Redis) Push(ctx context.Context, userID string, event Event, ttl time.Duration, maxEvents int64) (bool, int64, error) {
	ms := ttl.Milliseconds()
	seen := r.key("inbox:seen", userID, event.ID)
	claimed, err := r.do(ctx, "SET", seen, "1", "NX", "PX", strconv.FormatInt(ms, 10))
	if err != nil {
		return false, 0, err
	}
	if isNil(claimed) {
		version, _ := r.version(ctx, userID)
		return false, version, nil
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return false, 0, err
	}
	results, err := r.doMany(ctx,
		[]any{"SET", r.key("inbox:ev", userID, event.ID), string(encoded), "PX", strconv.FormatInt(ms, 10)},
		[]any{"LPUSH", r.key("inbox", userID), event.ID},
		[]any{"LTRIM", r.key("inbox", userID), "0", strconv.FormatInt(maxEvents-1, 10)},
		[]any{"PEXPIRE", r.key("inbox", userID), strconv.FormatInt(ms, 10)},
		[]any{"INCR", r.key("inbox:ver", userID)},
	)
	if err != nil {
		return false, 0, err
	}
	version := asInt(results[4])
	return true, version, nil
}

// Read returns the newest events with the list version.
func (r *Redis) Read(ctx context.Context, userID string, limit int) ([]Event, int64, error) {
	results, err := r.doMany(ctx,
		[]any{"LRANGE", r.key("inbox", userID), "0", strconv.Itoa(limit - 1)},
		[]any{"GET", r.key("inbox:ver", userID)},
	)
	if err != nil {
		return nil, 0, err
	}
	ids := asStrings(results[0])
	version := asInt(results[1])
	if len(ids) == 0 {
		return []Event{}, version, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, "MGET")
	for _, id := range ids {
		args = append(args, r.key("inbox:ev", userID, id))
	}
	values, err := r.do(ctx, args...)
	if err != nil {
		return nil, 0, err
	}
	raw := asStrings(values)
	out := make([]Event, 0, len(raw))
	for _, item := range raw {
		var event Event
		if err := json.Unmarshal([]byte(item), &event); err != nil {
			continue
		}
		out = append(out, event)
	}
	return out, version, nil
}

// Ack removes events by id.
func (r *Redis) Ack(ctx context.Context, userID string, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	cmds := make([][]any, 0, len(ids)*2)
	for _, id := range ids {
		cmds = append(cmds,
			[]any{"LREM", r.key("inbox", userID), "0", id},
			[]any{"DEL", r.key("inbox:ev", userID, id)},
		)
	}
	results, err := r.doMany(ctx, cmds...)
	if err != nil {
		return 0, err
	}
	removed := 0
	for i := 0; i < len(results); i += 2 {
		removed += int(asInt(results[i]))
	}
	return removed, nil
}

// Rebuild replaces a list from the authority's outbox.
func (r *Redis) Rebuild(ctx context.Context, userID string, events []Event, ttl time.Duration, maxEvents int64) (int64, error) {
	if int64(len(events)) > maxEvents {
		events = events[:maxEvents]
	}
	ms := ttl.Milliseconds()
	cmds := [][]any{
		{"DEL", r.key("inbox", userID)},
	}
	// events are newest-first, so they are pushed oldest-first to leave the
	// newest at the head of the list.
	for i := len(events) - 1; i >= 0; i-- {
		encoded, err := json.Marshal(events[i])
		if err != nil {
			return 0, err
		}
		cmds = append(cmds,
			[]any{"SET", r.key("inbox:ev", userID, events[i].ID), string(encoded), "PX", strconv.FormatInt(ms, 10)},
			[]any{"LPUSH", r.key("inbox", userID), events[i].ID},
		)
	}
	cmds = append(cmds,
		[]any{"PEXPIRE", r.key("inbox", userID), strconv.FormatInt(ms, 10)},
		[]any{"INCR", r.key("inbox:ver", userID)},
	)
	results, err := r.doMany(ctx, cmds...)
	if err != nil {
		return 0, err
	}
	return asInt(results[len(results)-1]), nil
}

// Increment runs the fixed-window counter script.
func (r *Redis) Increment(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, time.Duration, error) {
	raw, err := r.do(ctx, "EVAL", incrScript, "1", r.key(key),
		strconv.FormatInt(delta, 10), strconv.FormatInt(ttl.Milliseconds(), 10))
	if err != nil {
		return 0, 0, err
	}
	var pair []json.RawMessage
	if err := json.Unmarshal(raw, &pair); err != nil || len(pair) != 2 {
		return 0, 0, errors.New("the counter script returned an unexpected shape")
	}
	value := asInt(pair[0])
	ms := asInt(pair[1])
	if ms < 0 {
		ms = 0
	}
	return value, time.Duration(ms) * time.Millisecond, nil
}

// Claim takes a single-holder lease.
func (r *Redis) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	raw, err := r.do(ctx, "SET", r.key(key), "1", "NX", "PX",
		strconv.FormatInt(ttl.Milliseconds(), 10))
	if err != nil {
		return false, err
	}
	return !isNil(raw), nil
}

// SetEndpoint refreshes the endpoint→user map.
func (r *Redis) SetEndpoint(ctx context.Context, endpointID, userID string, ttl time.Duration) error {
	_, err := r.do(ctx, "SET", r.key("endpoint", endpointID), userID, "PX",
		strconv.FormatInt(ttl.Milliseconds(), 10))
	return err
}

// EndpointUser resolves the endpoint→user map.
func (r *Redis) EndpointUser(ctx context.Context, endpointID string) (string, error) {
	raw, err := r.do(ctx, "GET", r.key("endpoint", endpointID))
	if err != nil {
		return "", err
	}
	if isNil(raw) {
		return "", ErrNotFound
	}
	var userID string
	if err := json.Unmarshal(raw, &userID); err != nil {
		return "", err
	}
	return userID, nil
}

// DeleteEndpoint forgets an endpoint.
func (r *Redis) DeleteEndpoint(ctx context.Context, endpointID string) error {
	_, err := r.do(ctx, "DEL", r.key("endpoint", endpointID))
	return err
}

// Close releases the HTTP transport.
func (r *Redis) Close() error {
	r.client.CloseIdleConnections()
	return nil
}

func (r *Redis) version(ctx context.Context, userID string) (int64, error) {
	raw, err := r.do(ctx, "GET", r.key("inbox:ver", userID))
	if err != nil {
		return 0, err
	}
	return asInt(raw), nil
}

func (r *Redis) key(parts ...string) string {
	return r.prefix + strings.Join(parts, ":")
}

// do runs one command.
func (r *Redis) do(ctx context.Context, args ...any) (json.RawMessage, error) {
	results, err := r.doMany(ctx, args)
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// doMany runs a pipeline and returns one raw result per command.
func (r *Redis) doMany(ctx context.Context, commands ...[]any) ([]json.RawMessage, error) {
	if len(commands) == 0 {
		return nil, nil
	}
	payload := make([][]string, 0, len(commands))
	for _, command := range commands {
		encoded := make([]string, 0, len(command))
		for _, arg := range command {
			encoded = append(encoded, fmt.Sprint(arg))
		}
		payload = append(payload, encoded)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+"/pipeline", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+r.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("redis request failed: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("redis answered HTTP %d: %s", response.StatusCode,
			strings.TrimSpace(string(raw)))
	}
	var envelope []struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("redis returned an unreadable pipeline: %w", err)
	}
	if len(envelope) != len(commands) {
		return nil, fmt.Errorf("redis answered %d of %d commands", len(envelope), len(commands))
	}
	out := make([]json.RawMessage, 0, len(envelope))
	for i, item := range envelope {
		if item.Error != "" {
			return nil, fmt.Errorf("redis command %d failed: %s", i, item.Error)
		}
		out = append(out, item.Result)
	}
	return out, nil
}

func isNil(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

func asStrings(raw json.RawMessage) []string {
	var values []*string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == nil {
			continue
		}
		out = append(out, *value)
	}
	return out
}

func asInt(raw json.RawMessage) int64 {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0
	}
	if parsed, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return parsed
	}
	var number float64
	if err := json.Unmarshal(raw, &number); err == nil {
		return int64(number)
	}
	return 0
}
