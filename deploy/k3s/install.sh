#!/usr/bin/env bash
# Installs (or reconfigures / upgrades) k3s with deploy/k3s/config.yaml, pinned to K3S_VERSION, and
# gives your user a kubeconfig context `k3s-home`. Run it yourself:
#
#   sudo deploy/k3s/install.sh
#
# Re-running is safe: the k3s installer upgrades or restarts the service with the new config.
set -euo pipefail
K3S_VERSION=${K3S_VERSION:-v1.37.3+k3s1}
[[ $EUID -eq 0 ]] || { echo "run with sudo" >&2; exit 1; }
user=${SUDO_USER:?run with sudo from your own account}
home=$(getent passwd "$user" | cut -d: -f6)
cd "$(dirname "$0")"

echo "==> config → /etc/rancher/k3s/config.yaml"
install -D -m 0600 config.yaml /etc/rancher/k3s/config.yaml

echo "==> k3s $K3S_VERSION (installer of the same tag, not the moving get.k3s.io)"
curl -sfL "https://raw.githubusercontent.com/k3s-io/k3s/${K3S_VERSION}/install.sh" |
  INSTALL_K3S_VERSION="$K3S_VERSION" sh -s - server

echo "==> waiting for the node"
for _ in $(seq 60); do
  k3s kubectl get nodes 2>/dev/null | grep -q ' Ready' && break
  sleep 5
done
k3s kubectl get nodes

echo "==> kubeconfig for $user: context k3s-home"
mkdir -p "$home/.kube"
tmp=$(mktemp)
sed 's/: default$/: k3s-home/' /etc/rancher/k3s/k3s.yaml >"$tmp" # cluster, user and context are all named "default"
if [[ -f "$home/.kube/config" ]]; then
  cp "$home/.kube/config" "$home/.kube/config.bak-$(date +%Y%m%d%H%M%S)"
  # Drop an old k3s-home entry first, then merge (kind's contexts are kept).
  KUBECONFIG="$home/.kube/config" k3s kubectl config delete-context k3s-home >/dev/null 2>&1 || true
  KUBECONFIG="$home/.kube/config" k3s kubectl config delete-cluster k3s-home >/dev/null 2>&1 || true
  KUBECONFIG="$home/.kube/config" k3s kubectl config delete-user k3s-home >/dev/null 2>&1 || true
  KUBECONFIG="$home/.kube/config:$tmp" k3s kubectl config view --flatten >"$tmp.merged"
  mv "$tmp.merged" "$home/.kube/config"
else
  mv "$tmp" "$home/.kube/config"
fi
rm -f "$tmp"
chown -R "$user:" "$home/.kube"
chmod 600 "$home/.kube/config"
echo "done — as $user: kubectl config get-contexts   (k3s-home and kind-ticket-booking)"
