# Realtime seat map & flash sales

How browsers see seat changes live, and how a flash sale is kept from flattening the database.
Decisions and trade-offs: [ADR-0013](adr/0013-realtime-seat-map.md) (realtime), [ADR-0014](adr/0014-flash-sale-waiting-room-rate-limit.md)
(waiting room, rate limit). Configuration: [configuration.md](configuration.md#realtime-service).

## Live seat map

### Where the updates come from

The booking service publishes **every** seat status change: holding seats (placing an order), selling them (payment succeeded)
and releasing them (cancel, expiry, failed payment, lost hold). The Postgres seat repository is the only code that writes seat
statuses; each of its `UPDATE`s increments `seats.version` and returns the changed rows, and the repository writes one
`booking.v1.SeatsChanged` message per event to the outbox **in the same transaction**. Seat writes outside a transaction are refused.

| | |
|---|---|
| Topic | `booking.seat-events`, key = event ID (all changes of one event are in one partition, in commit order) |
| Type (`ce_type`) | `booking.v1.SeatsChanged` — [`proto/booking/v1/seat_events.proto`](../proto/booking/v1/seat_events.proto) |
| Payload | `{"event_id": "…", "seats": [{"seat_id": "…", "status": "held", "version": "3"}]}` (protojson) |
| Delivery | at least once (outbox relay), so duplicates are possible — versions make them harmless |

### The realtime service

`services/realtime` has no database. Each replica reads **every** partition of the topic from its end, without a consumer group
(`kafkax.NewTailReader`), so whichever replica a browser is connected to sees every change:

```
booking.seat-events ─┬─▶ replica 1: feed ─▶ hub ─▶ [buffer 64] ─▶ writer goroutine ─▶ WebSocket ─▶ browser
                     └─▶ replica 2: feed ─▶ hub ─▶ [buffer 64] ─▶ writer goroutine ─▶ WebSocket ─▶ browser
```

- **feed** decodes `SeatsChanged` into the client JSON once and hands the same bytes to every subscriber of that event. Unknown
  message types are skipped (forward compatibility).
- **hub** keeps the subscribers of each event. `Publish` never blocks: a subscriber whose buffer (`WS_CLIENT_BUFFER`) is full is
  dropped — a slow phone on 3G must not slow the others down or make the server buffer without bound.
- **ws** runs two goroutines per connection: a writer (buffer, ping ticker, shutdown) and a reader (pongs, close frames). Each message
  must be written within `WS_WRITE_TIMEOUT`; a ping unanswered within `WS_PING_TIMEOUT` ends the connection.

### Protocol

`GET /v1/events/{id}/seats/live` (WebSocket upgrade) on the realtime service (`:8085`). Public, like the seat map; a browser's `Origin`
must be the service itself or listed in `WS_ALLOWED_ORIGINS`. Server → client only, JSON text messages:

```json
{"type": "subscribed", "event_id": "0193…"}
{"type": "seats_changed", "event_id": "0193…", "seats": [{"seat_id": "0193…", "status": "held", "version": 3}]}
```

A correct client:

1. Connects and waits for `subscribed` — from then on no change is missed.
2. Loads the snapshot: `GET /v1/events/{id}/seats` on the booking API (every seat has `version`).
3. Applies an update to a seat only if its `version` is higher than the one it has. Updates that arrive before the snapshot are merged
   the same way, so the order of steps 2 and 3 does not matter, and duplicates are ignored.
4. On **any** close it did not ask for, reconnects with backoff + jitter and starts again at 1.

| Close | Meaning |
|---|---|
| 1001 going away | the replica is shutting down — reconnect (another replica answers) |
| 1008 policy violation | the client sent a data message; the endpoint accepts none |
| abnormal (no close frame) | the client fell behind (buffer full), stopped answering pings, or the network broke |
| HTTP 503 before upgrade | `WS_MAX_CONNECTIONS` reached or shutting down (`Retry-After`) |

Try it (with booking API + worker and realtime running; `websocat` or any WebSocket client):

```bash
websocat ws://localhost:8085/v1/events/<event-id>/seats/live
# in another terminal, place / confirm / cancel an order on that event and watch the updates
```

### Capacity

Measured with `make ws-fanout` (real binary, 10 000 connections on a dev machine — see [development.md](development.md#realtime-fan-out-test)):

| | idle | 10 000 connections | per connection |
|---|---|---|---|
| goroutines | 17 | 20 017 | 2 |
| heap in use | 3.5 MiB | 190 MiB | ~19 KiB |
| RSS | 15 MiB | 349 MiB | ~34 KiB |

One update reached all 10 000 clients in p50 52 ms, p99 88 ms (from producing to Kafka).

### Metrics (admin port `:9094`)

| Metric | Meaning |
|---|---|
| `realtime_connections` | Open WebSocket connections |
| `realtime_connections_opened_total`, `realtime_connections_closed_total{reason}` | `client_closed`, `slow_consumer`, `ping_timeout`, `write_failed`, `protocol_violation`, `shutdown` |
| `realtime_connections_rejected_total{reason}` | `max_connections`, `shutting_down`, `handshake` (bad origin, not a WebSocket request) |
| `realtime_slow_clients_dropped_total` | Clients cut off because their buffer was full — alert if it climbs |
| `realtime_messages_enqueued_total`, `realtime_subscribers`, `realtime_watched_events` | Fan-out volume |
| `realtime_feed_records_total{outcome}` | `published`, `ignored` (unknown type), `invalid` |
| `realtime_feed_delay_seconds` | Kafka record timestamp → fan-out (exemplars: trace ID of the change) |

Each record handled adds a span `fanout booking.v1.SeatsChanged` (attribute `realtime.receivers`) to the trace of the request that changed
the seats, under the relay's `publish` span — one per replica ([observability.md](observability.md#traces)).

## Flash sales

An event created with `"waiting_room": true` sells through a **waiting room**: buyers queue, are admitted at a fixed rate, and need an
**admission token** to place an order. Other events are unchanged.

```
POST /v1/events/{id}/queue            → {"status":"waiting","position":37,"estimated_wait_seconds":1}  + Retry-After: 1
GET  /v1/events/{id}/queue  (poll)    → {"status":"admitted","admission_token":"eyJ…","admission_expires_at":"…"}
POST /v1/orders  Admission-Token: eyJ… → 201 (without a valid token: 403)
```

### How admission works

State lives in Valkey, three keys per event sharing the hash tag `{event_id}`:

| Key | Type | Content |
|---|---|---|
| `booking:waiting-room:{id}:queue` | sorted set | user ID → join sequence number (first come, first served) |
| `booking:waiting-room:{id}:seq` | string | join counter |
| `booking:waiting-room:{id}:state` | hash | `admitted` (how many from the head are in), `window` (start of the current window), `used` |

One Lua script (atomic) joins and/or reads: time is cut into windows of `WAITING_ROOM_INTERVAL`; each window grants
`WAITING_ROOM_BATCH` admissions to the head of the queue. Admissions a window did not use are **lost** — a crowd that shows up after a
quiet period is still let in at the steady rate. Nobody is removed from the queue, so a user's rank never changes and "admitted" simply
means `rank < admitted`. Admission is computed on each call — there is no background job, and any number of API replicas share the
state; waiting clients poll after `Retry-After`, which keeps it moving. Keys expire when the event starts.

The admission token is an HS256 JWT (`aud = booking-admission`, `sub` = user, claim `event_id`, `ADMISSION_TOKEN_TTL`). `PlaceOrder` only
verifies the signature — no Valkey round-trip on the hot path. A user stays admitted: when the token expires, `GET …/queue` hands out a
new one. Access tokens and admission tokens share the signing key but not the audience, so neither is accepted in place of the other.

### Rate limit

Place order, confirm, cancel and join queue are limited **per user** by a token bucket in Valkey (`booking:rate-limit:user:<id>`,
fields `tokens` and `ts`): up to `RATE_LIMIT_BURST` requests at once, refilled at `RATE_LIMIT_PER_SECOND`. Every limited response carries
`RateLimit-Limit` and `RateLimit-Remaining`; an empty bucket answers **429** with `Retry-After`. Reads are not limited.

### Without Valkey

| Feature | Behaviour |
|---|---|
| Rate limit | **fails open** — requests pass, a WARN is logged (an outage must not take the API down) |
| Waiting room | 503 — nobody can be admitted without the queue; ordering seats of a waiting-room event still needs a token |
| `/readyz` | checks Valkey only with `HOLD_STRATEGY=redis`, where it is a hard dependency |
