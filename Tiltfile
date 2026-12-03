# Local Kubernetes development: `make tilt-up` (creates the kind cluster if needed, then `tilt up`).
# UI: http://localhost:10350 — booking API http://localhost:30080/docs, realtime ws://localhost:30085.
# docs/kubernetes.md explains the layout; the same manifests deploy without Tilt via `make k8s-deploy`.

allow_k8s_contexts('kind-ticket-booking')  # never deploy to some other cluster by accident
update_settings(k8s_upsert_timeout_secs=600, max_parallel_updates=4)
# Tilt hides Secret values wherever they appear in logs. The local Secrets hold dev-only values
# (one is the user name "booking", which would be blanked out of every log line), so turn it off.
secret_settings(disable_scrub=True)

# ---- cluster add-ons (Helm: metrics-server, CloudNativePG operator, Redpanda) ------------------
# One idempotent Make target, shared with `make k8s-deploy`; it waits until everything is ready.
local_resource(
    'addons',
    cmd='make k8s-addons',
    deps=['deploy/helm'],
    labels=['infra'],
)

# ---- data services (namespace ticket-booking-data) ---------------------------------------------
k8s_yaml(kustomize('deploy/k8s/data/local'))
k8s_resource(
    new_name='postgres',
    objects=['pg:cluster', 'payment:database', 'booking-db:secret:ticket-booking-data',
             'payment-db:secret:ticket-booking-data', 'postgres:networkpolicy'],
    resource_deps=['addons'],  # the Cluster/Database kinds exist once the operator is installed
    labels=['infra'],
)
k8s_resource('valkey', objects=['valkey:networkpolicy'], resource_deps=['addons'], labels=['infra'])
k8s_resource(
    new_name='data-namespace',
    objects=['ticket-booking-data:namespace', 'redpanda:networkpolicy:ticket-booking-data'],
    labels=['infra'],
)

# ---- images -------------------------------------------------------------------------------------
# One image per service (Dockerfile); `only` keeps unrelated edits from triggering rebuilds.
# No live_update: distroless images have no shell, and a Go rebuild with a warm cache takes seconds.
for svc in ['booking', 'payment', 'realtime']:
    docker_build(
        'ticket-booking/' + svc,
        '.',
        build_args={'SERVICE': svc, 'VERSION': 'tilt'},
        only=['pkg', 'gen/go', 'services/' + svc],
        ignore=['**/*_test.go', 'services/*/internal/e2e', 'services/*/.env*'],
    )

# ---- services (namespace ticket-booking) --------------------------------------------------------
k8s_yaml(kustomize('deploy/k8s/overlays/local'))

# Migrations first; Tilt recreates the Jobs on every image change. Until a migration has run, the
# new pods of that service fail /readyz (schema check) — the same protection outside Tilt.
k8s_resource('booking-migrate', resource_deps=['postgres'], labels=['booking'])
k8s_resource('payment-migrate', resource_deps=['postgres'], labels=['payment'])

k8s_resource(
    'booking-api',
    resource_deps=['booking-migrate', 'valkey'],
    objects=['booking-api:horizontalpodautoscaler', 'booking-api:poddisruptionbudget', 'booking-api:networkpolicy'],
    links=[link('http://localhost:30080/docs', 'Swagger UI')],
    labels=['booking'],
)
k8s_resource('booking-worker', resource_deps=['booking-migrate', 'addons'], labels=['booking'])
k8s_resource(
    'payment-api',
    resource_deps=['payment-migrate'],
    objects=['payment-api:poddisruptionbudget', 'payment-api:networkpolicy'],
    labels=['payment'],
)
k8s_resource('payment-worker', resource_deps=['payment-migrate', 'addons'], labels=['payment'])
k8s_resource('mockbank', objects=['mockbank:networkpolicy'], labels=['payment'])
k8s_resource(
    'realtime',
    resource_deps=['addons'],
    objects=['realtime:horizontalpodautoscaler', 'realtime:poddisruptionbudget', 'realtime:networkpolicy'],
    links=[link('ws://localhost:30085/v1/events/{id}/seats/live', 'WebSocket')],
    labels=['realtime'],
)
