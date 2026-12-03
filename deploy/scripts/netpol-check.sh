#!/usr/bin/env bash
# Verifies the NetworkPolicies: starts a throw-away pod carrying a workload's label, tries one TCP
# connection, and compares the result with what the policies should allow. Exit 1 on any mismatch.
#   make k8s-netpol-check          (or: deploy/scripts/netpol-check.sh [kubectl args…])
set -euo pipefail
KUBECTL=("${KUBECTL:-kubectl}" "$@")
NS=ticket-booking
DATA=ticket-booking-data.svc.cluster.local
APP=ticket-booking.svc.cluster.local

# label  host  port  expected
CASES=(
  "booking-api    pg-rw.$DATA                5432 OPEN"
  "booking-api    valkey.$DATA               6379 OPEN"
  "booking-api    payment-api-headless.$APP  9090 BLOCKED"
  "booking-api    redpanda.$DATA             9093 BLOCKED"
  "booking-api    mockbank.$APP              9200 BLOCKED"
  "booking-api    1.1.1.1                    443  BLOCKED"
  "booking-worker payment-api-headless.$APP  9090 OPEN"
  "booking-worker redpanda.$DATA             9093 OPEN"
  "realtime       redpanda.$DATA             9093 OPEN"
  "realtime       pg-rw.$DATA                5432 BLOCKED"
  "payment-api    valkey.$DATA               6379 BLOCKED"
  "payment-worker mockbank.$APP              9200 OPEN"
  "mockbank       10.96.0.1                  443  BLOCKED"
)

fail=0
for c in "${CASES[@]}"; do
  read -r label host port want <<<"$c"
  # The pod must pass Pod Security "restricted", like every pod in the namespace.
  overrides=$(cat <<JSON
{"spec":{"automountServiceAccountToken":false,
 "securityContext":{"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}},
 "containers":[{"name":"probe","image":"busybox:1.37",
   "command":["sh","-c","nc -zw3 $host $port && echo OPEN || echo BLOCKED"],
   "securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}
JSON
)
  got=$("${KUBECTL[@]}" -n "$NS" run "netpol-$RANDOM" --rm -i --restart=Never --quiet --image=busybox:1.37 \
        --labels="app.kubernetes.io/name=$label" --overrides="$overrides" 2>/dev/null | tail -1)
  mark="ok  "
  if [[ "$got" != "$want" ]]; then mark="FAIL"; fail=1; fi
  printf '%s %-15s -> %-48s %-8s (want %s)\n' "$mark" "$label" "$host:$port" "$got" "$want"
done
exit $fail
