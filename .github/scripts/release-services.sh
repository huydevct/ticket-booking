#!/usr/bin/env bash
# Which services a release must build: those that changed since the commit production runs for
# that service (prod-tag.sh), not since the previous push. A release that was cancelled or never
# approved is therefore picked up by the next one instead of being lost.
#
# Prints services=["booking",…] (and appends it to $GITHUB_OUTPUT when set).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
here=.github/scripts

selected=()
for dir in services/*/; do
  svc=$(basename "$dir")
  tag=$("$here/prod-tag.sh" "$svc")
  if ! git rev-parse --verify --quiet "${tag:-none}^{commit}" >/dev/null; then
    echo "$svc: production at '${tag:-none}' (not a commit here) → build" >&2
    selected+=("$svc")
  elif "$here/changes.sh" "$tag" 2>/dev/null | grep '^services=' | grep -q "\"$svc\""; then
    echo "$svc: changed since ${tag::12} → build" >&2
    selected+=("$svc")
  else
    echo "$svc: unchanged since ${tag::12}" >&2
  fi
done

json="[$(printf '"%s",' "${selected[@]}" | sed 's/,$//')]"
[[ ${#selected[@]} -eq 0 ]] && json='[]'
echo "services=$json"
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then echo "services=$json" >>"$GITHUB_OUTPUT"; fi
