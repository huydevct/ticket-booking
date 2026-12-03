#!/usr/bin/env bash
# A two-minute tour of the system through its public API (make app-up first, or any running stack):
# an admin publishes an event, two buyers race for the same seat, the winner pays, the checkout saga
# runs over Kafka and the payment service, and the seat ends up sold.
#
#   make demo                                   # http://localhost:8000, admin promoted in compose's Postgres
#   API=http://localhost:30080 PROMOTE='bin/kubectl -n ticket-booking-data exec -i pg-1 -c postgres -- psql -d booking' scripts/demo.sh
#
# Needs curl only (no jq). Makes new users and a new event on every run; deletes nothing.
set -euo pipefail
cd "$(dirname "$0")/.."
API=${API:-http://localhost:8000}
WS=${WS:-ws://localhost:8085}
PROMOTE=${PROMOTE:-docker compose exec -T postgres psql -q -U booking -d booking}
RUN=$(date +%s)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
PASSWORD=demo-passw0rd!

bold=$'\e[1m' dim=$'\e[2m' green=$'\e[32m' red=$'\e[31m' reset=$'\e[0m'
step() { printf '\n%s▶ %s%s\n' "$bold" "$*" "$reset"; }
show() { printf '%s  %s%s\n' "$dim" "$*" "$reset"; }

# field <json> <name>: the first string or number value of "name" (flat enough for this API).
field() { grep -o "\"$2\":\(\"[^\"]*\"\|[0-9]*\)" <<<"$1" | head -1 | cut -d: -f2- | tr -d '"'; }

# req <method> <path> [token] [body] [extra curl args…] → prints "<status> <body>"
req() {
  local method=$1 path=$2 token=${3:-} body=${4:-}
  shift $(($# < 4 ? $# : 4))
  local args=(-s -w '\n%{http_code}' -X "$method" "$API$path" -H 'Content-Type: application/json')
  [[ -n $token ]] && args+=(-H "Authorization: Bearer $token")
  [[ -n $body ]] && args+=(-d "$body")
  local out
  out=$(curl "${args[@]}" "$@")
  printf '%s %s' "${out##*$'\n'}" "${out%$'\n'*}"
}

user() { # user <name> → access token
  local email="$1-$RUN@example.com" r
  r=$(req POST /v1/auth/register "" "{\"email\":\"$email\",\"password\":\"$PASSWORD\"}")
  [[ ${r%% *} == 201 ]] || { echo "register $email: $r" >&2; exit 1; }
  r=$(req POST /v1/auth/login "" "{\"email\":\"$email\",\"password\":\"$PASSWORD\"}")
  field "${r#* }" access_token
}

curl -fs -o /dev/null "$API/readyz" || { echo "the API is not reachable at $API — run: make app-up" >&2; exit 1; }

step "An admin creates a venue and an event with 10 seats, then publishes it"
user admin >/dev/null
$PROMOTE -c "UPDATE users SET role = 'admin' WHERE email = 'admin-$RUN@example.com'" >/dev/null
# The role goes into the access token at login: log in again after the promotion.
r=$(req POST /v1/auth/login "" "{\"email\":\"admin-$RUN@example.com\",\"password\":\"$PASSWORD\"}")
admin=$(field "${r#* }" access_token)
r=$(req POST /v1/venues "$admin" '{"name":"Demo Hall","address":"localhost"}')
venue=$(field "${r#* }" id)
starts=$(date -u -d '+30 days' +%Y-%m-%dT19:00:00Z 2>/dev/null || date -u -v+30d +%Y-%m-%dT19:00:00Z)
ends=$(date -u -d '+30 days' +%Y-%m-%dT22:00:00Z 2>/dev/null || date -u -v+30d +%Y-%m-%dT22:00:00Z)
r=$(req POST /v1/events "$admin" "{\"venue_id\":\"$venue\",\"currency\":\"VND\",\"name\":\"Demo Night $RUN\",\"starts_at\":\"$starts\",\"ends_at\":\"$ends\"}")
event=$(field "${r#* }" id)
req POST "/v1/events/$event/seats" "$admin" '{"rows":[{"section":"A","row":"1","from":1,"to":10,"price":500000}]}' >/dev/null
r=$(req POST "/v1/events/$event/publish" "$admin")
show "POST /v1/events/$event/publish → ${r%% *} ($(field "${r#* }" status))"

step "Alice and Bob both want seat A1-1 and press \"buy\" at the same moment"
alice=$(user alice)
bob=$(user bob)
r=$(req GET "/v1/events/$event/seats")
seat=$(field "${r#* }" id)
body="{\"event_id\":\"$event\",\"seat_ids\":[\"$seat\"]}"
req POST /v1/orders "$alice" "$body" -H "Idempotency-Key: alice-$RUN" >"$tmp/alice" &
req POST /v1/orders "$bob" "$body" -H "Idempotency-Key: bob-$RUN" >"$tmp/bob" &
wait
winner=""
for who in alice bob; do
  r=$(<"$tmp/$who")
  if [[ ${r%% *} == 201 ]]; then
    printf '  %s%-5s → 201 Created%s  order %s, seat held for 10 minutes\n' "$green" "$who" "$reset" "$(field "${r#* }" id)"
    winner=$who order=$(field "${r#* }" id)
  else
    printf '  %s%-5s → %s%s  %s\n' "$red" "$who" "${r%% *}" "$reset" "$(field "${r#* }" detail)"
  fi
done
[[ -n $winner ]] || { echo "nobody got the seat?" >&2; exit 1; }
token=$alice
[[ $winner == bob ]] && token=$bob

step "The same request again (a retry after a timeout) — same Idempotency-Key, same order, no second hold"
r=$(req POST /v1/orders "$token" "$body" -H "Idempotency-Key: $winner-$RUN")
show "POST /v1/orders → ${r%% *}, order $(field "${r#* }" id)"

step "$winner pays: 202 Accepted, then the checkout saga runs (outbox → Kafka → payment → bank → Kafka → booking)"
r=$(req POST "/v1/orders/$order/confirm" "$token")
show "POST /v1/orders/$order/confirm → ${r%% *}"
start=$(date +%s%N)
status=""
for _ in $(seq 120); do
  r=$(req GET "/v1/orders/$order" "$token")
  s=$(field "${r#* }" status)
  [[ $s != "$status" ]] && { status=$s; show "$(( ($(date +%s%N) - start) / 1000000 )) ms  status: $status"; }
  [[ $status == confirmed || $status == failed ]] && break
  sleep 0.25
done
[[ $status == confirmed ]] && printf '  %s✓ confirmed%s (the mock bank fails or hangs on purpose sometimes: the payment service retries)\n' "$green" "$reset"

step "The seat map now"
r=$(req GET "/v1/events/$event/seats")
printf '  '
while read -r st; do
  case $st in sold) printf '%s■%s ' "$red" "$reset" ;; held) printf '◧ ' ;; *) printf '%s□%s ' "$green" "$reset" ;; esac
done < <(grep -o '"status":"[a-z]*"' <<<"${r#* }" | cut -d'"' -f4)
printf '  %s(■ sold  □ available)%s\n\n' "$dim" "$reset"
echo "Explore more: $API/docs (Swagger UI) · live seat map: $WS/v1/events/$event/seats/live"
