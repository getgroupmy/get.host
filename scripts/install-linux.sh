#!/bin/bash
# Installs GET.host on a Linux server as a systemd service (run as root from a repository checkout).
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root"; exit 1; }
REPO="$(cd "$(dirname "$0")/.." && pwd)"
DATA=/var/lib/gethost
command -v docker >/dev/null || curl -fsSL https://get.docker.com | sh
command -v git >/dev/null || (apt-get update -y && apt-get install -y git)
command -v go >/dev/null || { echo "Install Go 1.26 or newer first (https://go.dev/dl/)"; exit 1; }
# built next to its destination and moved into place: the running binary cannot be written to
if ! (cd "$REPO" && CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=$(git describe --tags --always 2>/dev/null || echo dev)" -o /usr/local/bin/gethost.new ./cmd/gethost); then
  echo "The build failed. GET.host needs Go 1.26 or newer (https://go.dev/dl/); this machine has: $(go version 2>/dev/null || echo unknown)"
  exit 1
fi
mv -f /usr/local/bin/gethost.new /usr/local/bin/gethost
mkdir -p "$DATA"
chmod 700 "$DATA"   # holds the database, deploy keys and backups
cat > /etc/systemd/system/gethost.service <<UNIT
[Unit]
Description=GET.host
After=docker.service network-online.target
Wants=network-online.target
Requires=docker.service

[Service]
ExecStart=/usr/local/bin/gethost -data $DATA -addr :8000
Restart=always
RestartSec=3
# GET.host winds down what it started when it is asked to stop: only it gets the signal, and it
# gets a minute for that.
KillMode=mixed
TimeoutStopSec=60

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable gethost
systemctl restart gethost   # also picks up a new build when this script is run again
echo "GET.host is running on http://$(hostname -I | awk '{print $1}'):8000"
