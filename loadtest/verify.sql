-- Correctness checks after a seat contention run. Every "must be" line has to hold.

\echo '--- outcome'
SELECT (SELECT count(*) FROM orders WHERE status = 'pending')            AS orders_won,
       (SELECT count(*) FROM order_items oi JOIN orders o ON o.id = oi.order_id
         WHERE o.status = 'pending')                                     AS seats_in_orders,
       (SELECT count(*) FROM seats WHERE status = 'held')                AS seats_held,
       (SELECT count(*) FROM seats WHERE status = 'available')           AS seats_available;

\echo '--- seats owned by more than one active order (must be 0 rows)'
SELECT oi.seat_id, count(*) AS orders
FROM order_items oi JOIN orders o ON o.id = oi.order_id
WHERE o.status IN ('pending', 'confirmed')
GROUP BY oi.seat_id
HAVING count(*) > 1;

\echo '--- held seats whose row does not point at the order that lists them (must be 0)'
SELECT count(*) AS mismatches
FROM seats s
WHERE s.status = 'held'
  AND NOT EXISTS (SELECT 1 FROM order_items oi WHERE oi.seat_id = s.id AND oi.order_id = s.order_id);

\echo '--- active orders that do not hold all of their seats (must be 0)'
SELECT count(*) AS broken_orders
FROM orders o
WHERE o.status = 'pending'
  AND (SELECT count(*) FROM order_items oi WHERE oi.order_id = o.id)
   <> (SELECT count(*) FROM seats s WHERE s.order_id = o.id AND s.status = 'held');
