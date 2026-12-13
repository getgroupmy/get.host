#!/bin/bash
# Installs GET.host on a Linux server as a systemd service. Run it as root from a checkout of the
# repository, and again after "git pull" to update:
#   sudo ./scripts/install-linux.sh
#   sudo GETHOST_PORT=9000 ./scripts/install-linux.sh     (another port than 8000)
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "Run this script as root:  sudo $0"; exit 1; }
command -v systemctl >/dev/null || { echo "This installer needs systemd. Without it: build with \"make build\" and start bin/gethost yourself."; exit 1; }

REPO="$(cd "$(dirname "$0")/.." && pwd)"
DATA=/var/lib/gethost
UNIT=/etc/systemd/system/gethost.service
# sudo resets PATH: Go from go.dev lives in /usr/local/go/bin, snap packages in /snap/bin
export PATH="$PATH:/usr/local/go/bin:/snap/bin"
ROOT_HOME="$(getent passwd root 2>/dev/null | cut -d: -f6 || true)"
ROOT_HOME="${ROOT_HOME:-/root}"

# an update keeps the port the installed GET.host listens on, unless another one is asked for
PORT="${GETHOST_PORT:-}"
if [ -z "$PORT" ] && [ -f "$UNIT" ]; then
  PORT="$(sed -n 's/^ExecStart=.* -addr :\([0-9][0-9]*\).*$/\1/p' "$UNIT")"
fi
PORT="${PORT:-8000}"
case "$PORT" in *[!0-9]*) echo "GETHOST_PORT must be a port number, not \"$PORT\""; exit 1 ;; esac

if ! command -v docker >/dev/null; then
  command -v curl >/dev/null || { echo "Install curl (or Docker itself) first, then run this script again."; exit 1; }
  curl -fsSL https://get.docker.com | sh
fi
if ! command -v git >/dev/null; then
  if command -v apt-get >/dev/null; then apt-get update -y && apt-get install -y git
  elif command -v dnf >/dev/null; then dnf install -y git
  elif command -v yum >/dev/null; then yum install -y git
  else echo "Install git first, then run this script again."; exit 1
  fi
fi
command -v go >/dev/null || { echo "Install Go 1.26 or newer first (https://go.dev/dl/), then run this script again."; exit 1; }

# Built next to its destination and moved into place: the running binary cannot be written to.
# The build keeps its caches in root's home and does not ask git about the checkout, which may
# belong to another user.
VERSION="$(cd "$REPO" && git describe --tags --always 2>/dev/null || echo dev)"
if ! (cd "$REPO" && HOME="$ROOT_HOME" CGO_ENABLED=0 go build -buildvcs=false -ldflags "-s -w -X main.version=$VERSION" -o /usr/local/bin/gethost.new ./cmd/gethost); then
  echo "The build failed. GET.host needs Go 1.26 or newer (https://go.dev/dl/); this machine has: $(go version 2>/dev/null || echo unknown)"
  exit 1
fi
mv -f /usr/local/bin/gethost.new /usr/local/bin/gethost
mkdir -p "$DATA"
chmod 700 "$DATA"   # holds the database, deploy keys and backups

# Wants, not Requires: GET.host keeps running (and says so on its dashboard) while Docker is
# restarted or updated, instead of being stopped along with it.
cat > "$UNIT" <<UNIT
[Unit]
Description=GET.host
After=docker.service network-online.target
Wants=docker.service network-online.target

[Service]
ExecStart=/usr/local/bin/gethost -data $DATA -addr :$PORT
Environment=HOME=$ROOT_HOME
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/snap/bin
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

answers() {
  if command -v curl >/dev/null; then
    curl -fsS -o /dev/null "http://127.0.0.1:$PORT/healthz" 2>/dev/null
  else
    (exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null
  fi
}
started=""
for _ in $(seq 1 30); do
  if answers; then started=1; break; fi
  sleep 1
done
if [ -z "$started" ]; then
  echo "GET.host did not answer on port $PORT. Look at its log:  journalctl -u gethost -n 50 --no-pager"
  exit 1
fi
IP="$( (hostname -I 2>/dev/null || true) | awk '{print $1}')"
echo "GET.host is running on http://${IP:-localhost}:$PORT"
