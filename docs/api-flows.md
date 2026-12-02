# API flows

What happens inside the booking service for each endpoint: which layers run, which SQL is executed,
where transactions and locks are, and which errors can come out.
For the request/response contract see [api.md](api.md) and Swagger UI (`/docs`); for tables and queries see [database.md](database.md).

Code map used below:

| Name in this doc | Code |
|---|---|
| handler | `internal/adapter/httpapi/handler.go` |
| `Auth` service | `internal/app/auth.go` |
| `Catalog` service | `internal/app/catalog.go` |
| `Orders` service, hold strategies | `internal/app/orders.go`, `internal/app/hold.go` |
| seat lock (redis strategy) | `internal/adapter/valkey/seatlock.go` |
| domain | `internal/domain/*.go` |
| repositories / SQL | `internal/adapter/postgres/repos.go`, `queries/*.sql` |
| payment client | `internal/adapter/paymentgrpc/client.go` (calls the payment service, see [payments.md](payments.md)) |

---

## Common request pipeline

Every request passes through the same middleware chain before reaching a handler:

```mermaid
flowchart LR
    A[client] --> B[requestID] --> T[traceRequests] --> C[accessLog] --> D[recoverer] --> E[securityHeaders] --> F[authenticate] --> G[router] --> R["rate limit (buyer writes)"] --> H[handler]
```

| Step | Does | Can stop the request with |
|---|---|---|
| `requestID` | Uses `X-Request-ID` if it matches `^[A-Za-z0-9._-]{1,128}$`, otherwise generates a UUID; puts it in the context and the response header | — |
| `traceRequests` | Starts a server span (continuing an incoming `traceparent`), returns `X-Trace-ID` | — |
| `accessLog` | After the response: logs method, path, status, bytes, `duration_ms` (health probes at debug level, 5xx at error) | — |
| `recoverer` | Catches panics, logs the stack trace | 500 problem |
| `securityHeaders` | `X-Content-Type-Options: nosniff`; `Cache-Control: no-store` on `/v1/*` | — |
| `authenticate` | No `Authorization` header → anonymous. Otherwise requires `Bearer <jwt>`, verifies HS256 signature, `iss`, `aud`, `exp` and stores the `Principal` (user ID + role) in the context | 401 problem |
| router | Go `http.ServeMux` method + path patterns | plain-text 404/405 for unknown routes |
| rate limit | Only on place order, confirm, cancel, join queue, and only for authenticated callers: takes a token from the user's bucket in Valkey (Lua). Sets `RateLimit-Limit` / `RateLimit-Remaining`. Valkey error → request allowed, WARN logged | 429 problem + `Retry-After` |

Inside a handler the order is always:

1. parse path parameters (`id` must be a UUID → else **400**) and query parameters (`limit`, `cursor`, `status` → else **400**);
2. decode the JSON body (≤ 1 MiB, one object, no unknown fields, correct types → else **400**);
3. call the use case, passing `r.Context()` and the `Principal`;
4. the use case checks authorization (**401** anonymous / **403** not admin), validates with the domain (**400**), and runs repository calls;
5. render the result as JSON, or the error as an RFC 9457 problem.

> Because parsing happens before the use case, an anonymous request with an invalid body or ID gets **400**, not 401.

Error rendering (`writeError`): `*domain.Error` → status by kind (validation 400, not found 404, conflict 409, unauthenticated 401, forbidden 403, unprocessable 422, unavailable 503) with its message as `detail`; any other error → 500 with a generic message, logged with the `request_id`. A cancelled request (client went away) is logged and nothing is written.

---

## Operations

### `GET /healthz` — liveness

1. Returns `200 {"status":"ok"}` immediately. No dependency is checked: a slow database must not make Kubernetes restart the pod.

### `GET /readyz` — readiness

