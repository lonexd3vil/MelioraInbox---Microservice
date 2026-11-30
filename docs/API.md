# Inbox API

Base URL in production: `https://inbox.<your-domain>` (private, signed).

Every response is `application/json; charset=utf-8`. Errors use the same
envelope as the Go backend, and clients branch on `code`, never on `message`:

```json
{ "error": { "code": "unauthorized", "message": "signed internal requests only", "request_id": "…" } }
```

`X-Request-Id` is accepted (up to 128 characters) and always returned.

## Authentication

Every `/internal/*` route requires three things:

| Header | Value |
| --- | --- |
| `X-Meliora-Timestamp` | unix seconds |
| `X-Meliora-Signature` | hex HMAC-SHA256 of the canonical string |
| `Content-Type` | `application/json` |

Canonical string:

```
<unix seconds>\n<METHOD>\n<request-uri>\n<sha256 hex of the raw body>
```

`request-uri` is the path *and* query, exactly as sent (`/internal/read?limit=5`).
The timestamp must be within `INBOX_SIGNATURE_SKEW` (default 5 minutes) of the
server's clock, in either direction, or the call is refused as `unauthorized`.

Failures: `401 unauthorized` for a missing, stale or wrong signature. There is no
distinction in the response — but the server logs which one it was.

## Public

### `GET /healthz`

Process liveness, no dependency check.

```json
{ "status": "ok", "service": "meliora-inbox", "version": "v1.0.0", "env": "production",
  "backend": "upstash", "uptime_seconds": 412 }
```

### `GET /readyz`

`200 {"status":"ready"}` when Redis answers `PING`; `503 {"status":"unready",…}`
when it does not. This is the check a load balancer should use.

## Events

### `POST /internal/push`

```json
{
  "user_id": "8b1c…",
  "event": {
    "id": "0f6a…",
    "kind": "plan_changed",
    "revision": "0f6a…",
    "payload": { "plan_code": "pro" },
    "created_at": "2026-11-29T20:00:00Z"
  },
  "ttl_seconds": 604800,
  "max_events": 500
}
```

- `user_id`, `event.id`, `event.kind` are required. `event.payload` must be valid
  JSON and at most 64 KiB. `created_at` defaults to now.
- `ttl_seconds` is clamped to 1 minute … 30 days; `max_events` is clamped to the
  configured ceiling.
- The event goes to the head of the list. A repeated `event.id` is not stored
  twice and does not advance the version.

`200`:

```json
{ "stored": true, "version": 42 }
```

`stored: false` means this exact event id was already present — not an error, and
safe for the authority to treat as success.

### `POST /internal/read`

```json
{ "user_id": "8b1c…", "limit": 20 }
```

`limit` defaults to `INBOX_READ_LIMIT` and is capped at `INBOX_READ_LIMIT_MAX`.

`200`:

```json
{
  "events": [
    { "id": "0f6a…", "kind": "plan_changed", "revision": "0f6a…",
      "payload": { "plan_code": "pro" }, "created_at": "2026-11-29T20:00:00Z" }
  ],
  "version": 42
}
```

`events` is always an array (empty, never `null`), newest first. `version` is the
list generation: a reader that stored an earlier version and sees the same one
can tell nothing has changed.

### `POST /internal/ack`

```json
{ "user_id": "8b1c…", "ids": ["0f6a…", "12ab…"] }
```

At most 100 ids per call, each a plain identifier. Acknowledging the same id
twice is not an error.

`200`: `{ "removed": 2 }` — the number actually present and removed.

### `POST /internal/rebuild`

```json
{
  "user_id": "8b1c…",
  "events": [ { "id": "newer…", "kind": "notice" }, { "id": "older…", "kind": "notice" } ]
}
```

`events` is newest-first, the order `read` returns. The list is replaced, not
appended; at most `INBOX_MAX_EVENTS` entries are kept. Use this when a list is
missing or a version looks wrong, and the authority still has the outbox rows.

`200`: `{ "version": 7, "count": 2 }`

## Counters

### `POST /internal/counters`

```json
{ "key": "rate:user:8b1c:minute", "delta": 1, "window_seconds": 60, "limit": 120 }
```

- `delta` defaults to 1 and must be positive.
- `window_seconds` defaults to 60, clamped to 1 second … 7 days.
- The expiry is set on the first increment only, so the window is fixed. The
  remaining time is returned, never extended by traffic.
- `limit: 0` means "count only" — the response is still useful for quota
  ledgers.

`200`:

```json
{ "used": 61, "limit": 120, "remaining": 59, "allowed": true,
  "reset_ms": 23400, "window_seconds": 60 }
```

`allowed` is `used <= limit`; with `limit: 0` it is always `true`. This endpoint
is a counter, not a policy: the caller decides whether to reject.

## Idempotency

### `POST /internal/idempotency`

```json
{ "key": "mirror:event:0f6a…", "ttl_seconds": 604800 }
```

`200`: `{ "claimed": true }` for exactly one caller; every later call within the
TTL gets `false`. The key is namespaced, so it cannot collide with inbox keys.

## Endpoint map

### `PUT /internal/endpoints/{endpoint_id}`

```json
{ "user_id": "8b1c…", "ttl_seconds": 604800 }
```

Maps a device endpoint to its account. `ttl_seconds` defaults to
`INBOX_ENDPOINT_TTL` and is refreshed by every registration heartbeat.

### `GET /internal/endpoints/{endpoint_id}`

`200`: `{ "endpoint_id": "…", "user_id": "…" }`, or
`404 {"error":{"code":"not_found",…}}` after the TTL or a revoke.

### `DELETE /internal/endpoints/{endpoint_id}`

`200`: `{ "deleted": "…" }`. Idempotent — deleting a missing endpoint succeeds.

## Limits

| Limit | Value |
| --- | --- |
| Request body | `INBOX_MAX_BODY_BYTES` (1 MiB) |
| Event payload | 64 KiB |
| Ids per ack | 100 |
| Events per rebuild | `INBOX_MAX_EVENTS` (500) |
| List length | `INBOX_MAX_EVENTS` (500) |
| Event TTL | 7 days (configurable, max 30 days) |
| Request timeout | 20 s |
