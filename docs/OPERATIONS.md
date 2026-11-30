# Inbox operations

## Key inventory

| Key | Type | TTL | Written by | Read by |
| --- | --- | --- | --- | --- |
| `inbox:<user>` | list of event ids, newest first | `INBOX_TTL` (7 d) | push, rebuild, ack | read |
| `inbox:ev:<user>:<id>` | JSON event | `INBOX_TTL` | push, rebuild | read |
| `inbox:ver:<user>` | counter | `INBOX_TTL` | push, rebuild | read, push |
| `inbox:seen:<user>:<id>` | `"1"` | `INBOX_TTL` | push | push |
| `endpoint:<id>` | user id | `INBOX_ENDPOINT_TTL` | `PUT /internal/endpoints` | edge, `GET` |
| `ctr:<key>` | counter | window | counters | counters |
| `idem:<key>` | `"1"` | request TTL | idempotency | idempotency |

`INBOX_KEY_PREFIX` is prepended to every one. Nothing in this service is a
durable record; the authority's `push_events` is.

## Command budget

One pull is: `LRANGE` (ids) + `GET` (version) + `MGET` (events) = 3 commands, plus
`LREM` + `DEL` per acknowledged event. With 10 events acked that is 23 commands,
not 2 — measure it, because the plan's per-command math is the quota that bites
first.

The free tier's tighter number is 10k commands/day. At the doc's ~78 pulls/day
per idle install and 2–4 commands per pull, that is roughly 30–60 installs
before the $0.20/100k tier is cheaper than the engineering time spent avoiding
it.

## Failure modes

| Symptom | Meaning | Action |
| --- | --- | --- |
| `/readyz` 503, `PING` fails | Redis unreachable, wrong URL or revoked token | check `UPSTASH_REDIS_REST_URL`/`_TOKEN`; the edge should be degrading to Cloud Run, verify a pull still works |
| `502 store_failure` in one region only | outbound egress or DNS | check the platform's egress; retry |
| `401 unauthorized` from the edge | clock skew or secret mismatch | compare `/healthz` time with the edge; rotate carefully (below) |
| Pulls return `events: []` for everyone | wrong `INBOX_KEY_PREFIX` after a deploy | compare keys in the Redis console; restore the previous prefix or migrate |
| Versions resetting to 1 | keys expired (TTL) or prefix changed | harmless for reads; the next event starts a new generation |
| Memory growing on the Redis side | `INBOX_MAX_EVENTS` too high for the tier | lower it; events beyond the cap are dropped from the projection, the outbox still has them |

## Rebuilding a projection

1. Stop mirroring for that user (the authority's dispatcher can be paused; a
   duplicate push is idempotent, so a pause is not strictly required).
2. Read the user's pending rows from `push_events` on the authority.
3. `POST /internal/rebuild` with the newest-first list.
4. Pull as the user; the events are there and the version advanced.

If the whole Redis database is lost: no action is required for correctness. Every
user's first pull sees an empty list; the edge's cache-miss path rebuilds from
the outbox on the next event, and anything missed is replayed by the authority's
authenticated pull.

## Secret rotation

1. Set `INBOX_SHARED_SECRET_PREVIOUS` to the current secret and deploy. Both
   values now verify.
2. Deploy the new `INBOX_SHARED_SECRET` to this service and every caller (edge,
   backend).
3. Remove `INBOX_SHARED_SECRET_PREVIOUS` and deploy again.

The service signs nothing, so step order only needs to protect verification.

## Scaling

| Lever | Effect |
| --- | --- |
| `--concurrency` | how many pulls one instance handles at once; these are short I/O waits, 80 is safe |
| `--max-instances` | caps cost and protects Upstash from a retry storm |
| `--min-instances 0` | correct: an idle install costs a cold start here, not a wake of the authority |

`INBOX_BACKEND=memory` is for a laptop only. It has no persistence and the
process warns loudly at boot.

## What to watch

- `http` log lines: `status`, `duration_ms`, `request_id`. A `502` cluster is a
  Redis problem, not a client one.
- `store failure` log lines carry the Redis error verbatim; nothing else logs a
  request body.
- Upstash's own command counter is the quota truth; this service cannot report
  it.
