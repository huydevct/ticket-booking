// Production load test: moderate, realistic traffic through the whole path a real user takes
// (Cloudflare → tunnel → Traefik → booking-api → PostgreSQL / Valkey / Kafka).
//
//   make loadtest-prod BASE_URL=https://api.example.org ADMIN_EMAIL=… ADMIN_PASSWORD=…
//
// Two scenarios run side by side:
//   browse  RATE req/s: list events, get the event, get its seat map (what most visitors do)
//   book    BOOK_RATE iterations/s: place an order for one available seat, then cancel it — seats are
//           held and released, nothing is paid, so the test can run again on the same event.
//           CHECKOUT=1 confirms instead (pays the mock bank, uses up seats).
//
// The test event: with ADMIN_EMAIL/ADMIN_PASSWORD (a user with the admin role) setup() creates a venue,
// an event with SEATS seats and publishes it; or pass EVENT_ID of a published event without a waiting room.
// Buyers: setup() registers USERS accounts, slowly — the Cloudflare rate limit on /v1/auth/ allows
// 20 requests per 10 s per IP (docs/deployment.md › I7).
//
// It stays far below the capacity of one node on purpose: it checks latency and error rates as a user
// sees them, not where the system breaks (that is loadtest/seat-contention.js, on a laptop).
import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter } from 'k6/metrics';

const BASE = (__ENV.BASE_URL || '').replace(/\/$/, '');
const RATE = parseInt(__ENV.RATE || '20', 10);
const BOOK_RATE = parseInt(__ENV.BOOK_RATE || '2', 10);
const DURATION = __ENV.DURATION || '3m';
const USERS = parseInt(__ENV.USERS || '10', 10);
const SEATS = parseInt(__ENV.SEATS || '200', 10);
const CHECKOUT = __ENV.CHECKOUT === '1';
const AUTH_PAUSE = parseFloat(__ENV.AUTH_PAUSE || '1.1'); // seconds between auth calls (rate limit)
const RUN = Date.now().toString(36);

// 409 = the seat was taken by another buyer between reading the map and ordering: an expected answer.
http.setResponseCallback(http.expectedStatuses({ min: 200, max: 299 }, 409));

export const options = {
  scenarios: {
    browse: {
      executor: 'constant-arrival-rate', exec: 'browse', rate: RATE, timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 10, maxVUs: 50,
    },
    book: {
      executor: 'constant-arrival-rate', exec: 'book', rate: BOOK_RATE, timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 5, maxVUs: 20,
    },
  },
  setupTimeout: '5m',
  summaryTrendStats: ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  thresholds: {
    http_req_failed: ['rate<0.01'],
    checks: ['rate>0.99'],
    'http_req_duration{name:events}': ['p(95)<500'],
    'http_req_duration{name:seat_map}': ['p(95)<500'],
    'http_req_duration{name:place_order}': ['p(95)<800'],
    'http_req_duration{name:cancel_order}': ['p(95)<800'],
  },
};

const seatTaken = new Counter('seat_taken_409');

