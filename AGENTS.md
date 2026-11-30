# Working rules

Build and test commands are in `README.md`. This file holds the rules a change
should be checked against before it is written.

## The inbox is a projection, never the truth

- **No route may become the only copy of anything.** The durable record is
  `push_events` on the authority. If a change makes an event exist only here,
  it is wrong, even if it passes.
- **Rebuild must stay possible.** Any new field an event needs must survive a
  round trip through `POST /internal/rebuild` from the outbox. If the authority
  cannot reconstruct it, this service cannot own it.
- **Loss is a latency event.** Ask of every failure: "what does the user see?"
  The answer must be "events arrive on the next pull", never "messages are
  gone".

## Redises are shared

- **Every key is namespaced and TTL'd.** A key without an expiry is a leak;
  `INBOX_KEY_PREFIX` is the only namespace that exists, so new keys must fit
  under it rather than inventing a second scheme.
- **One command is the budget.** A new round trip on the read path is a quota
  decision, not a style choice; state the command count in the commit message
  when it changes.
- **Fixed windows, not sliding.** The counter script sets the expiry once. Do
  not "fix" that by renewing it on every hit: it turns a rate limit into an
  unbounded one under sustained traffic.

## The API is internal and signed

- **No unauthenticated route except `/healthz` and `/readyz`.** Health endpoints
  return status and nothing about content.
- **The signature covers the URI.** A new route with a user id in the query is
  fine; a new route that ignores which path was signed is not.
- **Errors keep the shared envelope.** `{"error":{"code","message","request_id"}}`
  — clients branch on `code`.
- **Never echo a payload into a log.** Events carry notification text; the log
  line gets ids and counts.

## State machines

- A user's list has three observable states: missing (`version` 0, no events),
  present (`version > 0`), and stale (`inbox:seen` has ids the list lost to
  trimming). Trimming is deliberate and must not resurrect a duplicate: a
  re-push of a trimmed id is still refused by the seen lease.
- The endpoint map has two states: mapped and absent. Absent is a 404, not an
  empty user id — an empty id would be an open inbox if any caller defaulted it.

## Tests

- The handler tests run the real router and the real signature middleware. A new
  route without a test that signs a request proves nothing about auth.
- Table tests for state transitions (push → duplicate → ack → rebuild), not a
  single happy path.
- No test may reach the network. If a change needs Redis, it needs a fake in
  `internal/store` and a test on the fake's semantics too.