1. If shutdown has started → `503 {"status":"shutting_down"}`.
2. `pool.Ping` with a 2 s timeout — and Valkey `PING` when `HOLD_STRATEGY=redis` (the only case where Valkey is a hard dependency).
   Failure → `503 {"status":"unavailable"}` (warning logged).
3. `200 {"status":"ok"}`.

### `GET /openapi.yaml`, `GET /docs`

Only registered when `DOCS_ENABLED=true`. Serve the embedded spec (`application/yaml`) and a Swagger UI page that loads a pinned `swagger-ui-dist` from jsDelivr and points it at `/openapi.yaml`.

---

## Auth

### `POST /v1/auth/register`

```mermaid
sequenceDiagram
    participant C as Client
    participant H as handler
    participant A as Auth service
    participant D as domain
    participant DB as PostgreSQL
    C->>H: POST {email, password}
    H->>A: Register(email, password)
    A->>D: NormalizeEmail, ValidatePassword
    A->>A: argon2id hash (random salt)
    A->>DB: INSERT INTO users (role='user')
    DB-->>A: ok / unique violation
    A-->>H: User
    H-->>C: 201 User
```

| Step | Detail |
|---|---|
| 1 | Decode `{email, password}` |
| 2 | `domain.NormalizeEmail`: trim + lower-case, must be a bare address with a dot in the domain, ≤ 254 chars |
| 3 | `domain.ValidatePassword`: 8–128 characters (runes) |
| 4 | Hash with argon2id (m=19 MiB, t=2, p=1, 16-byte salt) |
| 5 | New user: UUIDv7, role `user`, timestamps from the clock |
| 6 | `CreateUser` → `INSERT` |
| 7 | `201` with `{id, email, role, created_at}` (never the hash) |

| Status | When |
|---|---|
| 400 | Invalid JSON; invalid email (checked first, so only that field is reported); password length |
| 409 | `users_email_key` violated → `email is already registered` |

### `POST /v1/auth/login`

| Step | Detail |
|---|---|
| 1 | Decode `{email, password}`; normalize the email — if it is not a valid address → 401 (same message as wrong password) |
| 2 | `GetUserByEmail` |
| 3 | Not found → verify the password against a **dummy hash** anyway, then 401. Login time is the same whether the email exists or not (no user enumeration) |
| 4 | argon2id verify in constant time; mismatch → 401 |
| 5 | Start a session: new `family_id`; refresh token = 32 random bytes (base64url); store **only its SHA-256** with `expires_at = now + REFRESH_TOKEN_TTL` (`CreateRefreshToken`) |
| 6 | Issue the access token: JWT HS256 with `sub`, `role`, `iss`, `aud`, `iat`, `nbf`, `exp = now + ACCESS_TOKEN_TTL`, random `jti` |
| 7 | `200 {access_token, token_type:"Bearer", expires_in, refresh_token, refresh_token_expires_at}` |

| Status | When |
|---|---|
| 400 | Malformed body |
| 401 | `invalid email or password` (unknown email, wrong password or invalid email format — indistinguishable on purpose) |

### `POST /v1/auth/refresh`

```mermaid
sequenceDiagram
    participant C as Client
    participant A as Auth service
    participant DB as PostgreSQL
    C->>A: refresh_token R1
    A->>DB: BEGIN
    A->>DB: SELECT … WHERE token_hash = sha256(R1) FOR UPDATE
    alt not found
        A->>DB: ROLLBACK
        A-->>C: 401 invalid refresh token
    else R1 already revoked (reuse!)
        A->>DB: UPDATE … SET revoked_at WHERE family_id = F
        A->>DB: COMMIT
        A-->>C: 401 invalid refresh token (warning logged)
    else R1 expired
        A->>DB: ROLLBACK
        A-->>C: 401 refresh token expired
    else valid
        A->>DB: SELECT user
        A->>DB: INSERT R2 (family F)
        A->>DB: UPDATE R1 SET revoked_at, replaced_by = R2
        A->>DB: COMMIT
        A-->>C: 200 new access token + R2
    end
```

