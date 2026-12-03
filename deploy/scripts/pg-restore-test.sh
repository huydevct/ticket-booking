#!/usr/bin/env bash
# Restore test: bootstraps a throw-away cluster `pg-restore` from the object-store backups of `pg`
# (latest base backup + every archived WAL segment), compares the row count of every table of both
# databases with the live cluster, prints how long the restore took, then deletes it.
#
#   make pg-restore-test                     (production: context k3s-home)
#   CONTEXT=kind-… deploy/scripts/pg-restore-test.sh
#   KEEP=1 …                                 keep pg-restore afterwards (delete it yourself)
#
# Counts may differ for tables written in the last minutes: the restore stops at the last *archived*
# WAL segment (archive_timeout, 5 min). Run `make pg-backup-now` first for an exact comparison of an
# idle system.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
CONTEXT=${CONTEXT:-k3s-home}
KUBECTL=${KUBECTL:-kubectl}
NS=ticket-booking-data
k() { "$KUBECTL" --context "$CONTEXT" -n "$NS" "$@"; }

# shellcheck disable=SC2329 # called by the EXIT trap
cleanup() {
  if [[ "${KEEP:-}" != 1 ]]; then
    k delete cluster pg-restore --ignore-not-found --wait=false >/dev/null && echo "pg-restore deleted"
  fi
}
trap cleanup EXIT

start=$(date +%s)
echo "==> creating pg-restore from the backups of pg"
# Restore from the folder pg archives into now (changes after a disaster recovery).
from=$(k get cluster pg -o jsonpath='{.spec.plugins[0].parameters.serverName}')
echo "    backups of serverName ${from:=pg}"
sed "s/^\( *serverName:\) pg$/\1 $from/" deploy/k8s/data/prod/restore-test/cluster.yaml | k apply -f - >/dev/null
k wait cluster/pg-restore --for=condition=Ready --timeout=30m
echo "restored in $(($(date +%s) - start))s"

# Exact row counts of every table in the public schema (statistics are empty on a fresh restore).
counts() { # counts <cluster> <database>
  printf '%s\n' \
    "SELECT format('SELECT %L AS t, count(*) FROM public.%I', table_name, table_name)" \
    "FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name \\gexec" |
    k exec -i "$1-1" -c postgres -- psql -X -q -A -t -F ' ' -d "$2"
}

status=0
for db in booking payment; do
  echo "==> $db"
  live=$(counts pg "$db")
  restored=$(counts pg-restore "$db")
  printf '%-32s %10s %10s\n' table live restored
  join -a1 -a2 -e MISSING -o 0,1.2,2.2 <(sort <<<"$live") <(sort <<<"$restored") |
    while read -r table l r; do
      mark=""
      [[ "$r" == MISSING ]] && mark="  ← missing in the restore"
      [[ "$l" != "$r" && "$r" != MISSING ]] && mark="  ← differs (recent writes?)"
      printf '%-32s %10s %10s%s\n' "$table" "$l" "$r" "$mark"
    done
  # Tables of the live database absent from the restore.
  if [[ -n "$(join -v1 <(sort <<<"$live") <(sort <<<"$restored"))" ]]; then status=1; fi
  [[ -n "$restored" ]] || status=1
done
[[ $status -eq 0 ]] && echo "PASS: every table restored" || echo "FAIL: tables missing in the restore"
exit $status
