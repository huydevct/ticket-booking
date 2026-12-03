#!/usr/bin/env bash
# Creates the production Secrets as SealedSecrets — encrypted with the production cluster's Sealed
# Secrets public key, so they can be committed; only that cluster's controller can decrypt them.
#
#   make seal-secrets                          # every unit whose files do not exist yet
#   make seal-secrets NAMES="cloudflared"      # only these units (existing files are replaced = rotation)
#
# Units. Generated here (random, never printed, never written in clear text):
#   app-secrets       booking-secrets (JWT_SECRET, INTERNAL_AUTH_SECRET) + payment-secrets
#                     (the same INTERNAL_AUTH_SECRET: payment verifies the tokens booking signs)  (ns ticket-booking)
#   booking-db        role password — sealed twice, for ticket-booking and ticket-booking-data
#   payment-db        idem
# Asked for (from Cloudflare / Grafana Cloud, docs/deployment.md › I3–I5), or taken from the environment:
#   cloudflared       TUNNEL_TOKEN                                         (ns infra)
#   r2-backup         R2_ACCESS_KEY_ID, R2_SECRET_ACCESS_KEY               (ns ticket-booking-data)
#   grafana-cloud     GRAFANA_CLOUD_OTLP_ENDPOINT, GRAFANA_CLOUD_INSTANCE_ID, GRAFANA_CLOUD_TOKEN (ns infra)
#
# ⚠ Rotating app-secrets logs every user out and is safe. Do not rotate
#   booking-db/payment-db alone once the database exists (docs/deployment.md › I10).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

CONTEXT=${CONTEXT:-k3s-home}
KUBECTL=${KUBECTL:-kubectl}
KUBESEAL=${KUBESEAL:-kubeseal}
APP=deploy/k8s/overlays/prod/secrets
DATA=deploy/k8s/data/prod/secrets
INFRA=deploy/platform/cloudflared/secrets # namespace infra: cloudflared and grafana-cloud (OTel Collector)
ALL="app-secrets booking-db payment-db cloudflared r2-backup grafana-cloud"
NAMES=${NAMES:-}

# Fail early: the controller must be reachable (its public key is fetched from the cluster).
"$KUBESEAL" --context "$CONTEXT" --controller-namespace kube-system --controller-name sealed-secrets-controller \
  --fetch-cert >/dev/null || { echo "cannot reach the Sealed Secrets controller in context $CONTEXT" >&2; exit 1; }

random() { head -c 48 /dev/urandom | base64 | tr -d '/+=\n' | head -c "$1"; }

ask() { # ask VAR "prompt" — keeps an exported value, otherwise reads it without echo
  local var=$1
  if [[ -z "${!var:-}" ]]; then
    read -r -s -p "$2: " "${var?}"
    echo >&2
  fi
  [[ -n "${!var}" ]] || { echo "$var is empty" >&2; exit 1; }
}

# seal <dir> <namespace> <name> <type> KEY=VALUE…  — the env file goes through a pipe, not argv/disk.
seal() {
  local dir=$1 ns=$2 name=$3 type=$4
  shift 4
  "$KUBECTL" create secret generic "$name" --namespace "$ns" --type "$type" --dry-run=client -o yaml \
    --from-env-file=<(printf '%s\n' "$@") |
    "$KUBESEAL" --context "$CONTEXT" --controller-namespace kube-system --controller-name sealed-secrets-controller \
      --format yaml >"$dir/$name.yaml"
  # Register the file in the directory's kustomization (once).
  grep -q -- "- $name.yaml" "$dir/kustomization.yaml" || sed -i "s/^resources: \[\]$/resources:/; \$a\\  - $name.yaml" "$dir/kustomization.yaml"
  echo "sealed $ns/$name → $dir/$name.yaml"
}

for n in $NAMES; do [[ " $ALL " == *" $n "* ]] || { echo "unknown unit $n (one of: $ALL)" >&2; exit 2; }; done

wanted() { # wanted <unit> <file>… : named explicitly, or (no names given) one of its files is missing
  local unit=$1 f
  shift
  if [[ -n "$NAMES" ]]; then [[ " $NAMES " == *" $unit "* ]]; return; fi
  for f in "$@"; do [[ -f "$f" ]] || return 0; done
  return 1
}

for name in $ALL; do
  case "$name" in
    app-secrets)
      wanted "$name" "$APP/booking-secrets.yaml" "$APP/payment-secrets.yaml" || continue
      internal=$(random 48)
      seal "$APP" ticket-booking booking-secrets Opaque "JWT_SECRET=$(random 64)" "INTERNAL_AUTH_SECRET=$internal"
      seal "$APP" ticket-booking payment-secrets Opaque "INTERNAL_AUTH_SECRET=$internal"
      ;;
    booking-db | payment-db)
      wanted "$name" "$APP/$name.yaml" "$DATA/$name.yaml" || continue
      user=${name%-db}
      password=$(random 40)
      # Same password on both sides: the app logs in with it, CloudNativePG sets it on the role.
      seal "$APP" ticket-booking "$name" kubernetes.io/basic-auth "username=$user" "password=$password"
      seal "$DATA" ticket-booking-data "$name" kubernetes.io/basic-auth "username=$user" "password=$password"
      ;;
    cloudflared)
      wanted "$name" "$INFRA/$name.yaml" || continue
      ask TUNNEL_TOKEN "Cloudflare Tunnel token (Zero Trust › Networks › Tunnels › ticket-booking › install command, after --token)"
      seal "$INFRA" infra cloudflared Opaque "TUNNEL_TOKEN=$TUNNEL_TOKEN"
      ;;
    r2-backup)
      wanted "$name" "$DATA/$name.yaml" || continue
      ask R2_ACCESS_KEY_ID "R2 Access Key ID"
      ask R2_SECRET_ACCESS_KEY "R2 Secret Access Key"
      seal "$DATA" ticket-booking-data r2-backup Opaque \
        "ACCESS_KEY_ID=$R2_ACCESS_KEY_ID" "SECRET_ACCESS_KEY=$R2_SECRET_ACCESS_KEY" "REGION=auto"
      ;;
    grafana-cloud)
      wanted "$name" "$INFRA/$name.yaml" || continue
      ask GRAFANA_CLOUD_OTLP_ENDPOINT "Grafana Cloud OTLP endpoint (https://otlp-gateway-….grafana.net/otlp)"
      ask GRAFANA_CLOUD_INSTANCE_ID "Grafana Cloud instance ID"
      ask GRAFANA_CLOUD_TOKEN "Grafana Cloud access policy token"
      seal "$INFRA" infra grafana-cloud Opaque "GRAFANA_CLOUD_OTLP_ENDPOINT=$GRAFANA_CLOUD_OTLP_ENDPOINT" \
        "GRAFANA_CLOUD_INSTANCE_ID=$GRAFANA_CLOUD_INSTANCE_ID" "GRAFANA_CLOUD_TOKEN=$GRAFANA_CLOUD_TOKEN"
      ;;
  esac
done
echo "done — review with git diff, then commit: Argo CD applies them, the controller decrypts them in the cluster"