| Step | Detail |
|---|---|
| 1 | Decode `{refresh_token}`; empty → 400 |
| 2 | **Transaction**: `GetRefreshTokenByHashForUpdate` locks the token row, so two concurrent refreshes of the same token are serialized — the second one sees it revoked |
| 3 | Revoked (already rotated or logged out) → **reuse detected**: `RevokeRefreshTokenFamily`, and the transaction **commits** (the callback returns nil) so the revocation sticks; then 401 |
| 4 | Expired → 401 |
| 5 | Load the user (`GetUserByID`) to put the **current** role in the new access token |
| 6 | Insert the new token in the same family, then mark the old one `revoked_at = now, replaced_by = new` (insert first because `replaced_by` is a foreign key) |
| 7 | Commit, return the new pair |

| Status | When |
|---|---|
| 400 | Missing `refresh_token` |
| 401 | `invalid refresh token` (unknown, reused, revoked) or `refresh token expired` |

### `POST /v1/auth/logout`

| Step | Detail |
|---|---|
| 1 | Decode `{refresh_token}`; empty → 400 |
| 2 | `GetRefreshTokenByHash` (no lock, no transaction) |
| 3 | Unknown token → **204** anyway (idempotent; reveals nothing) |
| 4 | `RevokeRefreshTokenFamily` → every token of that session is revoked |
| 5 | `204 No Content` |

Already-issued access tokens stay valid until they expire (≤ 15 min).

### `GET /v1/me`

| Step | Detail |
|---|---|
| 1 | Anonymous principal → 401 |
| 2 | `GetUserByID(principal.UserID)` |
| 3 | `200` user |

| Status | When |
|---|---|
| 401 | No/invalid/expired access token |
| 404 | The account in the token no longer exists |

---

## Venues (admin only)

### `POST /v1/venues`

| Step | Detail |
|---|---|
| 1 | Decode `{name, address}` |
| 2 | `requireAdmin` → 401 anonymous / 403 non-admin |
| 3 | `domain.NewVenue`: trims; name 1–200, address 1–500 chars — **all** invalid fields reported together |
| 4 | `CreateVenue` → `INSERT` |
| 5 | `201` + `Location: /v1/venues/{id}` |

Errors: 400, 401, 403.

### `GET /v1/venues`

| Step | Detail |
|---|---|
| 1 | `limit` 1–100 (default 20), `cursor` = base64url JSON `{"i": "<last id>"}` → else 400 |
| 2 | `requireAdmin` |
| 3 | `ListVenues(after, limit + 1)`: `WHERE id > after ORDER BY id` — fetching one extra row tells whether another page exists without `COUNT(*)` |
| 4 | More than `limit` rows → trim, `next_cursor` = cursor of the last returned venue; otherwise `next_cursor: null` |

Errors: 400, 401, 403.

### `GET /v1/venues/{id}`

`id` must be a UUID (400) → `requireAdmin` (401/403) → `GetVenue` (404) → `200`.

---

## Events

### `POST /v1/events` — create a draft

| Step | Detail |
|---|---|
| 1 | Decode `{venue_id, currency, name, description, starts_at, ends_at, waiting_room}` (timestamps must be RFC 3339 → else 400; `waiting_room` defaults to `false`) |
| 2 | `requireAdmin` |
| 3 | `domain.NewEvent`: venue_id present; name 1–200; description ≤ 5000; `starts_at` in the future; `ends_at` after `starts_at`; duration ≤ 30 days; currency 3 letters (upper-cased). Times are stored in UTC. All violations reported together |
| 4 | `GetVenue(venue_id)` — missing → **400** on field `venue_id` (it is an input problem, not a missing URL resource) |
| 5 | `CreateEvent` with `status = 'draft'` |
| 6 | `201` + `Location: /v1/events/{id}` |

