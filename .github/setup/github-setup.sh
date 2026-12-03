#!/usr/bin/env bash
# One-time GitHub setup for CI/CD (docs/deployment.md › H). Run it yourself, once, with the GitHub CLI
# logged in as a repository admin (`gh auth login`). Each step is safe to re-run.
#
#   .github/setup/github-setup.sh                 # repository from the current git remote, MODE=direct
#   MODE=pr .github/setup/github-setup.sh         # require pull requests instead
#   REPO=owner/name .github/setup/github-setup.sh
#
# MODE chooses how main is protected (re-run with the other mode to switch; the ruleset is replaced):
#   direct (default)  push straight to main. CI runs on every push; a red commit is not blocked but is
#                     never released (release.yml runs only after a green CI on that commit).
#                     Ruleset: no force-push, no deletion.               → ruleset-main-direct.json
#   pr                nothing reaches main without a pull request whose `ci-ok` passed, admins included;
#                     only the deploy key may push (release promote).     → ruleset-main.json
#
# What it does:
#   1. Actions: GITHUB_TOKEN read-only by default (workflows ask for more per job);
#      SHA_PINNING=true also makes GitHub reject any action not pinned to a commit SHA
#   2. Environment `prod`: you as required reviewer, deployments only from main
#   3. Deploy key with write access + its private half as the `prod` environment secret DEPLOY_KEY
#      (used by release.yml › promote to push the image references to main)
#   4. Ruleset on main, per MODE (above)
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
MODE=${MODE:-direct}
case "$MODE" in
  direct) ruleset=.github/setup/ruleset-main-direct.json ;;
  pr) ruleset=.github/setup/ruleset-main.json ;;
  *) echo "MODE must be direct or pr" >&2; exit 2 ;;
esac
REPO=${REPO:-$(gh repo view --json nameWithOwner --jq .nameWithOwner)}
echo "repository: $REPO, mode: $MODE"

echo "==> 1. Actions permissions"
gh api -X PUT "repos/$REPO/actions/permissions/workflow" \
  -f default_workflow_permissions=read -F can_approve_pull_request_reviews=false
# Our workflows already pin every action. The policy is opt-in because it also applies to actions
# that third-party actions call internally, which we do not control.
if [[ "${SHA_PINNING:-false}" == true ]]; then
  gh api -X PUT "repos/$REPO/actions/permissions" -F enabled=true -f allowed_actions=all -F sha_pinning_required=true
fi

echo "==> 2. Environment prod"
me=$(gh api user --jq .id)
gh api -X PUT "repos/$REPO/environments/prod" --input - <<JSON
{
  "reviewers": [{ "type": "User", "id": $me }],
  "deployment_branch_policy": { "protected_branches": false, "custom_branch_policies": true }
}
JSON
if ! gh api "repos/$REPO/environments/prod/deployment-branch-policies" --jq '.branch_policies[].name' | grep -qx main; then
  gh api -X POST "repos/$REPO/environments/prod/deployment-branch-policies" -f name=main -f type=branch >/dev/null
fi

echo "==> 3. Deploy key + DEPLOY_KEY secret"
if gh repo deploy-key list --repo "$REPO" | grep -q 'release-promote'; then
  echo "deploy key 'release-promote' exists (to rotate: delete it in Settings › Deploy keys, re-run)"
else
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  ssh-keygen -q -t ed25519 -N '' -C "release-promote@$REPO" -f "$tmp/key"
  gh repo deploy-key add "$tmp/key.pub" --repo "$REPO" --allow-write --title release-promote
  gh secret set DEPLOY_KEY --repo "$REPO" --env prod <"$tmp/key"
  echo "private key stored as secret only; local copy removed"
fi

echo "==> 4. Ruleset 'main' ($ruleset)"
id=$(gh api "repos/$REPO/rulesets" --jq '.[] | select(.name == "main") | .id')
if [[ -n "$id" ]]; then
  gh api -X PUT "repos/$REPO/rulesets/$id" --input "$ruleset" >/dev/null
else
  gh api -X POST "repos/$REPO/rulesets" --input "$ruleset" >/dev/null
fi
echo "done — check Settings › Rules, Environments, Deploy keys"
