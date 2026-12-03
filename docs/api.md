# API

The booking service exposes a JSON HTTP API under `/v1`.

- **Interactive docs (Swagger UI):** http://localhost:8000/docs
- **OpenAPI spec:** [`services/booking/api/openapi.yaml`](../services/booking/api/openapi.yaml), also served at http://localhost:8000/openapi.yaml
- **Ready-made requests:** [`services/booking/api.http`](../services/booking/api.http) (VS Code REST Client)

Live seat updates come from a separate service over WebSocket: `ws://localhost:8085/v1/events/{id}/seats/live` —
protocol in [realtime.md](realtime.md#protocol).

What each endpoint does internally (layers, SQL, transactions, errors) is described in [api-flows.md](api-flows.md).

The spec is the source of truth. End-to-end tests validate every real response against it, so it cannot silently drift from the code ([ADR-0004](adr/0004-openapi-contract-first.md)).

## Endpoints

| Method | Path | Auth | Description |
|---|---|---|---|
| GET | `/healthz` | — | Liveness probe |
| GET | `/readyz` | — | Readiness probe (checks the database) |
| GET | `/docs`, `/openapi.yaml` | — | Swagger UI and spec (when `DOCS_ENABLED=true`) |
| POST | `/v1/auth/register` | — | Create a user account |
| POST | `/v1/auth/login` | — | Log in; returns access + refresh token |
| POST | `/v1/auth/refresh` | — | Rotate the refresh token |
| POST | `/v1/auth/logout` | — | Revoke the session |
| GET | `/v1/me` | user | Current user |
| POST / GET | `/v1/venues` | admin | Create / list venues |
| GET | `/v1/venues/{id}` | admin | Get a venue |
| POST | `/v1/events` | admin | Create a draft event |
| GET | `/v1/events` | optional | List events (non-admins see published only) |
| GET | `/v1/events/{id}` | optional | Get an event (non-admins: published only) |
| PUT | `/v1/events/{id}` | admin | Replace details of a draft event |
| POST | `/v1/events/{id}/publish` | admin | Publish a draft (needs ≥ 1 seat, not started) |
| POST | `/v1/events/{id}/cancel` | admin | Cancel an event |
| POST | `/v1/events/{id}/seats` | admin | Add seats to a draft event (row ranges, ≤ 5000/request) |
| GET | `/v1/events/{id}/seats` | optional | Seat map (expired holds are shown as `available`; every seat has a `version`) |
| POST | `/v1/events/{id}/queue` | user | Join the waiting room of a flash-sale event (idempotent) — rate limited |
| GET | `/v1/events/{id}/queue` | user | Your place in the waiting room; the admission token once admitted |
| POST | `/v1/orders` | user | Place an order: hold seats for 10 minutes (`Idempotency-Key` required; `Admission-Token` for flash sales) — rate limited |
| GET | `/v1/orders/{id}` | owner/admin | Get an order |
| POST | `/v1/orders/{id}/confirm` | owner/admin | Start paying for a pending order (asynchronous: `202`, then poll the order) — rate limited |
| POST | `/v1/orders/{id}/cancel` | owner/admin | Cancel a pending order, releasing its seats — rate limited |

## Authentication

1. `POST /v1/auth/login` returns:
   ```json
   { "access_token": "eyJ...", "token_type": "Bearer", "expires_in": 900,
     "refresh_token": "q3Jk...", "refresh_token_expires_at": "2030-01-31T09:00:00Z" }
   ```
2. Send `Authorization: Bearer <access_token>` on every request. Access tokens live 15 minutes.
3. Before it expires, call `POST /v1/auth/refresh` with `{"refresh_token": "..."}`. You get a **new** refresh token; the old one stops working.
4. Sending a refresh token that was already rotated is treated as token theft: the whole session is revoked and both tokens stop working ([ADR-0003](adr/0003-refresh-token-rotation.md)).

An `Authorization` header that is present but invalid is always rejected with 401, even on public endpoints.

**Roles.** New accounts are `user`. Admin is granted out of band: `make promote-admin email=<email>`, then log in again (the role is embedded in the access token).

## Errors

Every error uses [RFC 9457 Problem Details](https://www.rfc-editor.org/rfc/rfc9457) with `Content-Type: application/problem+json`:

```json
{
  "type": "about:blank",
  "title": "Bad Request",
  "status": 400,
  "detail": "validation failed",
  "instance": "/v1/auth/register",
  "request_id": "0f6c6f8e-3c8a-4c8e-9a51-8a3c1c2b9d10",
  "errors": [{ "field": "email", "message": "must be a valid email address" }]
}
```

| Status | When |
|---|---|
| 400 | Malformed JSON, unknown fields, wrong types, validation failures (all invalid fields are listed) |
| 401 | Missing/invalid/expired token, wrong credentials (`WWW-Authenticate: Bearer` is set) |
| 403 | Authenticated but missing the admin role; or ordering seats of a flash-sale event without a valid `Admission-Token` |
| 404 | Resource does not exist **or is not visible to you** (e.g. a draft event for non-admins) |
| 409 | Valid request that conflicts with current state (duplicate email, editing a published event, seat already taken, …) |
| 422 | Well-formed but unusable — `Idempotency-Key` reused with a different request |
| 429 | Per-user rate limit exceeded — wait `Retry-After` seconds (`RateLimit-Limit` / `RateLimit-Remaining` are on every limited response) |
| 500 | Unexpected error; details are only in the server log, look it up by `request_id` |
| 503 | `/readyz`: not ready (database down or shutting down); waiting room: Valkey not configured; register/login: too many password hashes at once (`PASSWORD_HASH_MAX_WAIT` exceeded) — retry |

A declined or failed payment is not an HTTP error: confirm returns `202` and the order later becomes `failed` with a `failure_reason`.

Request bodies are limited to 1 MiB and must be a single JSON object.

## Orders and seat holds

Buying is a two-step flow:

1. **Place an order** — `POST /v1/orders` with `{"event_id": "...", "seat_ids": ["...", "..."]}` (1–10 seats of one published event).
   The seats are **held** for you until `expires_at` (10 minutes) and the order is `pending`. Either every seat is held or none:
   if any seat is taken you get `409` naming the unavailable seats, and nothing is held.
2. **Confirm** — `POST /v1/orders/{id}/confirm` before `expires_at`. This starts the payment and returns **`202`** at once with the
   order in status `confirming` (`Location` and `Retry-After` headers tell you what to poll and when). The seats stay held while
   payment runs. Poll `GET /v1/orders/{id}` until the order is:
   - `confirmed` — paid, seats `sold`;
   - `failed` — not paid, seats released; `failure_reason` says why: `payment_declined:<bank reason>` (e.g. `payment_declined:insufficient_funds`),
     `payment_timeout` (the payment service did not answer in time) or `seats_lost`. If money was taken, it is **refunded automatically**.

   Confirming again is safe: a `confirming` order returns `202` unchanged, a `confirmed` one `200`; the buyer is never charged twice.
   `409` — the order is not pending (cancelled, expired, failed) or its hold has expired.

   How payments work inside: [payments.md](payments.md#checkout-saga).

Or **cancel** (`POST /v1/orders/{id}/cancel`) to release the seats immediately. A pending order that is not confirmed in time
becomes `expired` and its seats return to sale.

```
pending ──confirm──▶ confirming ──paid──▶ confirmed
   │                     └──declined / timeout / seats lost──▶ failed (refunded if charged)
   ├────cancel────▶ cancelled
   └────(expires)─▶ expired
```

A `confirming` order cannot be cancelled and does not expire: payment decides its outcome.

### Idempotency

`POST /v1/orders` requires an `Idempotency-Key` header (any unique string ≤ 255 chars, e.g. a UUID generated per purchase attempt).
Retry with the **same key** after a timeout or network error:

| Retry with the same key and… | Result |
|---|---|
| the same `event_id` and seats (in any order) | `201` with the original order and `Idempotent-Replayed: true` |
| a different request | `422` |

Keys are scoped to your account. A request that failed (e.g. `409`) is not remembered, so retrying it with the same key tries again.
Design: [ADR-0006](adr/0006-idempotency-in-orders-table.md).

### Seat map statuses

`GET /v1/events/{id}/seats` reports `available`, `held` or `sold`. A hold whose time has passed is shown as `available` — it can be
taken by the next buyer right away, even before the background worker cleans it up.

Every seat also has a `version` that increases on each status change. The live stream sends `{seat_id, status, version}` updates;
apply one only if its version is higher than what you have ([realtime.md](realtime.md#protocol)). (An expired hold shown as
`available` keeps the version of the hold until a buyer or the worker actually releases it.)

## Flash sales (waiting room)

Events created with `"waiting_room": true` (admin, on create or update of a draft) sell through a queue:

1. `POST /v1/events/{id}/queue` — join. Joining again keeps your place. The answer is your status:
   `waiting` with `position` (1 = next), `queue_size`, `estimated_wait_seconds` and a `Retry-After` header; or `admitted` with an
   `admission_token` and `admission_expires_at`.
2. While waiting, poll `GET /v1/events/{id}/queue` after `Retry-After` seconds (404 if you never joined).
3. Once admitted, send the token as the `Admission-Token` header on `POST /v1/orders`. Without it (or if it is expired, or for another
   user or event) the order is refused with `403`. An expired token is replaced by asking `GET …/queue` again — you stay admitted.

Joining the queue of an event without a waiting room, or of an event not on sale, answers `409`; without Valkey, `503`.
How admission works: [realtime.md › Flash sales](realtime.md#flash-sales).

## Rate limits

Place order, confirm, cancel and join queue are limited **per user** (token bucket: `RATE_LIMIT_BURST` at once, refilled at
`RATE_LIMIT_PER_SECOND`; defaults 10 and 2/s). Responses carry `RateLimit-Limit` and `RateLimit-Remaining`; over the limit you get
`429` with `Retry-After`. Reads are not limited.

## Pagination

List endpoints use opaque cursors (keyset pagination):

```
GET /v1/events?limit=20
→ { "items": [...], "next_cursor": "eyJzIjoi..." }

GET /v1/events?limit=20&cursor=eyJzIjoi...
→ { "items": [...], "next_cursor": null }   // last page
```

`limit` is 1–100 (default 20). Treat cursors as opaque strings; their format may change.

## Conventions

- Timestamps are RFC 3339 (`2030-01-31T19:00:00+07:00`); responses are in UTC.
- IDs are UUIDv7 (time-ordered).
- Money is an integer in the minor unit of the event's ISO 4217 currency (`"currency": "VND"`, `"price": 1500000`).
- `X-Request-ID` is echoed back (or generated) on every response; include it when reporting issues.
- API responses carry `Cache-Control: no-store`.