Errors: 400, 401, 403.

### `GET /v1/events` — list

| Step | Detail |
|---|---|
| 1 | Parse `limit`, `status` (must be `draft`/`published`/`cancelled` → else 400, also for anonymous callers), `cursor` = `{"s": starts_at, "i": id}` |
| 2 | Visible statuses: anonymous/user → `published` only (any `status` filter is ignored); admin → all, or the requested `status` |
| 3 | `ListEvents(statuses, after, limit + 1)` — keyset on `(starts_at, id)` using index `events_status_starts_at_id_idx` |
| 4 | Build `next_cursor` from the last item when there are more rows |

Errors: 400, 401 (only for a bad `Authorization` header).

### `GET /v1/events/{id}`

| Step | Detail |
|---|---|
| 1 | `GetEvent` → 404 if missing |
| 2 | Not `published` and caller is not admin → **404** (drafts and cancelled events are hidden, not "forbidden") |
| 3 | `200` event |

### `PUT /v1/events/{id}` — edit a draft

All event mutations share `mutateEvent`:

```mermaid
sequenceDiagram
    participant S as Catalog service
    participant D as domain.Event
    participant DB as PostgreSQL
    S->>S: requireAdmin
    S->>DB: BEGIN
    S->>DB: SELECT * FROM events WHERE id = $1 FOR UPDATE
    S->>D: apply change (UpdateDetails / Publish / Cancel)
    alt rule violated
        S->>DB: ROLLBACK
    else ok
        S->>DB: UPDATE events SET …
        S->>DB: COMMIT
    end
```

| Step | Detail |
|---|---|
| 1 | Parse `id`, decode `{name, description, starts_at, ends_at}` (full replacement) |
| 2 | `requireAdmin`, then transaction + row lock |
| 3 | `Event.UpdateDetails`: only `draft` → else **409**; same validation as create → 400 |
| 4 | `UpdateEvent`, commit, `200` event |

Errors: 400, 401, 403, 404, 409.

### `POST /v1/events/{id}/publish`

| Step | Detail |
|---|---|
| 1 | `requireAdmin`, transaction, lock the event row |
| 2 | `CountSeatsByEvent` |
| 3 | `Event.Publish`: must be `draft`, have ≥ 1 seat, not started yet → else **409** with the reason |
| 4 | `status = 'published'`, `published_at = now`, `UpdateEvent`, commit |
| 5 | `200` event |

The row lock means publishing waits for any concurrent "add seats" on the same event to finish.

Errors: 400, 401, 403, 404, 409.

### `POST /v1/events/{id}/cancel`

Same flow as publish without the seat count. `Event.Cancel`: not already cancelled and not ended yet → else 409. Afterwards the event is hidden from non-admins (404).

Errors: 400, 401, 403, 404, 409.

---

## Seats

### `POST /v1/events/{id}/seats` — add seats to a draft

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Catalog service
    participant DB as PostgreSQL
    C->>S: rows [{section,row,from,to,price}]
    S->>S: requireAdmin
    S->>DB: BEGIN
    S->>DB: SELECT … FROM events WHERE id = $1 FOR UPDATE
    S->>S: EnsureSeatsEditable (draft?)
    S->>S: domain.NewSeats (expand ranges, validate, dedupe)
    S->>DB: COPY seats FROM STDIN
    alt seat position already exists
        DB-->>S: 23505 seats_event_position_key
        S->>DB: ROLLBACK
        S-->>C: 409
    else ok
        S->>DB: COMMIT
        S-->>C: 201 created seats
    end
