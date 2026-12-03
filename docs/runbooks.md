# Runbooks

What to do when production misbehaves. Each runbook has the same shape: **signal** (how you notice), **impact**, **diagnose**
(commands), **fix**, **verify**, **prevent**. The alerts' `runbook_url` points here.

The commands assume production (`k3s-home`); for the local cluster use `--context kind-ticket-booking`:

```bash
K="bin/kubectl --context k3s-home"
PSQL="$K -n ticket-booking-data exec -i pg-1 -c postgres -- psql -X -d booking"   # superuser, inside the primary pod
RPK="$K -n ticket-booking-data exec -i redpanda-0 -c redpanda -- rpk"
```

`pg-1` is the primary only while `pg` has one instance. Otherwise use
`$K -n ticket-booking-data get cluster pg -o jsonpath='{.status.currentPrimary}'`.

| Runbook | Typical signal |
|---|---|
| [First five minutes](#first-five-minutes) | Anything |
| [Site unreachable: tunnel or certificate](#site-unreachable-tunnel-or-certificate) | Cloudflare error page 1033 / 502 / 526, TLS error |
| [PostgreSQL primary down](#postgresql-primary-down) | 5xx and timeouts on every write, readiness probes failing |
| [Database full](#database-full) | `could not extend file` / `No space left on device`, writes fail, PostgreSQL restarts |
| [Outbox stuck](#outbox-stuck) | Alert `OutboxStuck`; checkouts stay `confirming`; seat maps stop updating |
| [Kafka consumer lag or dead letters](#kafka-consumer-lag-or-dead-letters) | Alerts `KafkaDeadLetters`, `KafkaConsumerRetrying`; checkouts slow or failing with `payment_timeout` |
| [Backups failing](#backups-failing) | `ContinuousArchiving=False`, no new backup |

Alerts:
- **Defined in:** `compose/observability/prometheus/rules/` (`slo.yml`, `ops.yml`), unit-tested with `make rules-test`.
- **Local stack:** Prometheus evaluates them.
- **Production:** the OTel Collector writes the metrics to Grafana Cloud. Loading the same rule files there is a manual step
  (not done yet): `mimirtool rules load compose/observability/prometheus/rules/*.yml` with the stack's Prometheus URL, its
  instance ID and a token with `rules:write`. Or recreate them in *Alerts & IRM* › *Alert rules*. Notifications go to the
  contact point you set there (e-mail is free).

## First five minutes

1. **What do users see?**
   - `curl -sI https://api.<domain>/v1/events` (status, `cf-ray` header = it went through Cloudflare).
   - `curl -s https://api.<domain>/readyz`.
2. **Overall state:**
   - `make prod-status`: Argo CD applications, pods, backups.
   - Anything not *Synced/Healthy*, any pod not *Running*, any restart count that grows?
3. **What changed?**
   - `git log -5 --oneline -- deploy/`: a promotion (new image digest) or a manifest change.
   - Argo CD UI › application › *History*.
   - If the trouble started with a deploy, **rollback first, investigate after**: `git revert <commit> && git push`. Argo CD applies
     it within 3 minutes. For speed, use *Refresh* on the application in the UI.
4. **Recent events:** `$K get events -A --sort-by=.lastTimestamp | tail -30` (OOMKilled, evictions, failed probes, failed mounts).
5. **The machine itself:**
   - `ssh` in, then `uptime`, `free -h`, `df -h /`, `systemctl status k3s`.
   - The node is a desktop too: a heavy local build can starve it.

## Site unreachable: tunnel or certificate

**Signal.** The browser shows a Cloudflare error page or a TLS error:

| What you see | Meaning |
|---|---|
| **1033** *Argo Tunnel error* | No `cloudflared` connector of the tunnel is connected to Cloudflare |
| **502** / **504** from Cloudflare | Tunnel up, but cloudflared cannot reach Traefik, or Traefik cannot reach the service |
| `404 page not found` (plain text) | Traefik answered, but no Ingress matches the host name |
| 503 `no available server` | The Ingress matches but the Service has no ready pod (see [PostgreSQL primary down](#postgresql-primary-down): readiness depends on the database) |
| Browser TLS error (`ERR_SSL_…`, certificate name mismatch) | Cloudflare's **edge** certificate: the host is not proxied (grey cloud) or the certificate is not issued yet / has lapsed |

**Impact.** Everything public (`api.`, `ws.`, `argocd.`) is down. Inside the cluster everything may be fine: workers keep processing
sagas and payments.

**Diagnose.**

```bash
$K -n infra get pods -l app.kubernetes.io/name=cloudflared        # 2 replicas, Ready?
$K -n infra logs deploy/cloudflared --tail=50                     # "Registered tunnel connection" = connected
$K -n kube-system get svc traefik                                 # ClusterIP, port 80
$K -n ticket-booking get ingress                                  # hosts = api.<domain>, ws.<domain>
```

Cloudflare dashboard 🖐: *Zero Trust* › *Networks* › *Tunnels* › `ticket-booking` → status *Healthy* and the connectors listed.
*Cloudflare status* (https://www.cloudflarestatus.com) for an outage on their side.

**Fix.**

| Log / state | Fix |
|---|---|
| `Unauthorized: Invalid tunnel secret` | The token in the SealedSecret is wrong or the tunnel was re-created: copy the token again (I3.2) and `make seal-secrets NAMES=cloudflared`, commit, push |
| `dial tcp …:7844: i/o timeout`, `failed to dial to edge with quic` | Outbound traffic blocked: the internet line, a router change, or `ufw` outgoing rules. cloudflared needs outbound UDP **and** TCP 7844 (it falls back to HTTP/2 over TCP) |
| Pods `CrashLoopBackOff` / `Pending` | `$K -n infra describe pod <pod>`: no Secret (SealedSecret not decrypted, see [deployment.md › I11](deployment.md#i11-troubleshooting)), node pressure |
| Connected, 502 | `$K -n infra exec deploy/cloudflared -- …` is not possible (distroless), so test from a debug pod: `$K run t --rm -it --image=curlimages/curl -n infra -- curl -sI http://traefik.kube-system.svc.cluster.local -H 'Host: api.<domain>'` |
| 404 | The *HTTP Host header* of the public hostname was overridden, or `make prod-config` was not applied to the Ingress hosts |
| Edge certificate | 🖐 *SSL/TLS* › *Edge Certificates*: Universal SSL *Active* for `*.<domain>`? DNS records `api`/`ws`/`argocd` **Proxied**? A first-level wildcard (`*.domain`) covers `api.domain` but not `a.b.domain` |

Certificates *inside* the cluster (cert-manager) are only for the barman-cloud plugin's gRPC endpoint. If they lapse, **backups**
break, not the site:
1. Check them with `$K get certificate -A` (all `READY=True`).
2. Read `$K -n cert-manager logs deploy/cert-manager`.
3. Renew by hand with `$K -n cnpg-system delete secret <secret of the certificate>`: cert-manager issues a new one.

**Verify.** The tunnel is *Healthy* in the dashboard; `curl -s https://api.<domain>/readyz` → `{"status":"ok"}`.

**Prevent.**
- 2 cloudflared replicas with a PDB: an upgrade or the loss of one pod is harmless.
- An external uptime check on `https://api.<domain>/readyz` (Grafana Cloud *Synthetic Monitoring*, free tier) alerts even when
  the machine itself is down. Internal alerts cannot do that.

## PostgreSQL primary down

**Signal.** Writes fail or hang; the APIs' readiness probes fail (`/readyz` checks the database); pods drop out of their Services;
`503 no available server`.

**Impact.** No orders, payments or logins. Reads that need the database fail too. Workers pause and resume by themselves.

**Measured** (`make k8s-chaos SCENARIO=postgres`, primary pod deleted without grace, kind, Phase 10):

| Cluster | `pg` Ready again | Errors seen by clients | Acknowledged writes lost |
|---|---|---|---|
| 1 instance (production shape) | 10.9–11.3 s | 1–6 s of errors, after up to ~7 s of hanging requests | 0 |
| 2 instances (failover to the standby) | 32–43 s | 16–19 s of errors | 0 |

With one instance, CloudNativePG recreates the pod on the same volume, and that was *faster* than a failover. A standby protects
against losing the **disk or the node**, not against a crashed pod.

**Diagnose.**

```bash
$K -n ticket-booking-data get cluster pg                 # STATUS, PRIMARY
$K -n ticket-booking-data get pods -l cnpg.io/cluster=pg
$K -n ticket-booking-data logs pg-1 -c postgres --tail=50
$K -n cnpg-system logs deploy/cnpg-cloudnative-pg --tail=50 | grep -i pg
```

**Fix.**
- Normally nothing to do: wait 15–30 s.
- If `pg-1` does not come back:
  - `Pending`: storage or node — `$K -n ticket-booking-data describe pod pg-1`.
  - `CrashLoopBackOff`: read the `postgres` logs. A full disk → [Database full](#database-full). Corrupt data or a lost volume →
    [deployment.md › I9 Disaster recovery](deployment.md#i9-disaster-recovery-the-disk-is-gone).
- Then check the outboxes: [Outbox stuck](#outbox-stuck). A relay that held a connection to the old pod is exactly how the
  problem appeared before `pkg/dbx`.

**Verify.** `cluster pg` *Cluster in healthy state*; the APIs' pods Ready; `/readyz` ok; outbox and sagas drain:
`$PSQL -c "SELECT status, count(*) FROM orders WHERE updated_at > now() - interval '1 hour' GROUP BY 1"`.

**Prevent.** The services give up on dead connections within seconds (`pkg/dbx`: TCP keepalive 10 s/5 s×3, `TCP_USER_TIMEOUT` 15 s,
pool ping timeout 2 s), so they recover as soon as the database is back. Clients should retry writes **with the same
`Idempotency-Key`**: in the chaos test, every acknowledged order was present afterwards and no seat was held twice.

## Database full

**Signal.**
- Writes fail with `could not extend file …: No space left on device`, or PostgreSQL stops with `PANIC: could not write to file
  "pg_wal/…"` and restarts in a loop.
- `df` on the host near 100 %.

**Impact.** No writes. With a full WAL volume PostgreSQL cannot even start.

**What "full" means here.**
- k3s stores volumes with **local-path**: a directory on the host's disk under `/var/lib/rancher/k3s/storage/`.
- The PVC size (10Gi) is **not enforced**. The database fills up when the **host disk** is full, and the same disk holds images,
  logs and your desktop's files.
- local-path cannot expand a volume either; the only lever is free space on the disk.

**Diagnose.**

```bash
df -h / /var/lib/rancher                                            # on the host
$K -n ticket-booking-data exec pg-1 -c postgres -- df -h /var/lib/postgresql/data
$PSQL -c "SELECT datname, pg_size_pretty(pg_database_size(datname)) FROM pg_database ORDER BY pg_database_size(datname) DESC"
$PSQL -c "SELECT count(*) AS wal_files, pg_size_pretty(sum(size)) FROM pg_ls_waldir()"
$PSQL -c "SELECT relname, pg_size_pretty(pg_total_relation_size(relid)) FROM pg_statio_user_tables ORDER BY pg_total_relation_size(relid) DESC LIMIT 10"
$K -n ticket-booking-data get cluster pg -o jsonpath='{.status.conditions[?(@.type=="ContinuousArchiving")]}'
```

**Usual causes, in order.**
1. **WAL piling up because archiving fails.** PostgreSQL keeps every WAL segment until it is archived to R2. Broken R2
   credentials, a full bucket or no internet → `pg_wal` grows without limit. Check `ContinuousArchiving` above.
2. **The host disk**: container images, logs, build caches, your own files.
3. **Data growth.** The tables that only grow:
   - `outbox_messages`: published rows are deleted after 72 h (`pkg/outbox`, `Retention`).
   - `inbox_messages` (processed message IDs for deduplication): **never cleaned up yet** (known gap). Rows older than the Kafka
     retention can be deleted safely, because a message older than that cannot be delivered again:
     `$PSQL -c "DELETE FROM inbox_messages WHERE processed_at < now() - interval '30 days'"` (same in `payment`).

**Fix.**
1. Free space on the host first, because it is the fastest:
   - `sudo k3s crictl rmi --prune` (unused images in k3s).
   - `docker system prune` (if Docker runs on the same machine).
   - `sudo journalctl --vacuum-size=500M`.
2. Archiving broken: fix it ([Backups failing](#backups-failing)). PostgreSQL then archives the backlog and recycles the segments
   by itself. **Never delete files in `pg_wal` by hand**: that corrupts the database.
3. Table bloat after a mass delete: `$PSQL -c "VACUUM (VERBOSE) outbox_messages"`. A plain `VACUUM` does not return space to the
   OS, but lets PostgreSQL reuse it; `VACUUM FULL` locks the table and needs free space equal to the table's size.
4. PostgreSQL does not start because the disk is full: free space on the host (step 1). The pod then starts by itself.
5. Not enough disk at all: a bigger disk is a [disaster-recovery](deployment.md#i9-disaster-recovery-the-disk-is-gone) style
   move. Restore from R2 onto the new disk.

**Verify.** `df` well below 80 %; the cluster is healthy; `pg_ls_waldir()` back to a few hundred MB; `ContinuousArchiving=True`.

**Prevent.**
- Alert on host disk usage > 80 % (node exporter metrics in Grafana Cloud, or a cron job with `df`).
- Alert on archiving: `ContinuousArchiving` false, or the last WAL archived more than 15 minutes ago.
- Keep the desktop's own data on another partition if you can.

## Outbox stuck

**Signal.**
- Alert `OutboxStuck`: `outbox_oldest_pending_age_seconds > 60` for 2 minutes.
- Orders stay `confirming`.
- Seat maps over WebSocket stop changing.
- `make k8s-chaos` fails with `relay stuck?`.

**Impact.**
- Booking commands (charge, refund) do not reach payment, and seat updates do not reach the realtime service.
- Nothing is lost: the rows wait in `outbox_messages`. But checkouts time out (`SAGA_STEP_TIMEOUT` × attempts) and fail with
  `payment_timeout`.

**Diagnose.**

```bash
$PSQL -c "SELECT count(*), now() - min(created_at) AS oldest FROM outbox_messages WHERE published_at IS NULL"
$K -n ticket-booking-data exec -i pg-1 -c postgres -- psql -X -d payment -c \
  "SELECT count(*), now() - min(created_at) AS oldest FROM outbox_messages WHERE published_at IS NULL"
$K -n ticket-booking logs deploy/booking-worker --since=15m | grep -i outbox
$PSQL -c "SELECT pid, state, wait_event, now() - state_change AS for, left(query, 60) FROM pg_stat_activity WHERE usename = 'booking'"
```

| Log | Meaning |
|---|---|
| `publish failed; rows stay in the outbox` + Kafka error | Redpanda unreachable: `$RPK cluster health`, `$K -n ticket-booking-data get pods -l app.kubernetes.io/name=redpanda` |
| `LISTEN connection lost; polling until it is back`, then **nothing** | The relay hangs on a database connection. A goroutine dump shows it: `$K -n ticket-booking port-forward deploy/booking-worker 9093` and `curl -s 'localhost:9093/debug/pprof/goroutine?debug=2' \| grep -A30 outbox` |
| No log at all, `advisory lock` not taken | Another relay holds the lock (one per database by design). With 1 worker replica that should not happen: look for a second worker pod |

**Fix.**
- **Kafka down:** fix Redpanda. The relay retries with back-off up to 10 s and catches up by itself, oldest first.
- **Relay hanging:** `$K -n ticket-booking rollout restart deployment/booking-worker` (or `payment-worker`). The new pod publishes
  the backlog within seconds; consumers deduplicate, so a re-published batch is harmless.

**Verify.** Both queries above return `0`; `outbox_oldest_pending_age_seconds` back to 0; orders move from `confirming`.

**Prevent.**
- Found in Phase 10: after a PostgreSQL failover, the relay stalled for 15+ minutes while the database was long back. pgxpool's
  liveness ping and the `LISTEN` connection waited on TCP connections to the deleted pod's IP. Packets to a vanished IP are dropped,
  not refused, so the kernel retried for ~15 minutes.
- Fixed in `pkg/dbx`: pool ping timeout, short TCP keepalive, `TCP_USER_TIMEOUT`. Before the fix: 2 stalls in 4 deletes with a
  standby. After: 0 in 7 (4 with a standby, 3 without); details in [kubernetes.md › Chaos](kubernetes.md#chaos-and-load-in-the-cluster).
- `make k8s-chaos SCENARIO=postgres` checks this (outboxes must drain within 1 minute).

## Kafka consumer lag or dead letters

**Signal.**
- Alert `KafkaDeadLetters`: a message reached `<topic>.<group>.dlq`.
- Alert `KafkaConsumerRetrying`: most messages are retried.
- Checkouts take long or end `failed` with `payment_timeout`.

**Consumers.**

| Group | Topic | Service | Retry / dead-letter topics |
|---|---|---|---|
| `payment-commands` | `payment.commands` | payment-worker | `payment.commands.payment-commands.retry` / `.dlq` |
| `booking-checkout-saga` | `payment.events` | booking-worker | `payment.events.booking-checkout-saga.retry` / `.dlq` |
| *(none: every replica reads everything)* | `booking.seat-events` | realtime | — (a missed update is fixed by the next one; clients reload the map on reconnect) |

**Diagnose.**

```bash
$RPK group list
$RPK group describe payment-commands          # LAG per partition; members (no member = no consumer running)
$RPK group describe booking-checkout-saga
$RPK topic consume payment.commands.payment-commands.dlq -n 5 -f '%k %v\n'   # what was dead-lettered (and why: see the logs)
$K -n ticket-booking logs deploy/payment-worker --since=30m | grep -iE 'retr|dead|error' | tail -20
```

| Picture | Meaning |
|---|---|
| Lag grows, group has **no members** | The worker is not running or cannot join: `$K -n ticket-booking get pods`, its logs |
| Lag grows, members present, `retried` high | The handler fails: its dependency (database, the bank behind payment) is failing. The retry topic delays each message by `KAFKA_CONSUMER_RETRY_DELAY` |
| Lag grows slowly, no errors | Not enough throughput: `kafka_consumer_handle_seconds` high (slow database?). More partitions plus more worker replicas would help: the partition count (`KAFKA_TOPIC_PARTITIONS`, 3) is the ceiling of parallelism |
| DLQ messages, `Permanent` error in the logs | A message the handler refuses for good (malformed, conflicting amount): a bug or bad data, not an outage |

**Fix.**
- Bring the worker or its dependency back; the lag drains by itself (at-least-once, idempotent handlers via the inbox).
- **Dead letters.** No automatic replay exists yet. The saga does not depend on them, though:
  - A checkout whose message was dead-lettered times out and is resolved by the saga itself: it asks payment, re-sends, or
    compensates (fail, release, refund).
  - A payment stuck `pending` is resolved by payment's reconciliation against the bank.
  - So a dead letter needs a **diagnosis** (why was it refused?), not a hurried replay.
- Lag after a long outage: let it drain. Watch `kafka_consumer_messages_total{outcome="ok"}` and `rpk group describe`.

**Verify.** `LAG` 0 on every partition; no new DLQ messages; `KafkaConsumerRetrying` resolved.

**Prevent.**
- Alert on the symptoms (the two alerts above, plus `OutboxStuck`).
- A direct lag metric is a known gap: the consumers export no lag. Redpanda can export consumer-group lag in its public metrics,
  but it is not scraped yet.

## Backups failing

**Signal.**
- `$K -n ticket-booking-data get cluster pg -o jsonpath='{.status.conditions}'` shows `ContinuousArchiving=False`.
- `make prod-status` lists no backup from the last 24 h.

**Impact.**
- No impact on users now.
- The recovery point gets older with every minute, and `pg_wal` grows ([Database full](#database-full)).

**Diagnose and fix.** [deployment.md › I8](deployment.md#i8-backups-and-the-restore-test) and
[I11](deployment.md#i11-troubleshooting).
- `$K -n ticket-booking-data logs pg-1 -c plugin-barman-cloud`.
- `AccessDenied` = R2 token or bucket. Rotate the token: `make seal-secrets NAMES=r2-backup`, commit, push.
- `Expected empty archive` = another cluster already archived into this `serverName` (I9.3).

**Verify.** `ContinuousArchiving=True`; `make pg-backup-now` completes; `make pg-restore-test` PASS.

**Prevent.** Monthly restore test (`make pg-restore-test`). A backup that was never restored is not a backup.
