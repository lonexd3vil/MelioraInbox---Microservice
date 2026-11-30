# Meliora Inbox

The per-user event projection that keeps an idle desktop's pull away from Cloud
Run. It holds the push inbox for each account in Upstash Redis, so the edge can
answer a pull in two commands instead of waking the Go backend.

```
Go 1.27 · no third-party dependencies · Upstash Redis REST (or in-memory)
```

It is **not** a user-facing API. Every route under `/internal` is HMAC-signed,
and the only callers are Meliora Edge and the Go backend on Cloud Run.

---

## What it is responsible for

| Owns | Key shape | Why it is here |
| --- | --- | --- |
| Per-user event lists, 7-day TTL | `inbox:<user>` + `inbox:ev:<user>:<id>` | the pull path; a list of ids plus one JSON value per event |
| List version | `inbox:ver:<user>` | lets a reader tell "nothing new" from "rebuild me" |
| Endpoint → user map | `endpoint:<id>` | the edge resolves a device token's owner without calling Cloud Run |
| Quota and rate counters | `ctr:<key>` | `INCRBY` + one fixed-window expiry, one command at the edge |
| Idempotency leases | `idem:<key>` | makes "mirror this outbox row" safe to retry |
| Seen-event dedupe | `inbox:seen:<user>:<id>` | the same event delivered twice is stored once |

**Not** its job: deciding who may read an inbox (that is the edge's device token
and the authority's session), storing the durable record (`push_events` in the
backend), or holding anything that cannot be rebuilt. Redis loss costs latency,
never data: the authority's outbox can rebuild every list through
`/internal/rebuild`.

## How it functions

1. The backend writes a push event to its `push_events` outbox (the durable
   record) and calls `POST /internal/push`. The event lands at the head of the
   user's list, the list is trimmed to `INBOX_MAX_EVENTS`, both keys get the
   7-day TTL and the version increments. A repeated event id is refused by the
   `inbox:seen` lease, so a retried mirror is not a duplicate notification.
2. A desktop pulls through Meliora Edge. The edge resolves the device to a user,
   calls `POST /internal/read` and returns `{"events": [...], "version": n}` —
   the same shape as the backend's authenticated pull.
3. The desktop acknowledges by id. `POST /internal/ack` removes the list entries
   and their event values, and reports how many were actually removed, so a
   lost acknowledgement replays rather than drops.
4. A missing or empty list is rebuilt from the outbox with
   `POST /internal/rebuild` (replace, never append).
5. Quotas and rate limits are one endpoint: `POST /internal/counters` with
   `{key, delta, window_seconds, limit}`. It runs `INCRBY` and sets the expiry
   only on the first increment (a Lua script), so the window is fixed and cannot
   be pushed forward by traffic.

Every endpoint, its body and its failure modes are in
[`docs/API.md`](docs/API.md).

## Quick start

```bash
cd "MelioraInbox [microservice]"
cp .env.example .env       # only needed for the Upstash path
INBOX_BACKEND=memory go run .    # http://localhost:8080
```

The memory backend needs no credentials. It loses events on restart — that is
what makes it right for a laptop and wrong for a deployment.

```bash
curl -s localhost:8080/healthz
curl -s localhost:8080/readyz
```

A signed call, the way the edge makes one:

```bash
SECRET=dev-secret
BODY='{"user_id":"user-1"}'
TS=$(date +%s)
SIG=$(printf '%s\nPOST\n/internal/read\n%s' "$TS" "$(printf '%s' "$BODY" | shasum -a 256 | cut -d' ' -f1)" \
  | openssl dgst -sha256 -hmac "$SECRET" -hex | sed 's/^.* //')

curl -s localhost:8080/internal/read \
  -H "Content-Type: application/json" \
  -H "X-Meliora-Timestamp: $TS" \
  -H "X-Meliora-Signature: $SIG" \
  -d "$BODY"
```

`INBOX_ALLOW_BEARER=true` accepts `Authorization: Bearer <secret>` instead —
handy for curl, a configuration mistake in production.

## Configuration

Every variable is listed in [`.env.example`](.env.example). The ones that change
behaviour:

| Variable | Default | Meaning |
| --- | --- | --- |
| `INBOX_BACKEND` | `upstash` | `upstash` or `memory`. Production must be `upstash`. |
| `UPSTASH_REDIS_REST_URL` | — | required for `upstash`, must be `https://` |
| `UPSTASH_REDIS_REST_TOKEN` | — | required for `upstash` |
| `INBOX_SHARED_SECRET` | — | HMAC secret shared with the edge and the backend; required outside `ENV=development` |
| `INBOX_SHARED_SECRET_PREVIOUS` | — | accepted during a rotation, never used to sign |
| `INBOX_KEY_PREFIX` | empty | namespaces every key; set it when one Redis database serves two deployments |
| `INBOX_TTL` | `168h` | event retention (7 days) |
| `INBOX_MAX_EVENTS` | `500` | cap per user list |
| `INBOX_ENDPOINT_TTL` | `168h` | endpoint→user map lifetime |
| `INBOX_READ_LIMIT` / `INBOX_READ_LIMIT_MAX` | `20` / `100` | default and ceiling for a pull |
| `INBOX_MAX_BODY_BYTES` | `1048576` | request body ceiling |
| `INBOX_SIGNATURE_SKEW` | `5m` | accepted clock skew |
| `INBOX_ALLOW_BEARER` | `false` | accept a raw bearer secret (development only) |
| `PORT` / `HOST` | `8080` / `0.0.0.0` | listen address |
| `ENV` | `development` | `production` switches logs to JSON and requires a secret |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

## Deployment

### The recommended path: Cloud Run, scale to zero

```bash
# 1. Build and push the image (any registry; Artifact Registry shown)
gcloud builds submit --tag europe-west1-docker.pkg.dev/PROJECT/meliora/inbox:v1 \
  "MelioraInbox [microservice]"

# 2. Store the secret where the service can read it
printf '%s' "$INBOX_SHARED_SECRET" | gcloud secrets create meliora-inbox-secret --data-file=-

# 3. Deploy
gcloud run deploy meliora-inbox \
  --image europe-west1-docker.pkg.dev/PROJECT/meliora/inbox:v1 \
  --region europe-west1 \
  --set-env-vars INBOX_BACKEND=upstash,ENV=production,UPSTASH_REDIS_REST_URL=... \
  --set-secrets INBOX_SHARED_SECRET=meliora-inbox-secret:latest,UPSTASH_REDIS_REST_TOKEN=upstash-token:latest \
  --min-instances 0 --max-instances 4 --concurrency 80 \
  --no-allow-unauthenticated
```

`deploy/cloudrun.service.yaml` is the same service as a declarative file
(`gcloud run services replace`). Any container host works: Fly, Railway, a VPS,
`docker run` — the image is a static binary on distroless.

No inbound public traffic is needed at all. The edge reaches it over the public
HTTPS endpoint and the HMAC signature is the authorization; Cloud Run IAM
(`--no-allow-unauthenticated`) additionally requires an identity token, which is
the stronger setup if the caller can mint one.

### How **not** to deploy

- **Do not deploy with `INBOX_BACKEND=memory`.** Every event is lost on
  restart, and nothing tells you it happened.
- **Do not expose `/internal/*` without `INBOX_SHARED_SECRET`.** Outside
  `ENV=development` the process refuses to boot without it; do not "fix" that by
  setting `ENV=development` in production.
- **Do not enable `INBOX_ALLOW_BEARER` in production.** A bearer secret has no
  timestamp, so a captured header replays forever.
- **Do not point two deployments at one Redis database without
  `INBOX_KEY_PREFIX`.** Their lists share keys and their versions disagree.
- **Do not put this behind a CDN or a caching proxy.** The routes are POST and
  authenticated; caching them would serve one user's inbox to another.
- **Do not raise `INBOX_MAX_EVENTS` to "just keep everything".** The authority's
  outbox is the durable record; this is a projection with a 7-day TTL, and an
  unbounded list is a slow `LRANGE` on every pull.

## Development

```bash
make test      # go test ./...
make check     # gofmt, go vet, test
make run       # memory backend, no credentials
make docker    # build the image
```

The tests run the real router against the memory store, including the signature
middleware: push → read → ack, duplicate ids, rebuild ordering, per-user
isolation, trimming, counters, idempotency and the endpoint map.

## Operating notes

- **Redis down:** `/healthz` stays green, `/readyz` goes red, calls answer
  `502 store_failure`. The edge's fallback to Cloud Run keeps the pull working;
  this service is a projection, not a dependency of last resort.
- **Quota:** the free tier is 10k commands/day (Upstash's tighter published
  number). One pull is `LRANGE` + version + `MGET` + (ack) ≈ 4 commands, so
  plan for ~2,500 pulls/day before it is worth paying. Count the calls; do not
  guess from request counts.
- **Rotation:** set `INBOX_SHARED_SECRET_PREVIOUS` to the old value, deploy the
  new `INBOX_SHARED_SECRET` everywhere, then remove the previous one.

[`docs/OPERATIONS.md`](docs/OPERATIONS.md) has the runbook: what each failure
looks like, the rebuild procedure, and the key inventory.
