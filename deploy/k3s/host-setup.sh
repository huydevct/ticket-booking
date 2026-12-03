#!/usr/bin/env bash
# Prepares this machine to be an always-on server. Run it yourself, once:
#
#   sudo LAN=192.168.31.0/24 deploy/k3s/host-setup.sh
#
# 1. Never suspend/hibernate (a sleeping server is a down site).
# 2. Firewall (ufw): deny incoming by default; SSH from the LAN only; k3s pod/service networks allowed
#    (pods talk to the API server and kubelet through the host). Outgoing stays open (cloudflared,
#    GitHub, GHCR, R2, Grafana Cloud).
# 3. Show what listens on 80/443/6443/10250, to spot conflicts.
# Not scriptable — do it by hand (docs/deployment.md › I1): BIOS "Restore on AC power loss" = Power On,
# and in GNOME Settings › Power: Automatic Suspend = Off.
# Undo: docs/deployment.md › "Shut everything down".
set -euo pipefail
[[ $EUID -eq 0 ]] || { echo "run with sudo" >&2; exit 1; }
LAN=${LAN:?set LAN to your local network, e.g. LAN=192.168.31.0/24}

echo "==> 1. no suspend / hibernate"
systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target

echo "==> 2. ufw"
command -v ufw >/dev/null || apt-get install -y ufw
ufw default deny incoming
ufw default allow outgoing
ufw allow from "$LAN" to any port 22 proto tcp comment 'SSH from LAN'
ufw allow from 10.42.0.0/16 comment 'k3s pods'
ufw allow from 10.43.0.0/16 comment 'k3s services'
ufw --force enable
ufw status verbose

echo "==> 3. listeners on 80/443/6443/10250"
ss -ltnp | awk 'NR == 1 || $4 ~ /:(80|443|6443|10250)$/'