```

| Step | Detail |
|---|---|
| 1 | Parse `id`, decode `{rows: [...]}` |
| 2 | `requireAdmin`, transaction, lock the event row |
| 3 | Event must be `draft` → else 409 |
| 4 | `domain.NewSeats`: each row needs section (1–50), row (1–10), `1 ≤ from ≤ to ≤ 9999`, price `0 … 10¹²`; total ≤ 5000 seats; duplicates inside the request → 400. Ranges are expanded into one seat each (UUIDv7, status `available`) |
| 5 | Bulk insert with `COPY` — much faster than one `INSERT` per seat. Any duplicate against existing seats fails the whole `COPY` → nothing is inserted → 409 |
| 6 | `201 {event_id, items: [created seats]}` |

Errors: 400, 401, 403, 404, 409.

### `GET /v1/events/{id}/seats` — seat map

| Step | Detail |
|---|---|
| 1 | Same visibility check as `GET /v1/events/{id}` (non-admins: published only → else 404) |
| 2 | `ListSeatsByEvent`: `ORDER BY section, row_label, number` (text ordering: row `"10"` sorts before `"2"`) |
| 3 | Each seat is reported with its **effective** status: `held` with `held_until` in the past → `available` — and its `version` |
| 4 | `200 {event_id, items}` — the full map, not paginated (≤ a few thousand seats per event) |

The two queries are not in one transaction; a seat map is a read-only snapshot. Live changes: [realtime.md](realtime.md).

### Seat events (every seat status change)

Not an endpoint: every query that changes seat statuses — `HoldSeatsConditional`, `MarkSeatsHeld`, `SellOrderSeats`, `ReleaseOrderSeats` —
also does `version = version + 1` and `RETURNING id, event_id, status, version`, and the seat repository writes one `SeatsChanged`
(per event) into `outbox_messages` in the same transaction. Nothing changed → nothing written. The worker's relay publishes it to
`booking.seat-events` (key = event ID); the realtime service pushes it to browsers.

---

## Waiting room (flash sales)

### `POST /v1/events/{id}/queue` — join

| Step | Detail |
|---|---|
| 1 | Rate limit (per user) → 429 |
| 2 | `id` UUID (400); authenticated (401) |
| 3 | `GetEvent`: missing or not published → **404**; `waiting_room = false` → **409**; not on sale (started) → **409**; Valkey not configured → **503** |
| 4 | Valkey Lua script, atomic: `ZADD` the user with the next sequence number unless already queued (keeps the place); advance admissions — if the current `WAITING_ROOM_INTERVAL` window ended, start a new one with `WAITING_ROOM_BATCH` fresh admissions; admit the head of the queue while the window has admissions left; set the keys to expire at the event's start; return `ZRANK`, queue size, admitted count |
| 5 | `rank < admitted` → admitted: sign an admission token (HS256, `aud=booking-admission`, `sub`=user, `event_id`, `ADMISSION_TOKEN_TTL`) |
| 6 | `200 {status, position, queue_size, estimated_wait_seconds, admission_token, admission_expires_at}`; while waiting, `Retry-After` = estimated wait (≥ 1 s) |

### `GET /v1/events/{id}/queue` — your place

Same as joining, without step 1 and without adding the user: not in the queue → **404**. An admitted user gets a fresh token on every call.

---

Errors: 400, 401, 404.

---

## Orders

### `POST /v1/orders` — place an order (hold seats)

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Orders service
    participant L as Valkey (redis strategy only)
    participant DB as PostgreSQL
    C->>S: {event_id, seat_ids} + Idempotency-Key
    S->>DB: SELECT order WHERE user_id, idempotency_key
    alt key already used
        S-->>C: 201 same order + Idempotent-Replayed (or 422 if the request differs)
    end
    S->>DB: SELECT event (must be published, not started)
    opt HOLD_STRATEGY=redis
        S->>L: Lua: lock all seat keys or none → fencing token
        L-->>S: token / busy → 409
    end
    S->>DB: BEGIN
    S->>DB: INSERT orders (pending, idempotency_key)
    S->>DB: hold seats (strategy-specific, see below)
    alt some seat not holdable
        S->>DB: ROLLBACK (nothing held, no order)
        S-->>C: 409 seats are not available: …
    else all seats held
        S->>DB: COPY order_items · UPDATE orders SET total
        S->>DB: COMMIT
        S-->>C: 201 pending order, expires_at = now + 10 min
    end
    opt redis
        S->>L: Lua: delete seat keys still owned by us
    end
```

