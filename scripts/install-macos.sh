#!/bin/bash
# Installs GET.host on macOS (Apple silicon, e.g. Mac mini M4 Pro) as a launchd agent.
# Run from a checkout of the repository:  ./scripts/install-macos.sh
set -euo pipefail

LABEL="host.get.gethost"
PREFIX="${GETHOST_HOME:-$HOME/.gethost}"
PORT="${GETHOST_PORT:-8000}"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
REPO="$(cd "$(dirname "$0")/.." && pwd)"
export PATH="/opt/homebrew/bin:/usr/local/bin:$HOME/.orbstack/bin:$PATH"

say() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!!\033[0m  %s\n' "$*"; }

[ "$(uname -s)" = "Darwin" ] || { echo "This installer is for macOS. Use scripts/install-linux.sh on Linux."; exit 1; }
[ "$(uname -m)" = "arm64" ] || warn "Not an Apple silicon Mac — continuing anyway."

if ! command -v brew >/dev/null; then
  warn "Homebrew not found. Install it from https://brew.sh to get Go, git and a Docker runtime easily."
fi

# 1. Docker runtime
if ! command -v docker >/dev/null || ! docker info >/dev/null 2>&1; then
  warn "No running Docker engine found."
  echo "    Recommended on Apple silicon:  brew install --cask orbstack   (then open OrbStack once)"
  echo "    Alternatives:                  brew install --cask docker     (Docker Desktop)"
  echo "                                   brew install colima docker docker-compose && colima start --vm-type vz --cpu 6 --memory 16"
  read -r -p "Continue installing GET.host anyway? [y/N] " ans
  [[ "$ans" =~ ^[Yy]$ ]] || exit 1
else
  say "Docker $(docker version --format '{{.Server.Version}}') detected ($(docker info --format '{{.OperatingSystem}}'))"
fi
docker compose version >/dev/null 2>&1 || warn "docker compose plugin missing — needed for services and compose apps."
command -v git >/dev/null || { warn "git missing — installing Xcode command line tools"; xcode-select --install || true; }

# 2. Build
if ! command -v go >/dev/null; then
  say "Installing Go with Homebrew"
  brew install go
fi
say "Building GET.host for darwin/arm64"
mkdir -p "$PREFIX/bin" "$PREFIX/logs"
(cd "$REPO" && CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=$(git describe --tags --always 2>/dev/null || echo dev)" -o "$PREFIX/bin/gethost" ./cmd/gethost)

# 3. launchd agent (starts at login, restarts on crash)
say "Writing $PLIST"
mkdir -p "$HOME/Library/LaunchAgents"
cat > "$PLIST" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key>
  <array>
    <string>$PREFIX/bin/gethost</string>
    <string>-data</string><string>$PREFIX</string>
    <string>-addr</string><string>:$PORT</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:$HOME/.orbstack/bin:/Applications/Docker.app/Contents/Resources/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    <key>HOME</key><string>$HOME</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardOutPath</key><string>$PREFIX/logs/gethost.log</string>
  <key>StandardErrorPath</key><string>$PREFIX/logs/gethost.log</string>
</dict>
</plist>
PL

launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "$PLIST"
launchctl kickstart -k "gui/$(id -u)/$LABEL"
sleep 2

IP="$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || echo localhost)"
say "GET.host is running."
echo
echo "    Dashboard:   http://localhost:$PORT   (from other devices: http://$IP:$PORT)"
echo "    Logs:        tail -f $PREFIX/logs/gethost.log"
echo "    Data:        $PREFIX"
echo
echo "Recommended for an always-on Mac mini:"
echo "  • Keep it awake:            sudo pmset -a sleep 0 disksleep 0 autorestart 1 womp 1"
echo "  • Log in automatically:     System Settings → Users & Groups → Automatically log in as…"
echo "    (launchd agents and OrbStack/Docker Desktop start with your login session)"
echo "  • Start Docker at login:    OrbStack/Docker Desktop → Settings → Start at login"
echo "  • In GET.host: Servers → this Mac → Edit → set the address to $IP, then Start proxy."
