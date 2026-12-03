#!/usr/bin/env bash
# Prints the git SHA a service is deployed at in production: the newTag of its entry in
# deploy/k8s/overlays/prod/kustomization.yaml ("unreleased" before the first release).
#   .github/scripts/prod-tag.sh booking
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
# Entries are written by `kustomize edit set image` (keys sorted: digest, name, newName, newTag).
awk -v name="ticket-booking/$1" '
  $0 ~ "name: " name "$" { found = 1 }
  found && /newTag:/      { print $2; exit }
' deploy/k8s/overlays/prod/kustomization.yaml