| Step | Detail |
|---|---|
| 0 | Rate limit (per user) → 429 |
| 1 | Decode `{event_id, seat_ids}`; caller must be authenticated (401) |
| 2 | `Idempotency-Key` header present, ≤ 255 chars → else 400 (field `Idempotency-Key`) |
| 3 | **Replay check first**: `request_hash` = SHA-256(event_id + sorted seat IDs). `GetOrderByIdempotencyKey(user, key)` → found & same hash → `201` + `Idempotent-Replayed: true`; found & different hash → **422** |
| 4 | `GetEvent`: missing or not published → 400 (field `event_id`) |
| 4b | Event has a waiting room → verify `Admission-Token` (signature, audience, user, event, expiry — no I/O) → else **403** |
| 5 | `domain.NewOrder`: event on sale (published, not started → else 409); 1–10 seats, no duplicates, no nil IDs (400). Seat IDs are **sorted** — every transaction locks seats in the same order, so overlapping orders cannot deadlock |
| 6 | *(redis only)* lock all seats in Valkey (TTL `SEAT_LOCK_TTL`); someone else holds one → **409** without touching the database |
| 7 | **Transaction**: `CreateOrder` first — a concurrent duplicate with the same key waits on the unique index and then fails, then goes to step 3's replay |
| 8 | Hold the seats with the configured strategy (table below). Any seat not holdable → the error rolls back the whole transaction → **409** listing the unavailable seats |
| 9 | `Order.AttachSeats` captures each seat's price; `COPY` into `order_items`; `UpdateOrder` sets the total |
| 10 | Commit → `201` + `Location: /v1/orders/{id}` |

"Holdable" = `status = 'available'`, **or** `status = 'held'` with `held_until <= now` (an expired hold is reclaimed on the spot — lazy reclaim).

| Strategy | Step 8 in SQL | Who waits on whom |
|---|---|---|
| `conditional` (default) | `UPDATE seats SET status='held', order_id, held_until WHERE event_id AND id = ANY(…) AND <holdable> RETURNING *` — fewer rows than requested → 409 | Concurrent writers of the same seat wait for the row lock, then re-check `WHERE` and get 0 rows |
| `pessimistic` | `SELECT … ORDER BY id FOR UPDATE`, check `Seat.IsHoldable` in Go, then `MarkSeatsHeld` | Everyone queues on the row locks until the winner commits |
| `redis` | `GetSeatsByIDs` (no DB lock), check in Go, `MarkSeatsHeld … WHERE fence_token < $fence` | Losers are rejected by Valkey in step 6; the fencing token rejects a writer whose lock expired |

Strategy comparison with load test numbers: [ADR-0005](adr/0005-seat-hold-strategy.md).

| Status | When |
|---|---|
| 400 | Bad body, missing/long `Idempotency-Key`, unknown/unpublished event, empty/duplicate/too many seats |
| 401 | Anonymous |
| 403 | Flash-sale event without a valid `Admission-Token` |
| 409 | Seat(s) not available (message lists them), event not on sale, seats locked by another buyer (redis), Postgres deadlock/serialization abort |
| 422 | `Idempotency-Key` reused with a different request |
| 429 | Rate limit |

### `GET /v1/orders/{id}`

`id` UUID (400) → authenticated (401) → `GetOrder` + `ListOrderItems` (404) → caller is not the owner and not admin → **404** (orders of others are invisible) → `200`.

### `POST /v1/orders/{id}/confirm`