const json = (body) => ({ headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
const withAuth = (token, extra = {}) => ({
  headers: Object.assign({ 'Content-Type': 'application/json', Authorization: `Bearer ${token}` }, extra),
});

function login(email, password) {
  const res = http.post(`${BASE}/v1/auth/login`, JSON.stringify({ email, password }),
    { headers: { 'Content-Type': 'application/json' }, tags: { name: 'login' } });
  if (res.status !== 200) fail(`login ${email}: ${res.status} ${res.body}`);
  return res.json('access_token');
}

function must(res, status, what) {
  if (res.status !== status) fail(`${what}: ${res.status} ${res.body}`);
  return res;
}

function createEvent(admin) {
  const a = withAuth(admin);
  const venue = must(http.post(`${BASE}/v1/venues`, JSON.stringify({ name: `k6 venue ${RUN}`, address: 'k6' }), a),
    201, 'create venue').json('id');
  const starts = new Date(Date.now() + 30 * 86400e3);
  const ends = new Date(starts.getTime() + 3 * 3600e3);
  const event = must(http.post(`${BASE}/v1/events`, JSON.stringify({
    venue_id: venue, currency: 'VND', name: `k6 load test ${RUN}`,
    starts_at: starts.toISOString(), ends_at: ends.toISOString(),
  }), a), 201, 'create event').json('id');
  const rows = [];
  for (let r = 1; r <= Math.ceil(SEATS / 20); r++) {
    rows.push({ section: 'A', row: String(r), from: 1, to: Math.min(20, SEATS - (r - 1) * 20), price: 100000 });
  }
  must(http.post(`${BASE}/v1/events/${event}/seats`, JSON.stringify({ rows }), a), 201, 'add seats');
  must(http.post(`${BASE}/v1/events/${event}/publish`, null, a), 200, 'publish');
  return event;
}

export function setup() {
  if (!BASE) fail('BASE_URL is required, e.g. https://api.example.org');
  let eventId = __ENV.EVENT_ID;
  if (!eventId) {
    if (!__ENV.ADMIN_EMAIL) fail('set EVENT_ID (a published event) or ADMIN_EMAIL + ADMIN_PASSWORD to create one');
    eventId = createEvent(login(__ENV.ADMIN_EMAIL, __ENV.ADMIN_PASSWORD));
    sleep(AUTH_PAUSE);
    console.log(`created event ${eventId} with ${SEATS} seats`);
  }
  const tokens = [];
  for (let i = 0; i < USERS; i++) {
    const creds = { email: `k6-${RUN}-${i}@example.com`, password: `k6-${RUN}-passw0rd!` };
    must(http.post(`${BASE}/v1/auth/register`, JSON.stringify(creds),
      { headers: { 'Content-Type': 'application/json' }, tags: { name: 'register' } }), 201, 'register');
    sleep(AUTH_PAUSE);
    tokens.push(login(creds.email, creds.password));
    sleep(AUTH_PAUSE);
  }
  return { eventId, tokens };
}

export function browse(data) {
  const r1 = http.get(`${BASE}/v1/events?limit=20`, { tags: { name: 'events' } });
  const r2 = http.get(`${BASE}/v1/events/${data.eventId}`, { tags: { name: 'event' } });
  const r3 = http.get(`${BASE}/v1/events/${data.eventId}/seats`, { tags: { name: 'seat_map' } });
  check(r1, { 'events 200': (r) => r.status === 200 });
  check(r2, { 'event 200': (r) => r.status === 200 });
  check(r3, { 'seat map 200': (r) => r.status === 200 });
}

export function book(data) {
  // Each iteration is one buyer; the per-user limit (2/s, burst 10) is per account, so spread over USERS.
  const token = data.tokens[(__VU * 7 + __ITER) % data.tokens.length];
  const map = http.get(`${BASE}/v1/events/${data.eventId}/seats`, { tags: { name: 'seat_map' } });
  if (!check(map, { 'seat map 200': (r) => r.status === 200 })) return;
  const free = map.json('items').filter((s) => s.status === 'available');
  if (free.length === 0) fail('no available seat left on the event (CHECKOUT=1 uses them up)');
  const seat = free[Math.floor(Math.random() * free.length)];

  const res = http.post(`${BASE}/v1/orders`, JSON.stringify({ event_id: data.eventId, seat_ids: [seat.id] }),
    Object.assign(withAuth(token, { 'Idempotency-Key': `k6-${RUN}-${__VU}-${__ITER}` }), { tags: { name: 'place_order' } }));
  if (res.status === 409) { seatTaken.add(1); return; }
  if (!check(res, { 'order 201': (r) => r.status === 201 })) return;
  const id = res.json('id');

  if (CHECKOUT) {
    const c = http.post(`${BASE}/v1/orders/${id}/confirm`, null, Object.assign(withAuth(token), { tags: { name: 'confirm_order' } }));
    check(c, { 'confirm 202': (r) => r.status === 202 });
    return;
  }
  const c = http.post(`${BASE}/v1/orders/${id}/cancel`, null, Object.assign(withAuth(token), { tags: { name: 'cancel_order' } }));
  check(c, { 'cancel 200': (r) => r.status === 200 });
}
