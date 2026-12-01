-- Fixtures for the seat contention load test.
-- !!! WIPES all booking data in the target database. Only run against the local dev database. !!!
--
-- psql variables: :users (number of buyers), :seats (number of seats).
-- Users get deterministic IDs so the k6 script can mint access tokens for them without logging in.

TRUNCATE users, refresh_tokens, venues, events, seats, orders, order_items CASCADE;

INSERT INTO users (id, email, password_hash, role, created_at, updated_at)
SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid,
       'load' || i || '@example.com', 'not-a-real-hash', 'user', now(), now()
FROM generate_series(1, :users) AS i;

INSERT INTO venues (id, name, address, created_at, updated_at)
VALUES ('00000000-0000-4000-9000-000000000001', 'Load Test Arena', 'localhost', now(), now());

INSERT INTO events (id, venue_id, name, description, starts_at, ends_at, currency, status, published_at, created_at, updated_at)
VALUES ('00000000-0000-4000-9000-000000000002', '00000000-0000-4000-9000-000000000001', 'Flash Sale', '',
        now() + interval '30 days', now() + interval '30 days 3 hours', 'VND', 'published', now(), now(), now());

INSERT INTO seats (id, event_id, section, row_label, number, price_amount, status, created_at)
SELECT gen_random_uuid(), '00000000-0000-4000-9000-000000000002', 'A',
       ((i - 1) / 10 + 1)::text, (i - 1) % 10 + 1, 1000000, 'available', now()
FROM generate_series(1, :seats) AS i;

ANALYZE users, events, seats;

SELECT (SELECT count(*) FROM users) AS users, (SELECT count(*) FROM seats) AS seats;