Confirming = starting the checkout saga. The request only writes to booking's database and returns **202**; payment happens
asynchronously through Kafka. Saga rules: [payments.md › Checkout saga](payments.md#checkout-saga).

```mermaid
sequenceDiagram
    actor U as Buyer
    participant B as booking-api
    participant BDB as booking DB
    participant BW as booking-worker
    participant K as Kafka
    participant PW as payment-worker
    participant PDB as payment DB
    participant Bank as bank
    U->>B: POST /v1/orders/{id}/confirm
    B->>BDB: BEGIN lock order (owner/admin)
    alt confirmed
        B-->>U: 200 (unchanged)
    else confirming
        B-->>U: 202 (unchanged, nothing sent)
    end
    Note over B: pending and hold not expired, else 409
    B->>BDB: order → confirming, extend hold (order + seats), INSERT order_sagas, INSERT outbox ChargeRequested — COMMIT
    B-->>U: 202 confirming, Location, Retry-After: 1
    BW->>BDB: relay: SELECT unpublished ORDER BY id (advisory lock)
    BW->>K: payment.commands key=order_id (traceparent, x-request-id)
    BW->>BDB: mark published
    K->>PW: ChargeRequested
    PW->>PDB: INSERT payment pending ON CONFLICT (order_id) DO NOTHING
    PW->>Bank: POST /v1/charges, Idempotency-Key = payment id
    Bank-->>PW: succeeded / declined
    PW->>PDB: BEGIN payment status + ledger + outbox PaymentSucceeded|Failed COMMIT
    PW->>K: relay: payment.events key=order_id
    K->>BW: PaymentSucceeded
    BW->>BDB: BEGIN inbox claim, lock order + saga, order confirmed, seats sold, saga completed COMMIT
    U->>B: GET /v1/orders/{id}
    B-->>U: 200 confirmed
```

| Step | Detail |
|---|---|
| 1 | Authenticated; order loaded and locked (`GetOrderForUpdate`; not owner/admin → 404). `confirmed` → 200, `confirming` → 202, both unchanged. Other non-`pending` states or an expired hold → 409 |
| 2 | `Order.StartConfirmation`: status `confirming`, `expires_at = now + SAGA_STEP_TIMEOUT × (SAGA_MAX_ATTEMPTS + 1)`; `ExtendOrderHold` moves `held_until` of the seats (must match the item count, else 409 — a seat was reclaimed) |
| 3 | `Sagas.Create` (`awaiting_payment`, attempts 1, `deadline_at = now + SAGA_STEP_TIMEOUT`) and `PaymentCommands.RequestCharge` → `outbox_messages`, all in the same transaction |
| 4 | 202 with the order (`status: confirming`), `Location: /v1/orders/{id}`, `Retry-After: 1`. The client polls `GET /v1/orders/{id}` until `confirmed` or `failed` |
| 5 | Asynchronously: relay → `payment.commands` → payment charges → `payment.events` → saga step (see the diagram). A late, declined or timed-out payment ends as `failed` with `failure_reason`; money already taken is refunded automatically |

| Status | When |
|---|---|
| 200 | Already confirmed |
| 202 | Payment started (or already running) |
| 404 | Not found / not yours |
| 409 | Not pending (cancelled, expired, failed) or the hold has expired |

While an order is `confirming` it cannot be cancelled (409) and the expiry worker leaves it alone (it only expires `pending` orders);
the saga owns it until it ends.

### `POST /v1/orders/{id}/cancel`

Same locking as confirm. `Order.Cancel` (pending only → else 409), then `ReleaseOrderSeats`: `UPDATE seats SET status='available', order_id=NULL, held_until=NULL, version=version+1 WHERE order_id=$1 AND status='held' RETURNING …` + a `SeatsChanged` in the outbox. The seats are buyable immediately.

---

## Background worker (booking)

`services/booking/cmd/worker` (`make run-worker`) runs four independent jobs; one failing (e.g. Kafka down) does not stop the others,
and a failed job restarts after 5 s.

| Job | What |
|---|---|
| expire-orders | every `WORKER_INTERVAL`, below |
| outbox-relay | publishes `outbox_messages` to Kafka — payment commands and seat events ([ADR-0010](adr/0010-transactional-outbox.md)) |
| saga-consumer | consumes `payment.events` into the saga (group `booking-checkout-saga`) |
| saga-timeouts | acts on sagas past `deadline_at` ([payments.md › Checkout saga](payments.md#checkout-saga)) |

### Expiring holds

Every `WORKER_INTERVAL` (5 s):

```mermaid
sequenceDiagram
    participant W as worker
    participant DB as PostgreSQL
    loop until a batch is not full
        W->>DB: BEGIN
        W->>DB: SELECT … FROM orders WHERE status='pending' AND expires_at <= now ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED
        loop each order
            W->>DB: UPDATE seats SET status='available', order_id=NULL, version=version+1 … WHERE order_id=$1 AND status='held'
            W->>DB: INSERT outbox_messages (SeatsChanged)
            W->>DB: UPDATE orders SET status='expired'
        end
        W->>DB: COMMIT
    end
```

- **Several workers at once** are safe: `SKIP LOCKED` gives each transaction a different set of orders.
- **Crash mid-batch**: the transaction rolls back; the orders are still `pending` and the next round picks them up.
- **Lazy reclaim** means correctness does not depend on the worker: an expired hold can already be taken by a new order, and an expired order cannot be confirmed. The release only touches seats still pointing at the expired order.
- On SIGTERM the current round finishes, then the worker exits.

---

## Payment service — reconciliation worker

`services/payment/cmd/worker` also consumes `payment.commands` and relays payment's outbox ([payments.md › Checkout saga](payments.md#checkout-saga)).
Reconciliation runs every `RECONCILE_INTERVAL` (30 s). Full description: [payments.md › Reconciliation](payments.md#reconciliation-payment-worker).

```mermaid
sequenceDiagram
    participant W as payment-worker
    participant DB as payment DB
    participant K as bank
    W->>DB: ListStalePendingPayments (pending, updated_at <= now − grace)
    loop each
        W->>K: GET /v1/charges/{payment id}
        alt found
            W->>DB: settle (status + ledger + outbox event, idempotent)
        else not found and older than RECONCILE_ABANDON_AFTER
            W->>DB: AbandonPayment (only if still untouched) + outbox PaymentFailed
        end
    end
    W->>K: GET /v1/charges?since=now − window
    W->>DB: compare every charge with its payment (heal / report)
    W->>DB: ledger checks (unbalanced, sum = 0, bank_clearing = succeeded payments)
```

---

## End-to-end scenario

The typical admin flow, as exercised by `TestCatalogFlow` and `services/booking/api.http`:

```mermaid
sequenceDiagram
    actor Admin
    actor Buyer
    participant API as booking-api
    Admin->>API: POST /v1/auth/register, then make promote-admin, POST /v1/auth/login
    Admin->>API: POST /v1/venues
    Admin->>API: POST /v1/events (draft)
    Buyer->>API: GET /v1/events/{id}
    API-->>Buyer: 404 (draft is hidden)
    Admin->>API: POST /v1/events/{id}/seats
    Admin->>API: POST /v1/events/{id}/publish
    Buyer->>API: GET /v1/events, GET /v1/events/{id}/seats
    API-->>Buyer: 200 published event + seat map
    Buyer->>API: POST /v1/orders (Idempotency-Key)
    API-->>Buyer: 201 pending order, seats held 10 min
    Buyer->>API: POST /v1/orders/{id}/confirm
    API-->>Buyer: 202 confirming (saga started)
    Note over API: booking-worker ⇄ Kafka ⇄ payment-worker charge the buyer
    Buyer->>API: GET /v1/orders/{id}
    API-->>Buyer: 200 confirmed, seats sold
```
