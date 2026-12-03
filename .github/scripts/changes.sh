#!/usr/bin/env bash
# Decides what a CI run has to check, from the files changed since BASE.
#
#   .github/scripts/changes.sh <base-ref>     e.g. origin/main (pull request) or the previous commit (push)
#   .github/scripts/changes.sh                no base (first push, manual run): everything
#
# Prints (and appends to $GITHUB_OUTPUT when set):
#   modules=["services/booking",…]   Go modules to lint/test/vuln-check: changed ones + every module that
#                                     depends on them, transitively (a pkg change re-tests every service)
#   services=["booking",…]            service images to build and scan
#   proto=true|false                  .proto files or buf config changed
#
# A change to anything shared by every build (go.work, Makefile, linter config, the workflows
# themselves) selects everything. Static checks (hadolint, kubeconform, actionlint) are cheap and
# always run, so they are not decided here.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

base=${1:-}
mapfile -t all_modules < <(sed -n 's/^[[:space:]]*\.\/\(.*\)$/\1/p' go.work | sort)

if [[ -z "$base" ]] || ! git rev-parse --verify --quiet "$base^{commit}" >/dev/null; then
  echo "no usable base (${base:-none}): selecting everything" >&2
  files=(go.work)
else
  mapfile -t files < <(git diff --name-only "$(git merge-base "$base" HEAD)" HEAD)
fi

declare -A selected=()
everything=false proto=false docker=false
for f in "${files[@]}"; do
  case "$f" in
    go.work | go.work.sum | Makefile | .golangci.yml | .github/*) everything=true ;;
    proto/* | buf.yaml | buf.gen.yaml) proto=true; selected[gen/go]=1 ;;
    Dockerfile | .dockerignore) docker=true ;;
  esac
  for m in "${all_modules[@]}"; do
    [[ "$f" == "$m/"* ]] && selected[$m]=1
  done
done

if $everything; then
  proto=true docker=true
  for m in "${all_modules[@]}"; do selected[$m]=1; done
fi

# Add dependents until nothing changes: module A depends on B when A's go.mod mentions B's path.
module_path() { sed -n 's/^module //p' "$1/go.mod"; }
grew=true
while $grew; do
  grew=false
  for m in "${all_modules[@]}"; do
    [[ -n "${selected[$m]:-}" ]] && continue
    for dep in "${!selected[@]}"; do
      if grep -q "$(module_path "$dep") " "$m/go.mod"; then selected[$m]=1; grew=true; break; fi
    done
  done
done

modules=() services=()
for m in "${all_modules[@]}"; do
  [[ -n "${selected[$m]:-}" ]] || continue
  modules+=("$m")
  [[ "$m" == services/* ]] && services+=("${m#services/}")
done
if $docker; then services=(); for d in services/*/; do services+=("$(basename "$d")"); done; fi

# Module paths and service names are plain [a-z/-] names: no JSON escaping needed.
to_json() { local IFS=,; local quoted=("${@/#/\"}"); quoted=("${quoted[@]/%/\"}"); echo "[${quoted[*]}]"; }
out="modules=$(to_json "${modules[@]}")
services=$(to_json "${services[@]}")
proto=$proto"
echo "$out"
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then echo "$out" >>"$GITHUB_OUTPUT"; fi
