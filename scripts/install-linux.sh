#!/bin/bash
# Installs GET.host on a Linux server as a systemd service (run as root from a repository checkout).
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }
REPO="$(cd "$(dirname "$0")/.." && pwd)"
DATA=/var/lib/gethost
command -v docker >/dev/null || curl -fsSL https://get.docker.com | sh
command -v git >/dev/null || (apt-get update -y && apt-get install -y git)
command -v go >/dev/null || { echo "Install Go 1.22+ first (https://go.dev/dl/)"; exit 1; }
(cd "$REPO" && CGO_ENABLED=0 go build -o /usr/local/bin/gethost ./cmd/gethost)
mkdir -p "$DATA"
cat > /etc/systemd/system/gethost.service <<UNIT
[Unit]
Description=GET.host
After=docker.service network-online.target
Requires=docker.service

[Service]
ExecStart=/usr/local/bin/gethost -data $DATA -addr :8000
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now gethost
echo "GET.host is running on http://$(hostname -I | awk '{print $1}'):8000"
