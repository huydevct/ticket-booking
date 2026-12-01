// Flash sale: USERS buyers hit POST /v1/orders at the same moment, competing for a small number of seats.
// 70% want one random seat, 30% want two adjacent seats (overlapping multi-seat orders stress lock ordering).
//
// Run through loadtest/run.sh, which seeds the database, starts the API with the chosen hold strategy,
// runs this script and verifies correctness afterwards.
import http from 'k6/http';
import crypto from 'k6/crypto';
import encoding from 'k6/encoding';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const BASE = __ENV.BASE_URL || 'http://localhost:8000';
const SECRET = __ENV.JWT_SECRET;
const USERS = parseInt(__ENV.USERS || '5000', 10);
const STRATEGY = __ENV.STRATEGY || 'unknown';
const EVENT_ID = '00000000-0000-4000-9000-000000000002';

export const options = {
  scenarios: {
    flash_sale: { executor: 'per-vu-iterations', vus: USERS, iterations: 1, maxDuration: '3m' },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  thresholds: {
    checks: ['rate==1'], // every answer must be 201 (won) or 409 (seat taken) — never 5xx
    'http_req_duration{name:place_order}': ['p(99)<30000'], // makes k6 report this sub-metric
  },
};

const won = new Counter('orders_won');
const conflicts = new Counter('orders_conflict');

const b64url = (s) => encoding.b64encode(s, 'rawurl');
const userId = (i) => '00000000-0000-4000-8000-' + i.toString(16).padStart(12, '0');

// Minting tokens with the test secret avoids 5000 concurrent argon2 logins (19 MiB each),
// so the test measures seat holding only.
function accessToken(uid) {
  const now = Math.floor(Date.now() / 1000);
  const header = b64url(JSON.stringify({ alg: 'HS256', typ: 'JWT' }));
  const payload = b64url(JSON.stringify({
    sub: uid, role: 'user', iss: 'ticket-booking', aud: ['ticket-booking-api'],
    iat: now, nbf: now - 5, exp: now + 3600,
  }));
  const sig = crypto.hmac('sha256', SECRET, `${header}.${payload}`, 'base64rawurl');
  return `${header}.${payload}.${sig}`;
}

export function setup() {
  const res = http.get(`${BASE}/v1/events/${EVENT_ID}/seats`);
  if (res.status !== 200) throw new Error(`cannot load seats: ${res.status} ${res.body}`);
  return { seats: res.json('items').map((s) => s.id) };
}

export default function (data) {
  const seats = data.seats;
  const i = Math.floor(Math.random() * seats.length);
  const want = Math.random() < 0.7 ? [seats[i]] : [seats[i], seats[(i + 1) % seats.length]];

  const res = http.post(`${BASE}/v1/orders`, JSON.stringify({ event_id: EVENT_ID, seat_ids: want }), {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${accessToken(userId(__VU))}`,
      'Idempotency-Key': `vu-${__VU}`,
    },
    tags: { name: 'place_order' },
    responseCallback: http.expectedStatuses(201, 409),
  });

  check(res, { 'status is 201 or 409': (r) => r.status === 201 || r.status === 409 });
  if (res.status === 201) won.add(1);
  if (res.status === 409) conflicts.add(1);
}

export function handleSummary(data) {
  const m = data.metrics;
  const d = m['http_req_duration{name:place_order}'].values;
  const reqs = m.http_reqs.values;
  const line = (k, v) => `${k.padEnd(22)}${v}\n`;
  const fmt = (x) => `${x.toFixed(1)} ms`;
  const text =
    `\n=== seat contention: strategy=${STRATEGY}, buyers=${USERS}, seats=${__ENV.SEATS}\n` +
    line('orders won (201)', m.orders_won ? m.orders_won.values.count : 0) +
    line('conflicts (409)', m.orders_conflict ? m.orders_conflict.values.count : 0) +
    line('unexpected', `${((1 - m.checks.values.rate) * 100).toFixed(2)} %`) +
    line('throughput', `${reqs.rate.toFixed(0)} req/s`) +
    line('latency p50', fmt(d.med)) +
    line('latency p95', fmt(d['p(95)'])) +
    line('latency p99', fmt(d['p(99)'])) +
    line('latency max', fmt(d.max));
  return {
    stdout: text,
    [__ENV.SUMMARY || 'summary.json']: JSON.stringify(data, null, 2),
  };
}
