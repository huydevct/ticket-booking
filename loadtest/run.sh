#!/usr/bin/env bash
# Seat contention load test for one hold strategy.
#
#   loadtest/run.sh <conditional|pessimistic|redis>
#
# Env: USERS (default 5000), SEATS (100), DB_CONNS (20), K6_IMAGE.
# !!! Wipes the local dev database (see seed.sql). Needs `make up`, `make migrate-up`, `make build-bin`. !!!
set -euo pipefail

STRATEGY=${1:?usage: loadtest/run.sh <conditional|pessimistic|redis>}
USERS=${USERS:-5000}
SEATS=${SEATS:-100}
DB_CONNS=${DB_CONNS:-20}
K6_IMAGE=${K6_IMAGE:-grafana/k6:1.8.3}

ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT="$ROOT/loadtest/results"
mkdir -p "$OUT"
SECRET="loadtest-only-secret-0123456789abcdef0123"
PSQL=(docker compose -f "$ROOT/compose.yaml" exec -T postgres psql -U booking -d booking -v ON_ERROR_STOP=1 -q)

if curl -s -o /dev/null localhost:8000/healthz; then
  echo "port 8000 is in use — stop the running API first" >&2
  exit 1
fi

echo "==> seeding $USERS buyers and $SEATS seats"
"${PSQL[@]}" -v users="$USERS" -v seats="$SEATS" < "$ROOT/loadtest/seed.sql"
docker compose -f "$ROOT/compose.yaml" exec -T valkey valkey-cli FLUSHALL > /dev/null

# The seat contention test never confirms orders, so the payment service need not run
# (the gRPC connection is lazy); PAYMENT_ADDR only has to be set.
echo "==> starting booking-api (HOLD_STRATEGY=$STRATEGY, DATABASE_MAX_CONNS=$DB_CONNS)"
DATABASE_URL="postgres://booking:booking@localhost:5432/booking?sslmode=disable" \
JWT_SECRET="$SECRET" \
HOLD_STRATEGY="$STRATEGY" \
VALKEY_URL="redis://localhost:16379/0" \
PAYMENT_ADDR="localhost:9090" INTERNAL_AUTH_SECRET="$SECRET" \
DATABASE_MAX_CONNS="$DB_CONNS" \
LOG_LEVEL=warn DOCS_ENABLED=false \
  "$ROOT/dist/booking-api" > "$OUT/api-$STRATEGY.log" 2>&1 &
API_PID=$!
trap 'kill $API_PID 2>/dev/null || true' EXIT
for _ in $(seq 50); do curl -sf -o /dev/null localhost:8000/readyz && break; sleep 0.2; done

echo "==> running k6 ($K6_IMAGE)"
docker run --rm --network host --user "$(id -u):$(id -g)" \
  -v "$ROOT/loadtest:/scripts" \
  -e JWT_SECRET="$SECRET" -e USERS="$USERS" -e SEATS="$SEATS" -e STRATEGY="$STRATEGY" \
  -e SUMMARY="/scripts/results/summary-$STRATEGY.json" \
  "$K6_IMAGE" run --quiet /scripts/seat-contention.js

echo "==> verifying correctness"
"${PSQL[@]}" < "$ROOT/loadtest/verify.sql"
echo "==> server errors logged: $(grep -c '"level":"ERROR"' "$OUT/api-$STRATEGY.log" || true)"
