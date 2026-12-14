#!/bin/bash
# Installs GET.host on macOS (Apple silicon, e.g. Mac mini M4 Pro) as a launchd agent.
# Run from a checkout of the repository, and again after "git pull" to update:
#   ./scripts/install-macos.sh
#   GETHOST_PORT=9000 GETHOST_HOME=/Volumes/Data/gethost ./scripts/install-macos.sh
set -euo pipefail

LABEL="host.get.gethost"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
REPO="$(cd "$(dirname "$0")/.." && pwd)"
export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin:$HOME/.orbstack/bin:$HOME/.docker/bin:$PATH"

say() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!!\033[0m  %s\n' "$*"; }

[ "$(uname -s)" = "Darwin" ] || { echo "This installer is for macOS. Use scripts/install-linux.sh on Linux."; exit 1; }
if [ "$(id -u)" = 0 ]; then
  echo "Run this script without sudo, as the user who is logged in at the Mac: GET.host runs in that"
  echo "user's session, next to OrbStack or Docker Desktop, and keeps its files in that user's home."
  exit 1
fi

# An update keeps the folder and the port of the installed GET.host, unless others are asked for.
installed() {
  [ -f "$PLIST" ] || return 0
  sed -n "/<string>$1<\/string>/{s|.*<string>$1</string><string>\(.*\)</string>.*|\1|p;q;}" "$PLIST"
}
PREFIX="${GETHOST_HOME:-$(installed -data)}"
PREFIX="${PREFIX:-$HOME/.gethost}"
# Docker separates the parts of a mount with ":", ssh reads % and $ as placeholders, and & < > would
# have to be written differently in the launchd file below. Spaces and apostrophes are fine.
case "$PREFIX" in
  *:*|*\"*|*\\*|*%*|*\$*|*\&*|*\<*|*\>*|*[[:cntrl:]]*)
    echo "GET.host cannot keep its files in \"$PREFIX\": choose a folder without : \" \\ % \$ & < > in its name"
    echo "(GETHOST_HOME=/some/folder ./scripts/install-macos.sh)."
    exit 1 ;;
esac
case "$PREFIX" in /*) ;; *) echo "GETHOST_HOME must be a full path starting with /, not \"$PREFIX\""; exit 1 ;; esac
PORT="${GETHOST_PORT:-$(installed -addr)}"
PORT="${PORT##*:}"
PORT="${PORT:-8000}"
case "$PORT" in *[!0-9]*) echo "GETHOST_PORT must be a port number, not \"$PORT\""; exit 1 ;; esac
[ "$(uname -m)" = "arm64" ] || warn "Not an Apple silicon Mac — continuing anyway."

if ! command -v brew >/dev/null; then
  warn "Homebrew not found. Install it from https://brew.sh to get Go, git and a Docker runtime easily."
fi

# 1. Docker runtime
if ! command -v docker >/dev/null || ! docker info >/dev/null 2>&1; then
  warn "No running Docker engine found."
  echo "    Recommended on Apple silicon:  brew install --cask orbstack   (then open OrbStack once)"
  echo "    Alternatives:                  brew install --cask docker     (Docker Desktop)"
  echo "                                   Colima, with Docker's command line tools from Homebrew:"
  echo "                                     brew install colima docker docker-compose docker-buildx"
  echo "                                     mkdir -p ~/.docker/cli-plugins   # where Docker looks for its plugins"
  echo "                                     ln -sfn \"\$(brew --prefix)/bin/docker-compose\" ~/.docker/cli-plugins/docker-compose"
  echo "                                     ln -sfn \"\$(brew --prefix)/bin/docker-buildx\" ~/.docker/cli-plugins/docker-buildx"
  echo "                                     colima start --vm-type vz --cpu 4 --memory 8   # its defaults, 2 CPUs and 2 GB, are small for builds"
  echo "                                   (Colima shares only your home folder with containers: keep GET.host's files there)"
  read -r -p "Continue installing GET.host anyway? [y/N] " ans
  [[ "$ans" =~ ^[Yy]$ ]] || exit 1
else
  say "Docker $(docker version --format '{{.Server.Version}}') detected ($(docker info --format '{{.OperatingSystem}}'))"
fi
# Homebrew puts Docker's plugins where Docker does not look for them: link them into ~/.docker/cli-plugins
plugin_hint() {
  if command -v brew >/dev/null; then
    echo "    brew install docker-$1 && mkdir -p ~/.docker/cli-plugins && ln -sfn \"\$(brew --prefix)/bin/docker-$1\" ~/.docker/cli-plugins/docker-$1"
  fi
}
if command -v docker >/dev/null; then
  docker compose version >/dev/null 2>&1 || { warn "docker compose plugin missing — needed for services and compose apps."; plugin_hint compose; }
  docker buildx version >/dev/null 2>&1 || { warn "docker buildx plugin missing — without it Docker builds images with its old builder."; plugin_hint buildx; }
fi
# /usr/bin/git exists on every Mac; it only works once the command line tools are installed
git --version >/dev/null 2>&1 || { warn "git is not usable yet — installing the Xcode command line tools (needed to deploy from git)"; xcode-select --install || true; }

# 2. Build
if ! command -v go >/dev/null; then
  if ! command -v brew >/dev/null; then
    echo "Go is needed to build GET.host. Install it from https://go.dev/dl/ (or install Homebrew) and run this script again."
    exit 1
  fi
  say "Installing Go with Homebrew"
  brew install go
fi
# GET.host may have updated itself to a release newer than this checkout: building the checkout would
# take that back. Release parts are compared (v0.2.0-3-gabc1234 is 0.2.0); builds that are no release
# compare with nothing.
release_part() { echo "$1" | sed -n 's/^v\{0,1\}\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\).*/\1/p'; }
release_newer() { # $1 is a later release than $2
  local i x y
  for i in 1 2 3; do
    x=$(echo "$1" | cut -d. -f$i); y=$(echo "$2" | cut -d. -f$i)
    [ "$x" -gt "$y" ] && return 0
    [ "$x" -lt "$y" ] && return 1
  done
  return 1
}
refuse_downgrade() { # $1 the installed binary, $2 the version this checkout builds
  local have new
  [ -x "$1" ] || return 0
  have=$(release_part "$("$1" version 2>/dev/null | awk '{print $2}')")
  new=$(release_part "$2")
  if [ -n "$have" ] && [ -n "$new" ] && release_newer "$have" "$new" && [ "${GETHOST_ALLOW_DOWNGRADE:-}" != 1 ]; then
    echo "GET.host $have is installed, and this checkout builds $2: that would go back to an older version."
    echo "Bring the checkout up to date (git pull) and run this script again."
    echo "To go back on purpose: GETHOST_ALLOW_DOWNGRADE=1 $0"
    exit 1
  fi
}
VERSION="$(cd "$REPO" && git describe --tags --always 2>/dev/null || echo dev)"
refuse_downgrade "$PREFIX/bin/gethost" "$VERSION"

say "Building GET.host for darwin/$(uname -m)"
mkdir -p "$PREFIX/bin" "$PREFIX/logs"
chmod 700 "$PREFIX"   # holds the database, deploy keys and backups
# built next to its destination and moved into place, so a running GET.host keeps its own file until it is restarted
# -buildvcs=false: Go would ask git about the checkout, and stop the build if git cannot answer
if ! (cd "$REPO" && CGO_ENABLED=0 go build -buildvcs=false -ldflags "-s -w -X main.version=$VERSION" -o "$PREFIX/bin/gethost.new" ./cmd/gethost); then
  warn "The build failed. GET.host needs Go 1.26 or newer; this Mac has: $(go version 2>/dev/null || echo unknown)"
  echo "    With Homebrew:  brew upgrade go"
  exit 1
fi
mv -f "$PREFIX/bin/gethost.new" "$PREFIX/bin/gethost"

# 3. launchd agent (starts at login, restarts on crash)
say "Writing $PLIST"
mkdir -p "$HOME/Library/LaunchAgents"
# ExitTimeOut: GET.host winds down running deployments when it is stopped; launchd would kill it
# after 20 seconds otherwise.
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
    <key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:$HOME/.orbstack/bin:$HOME/.docker/bin:/Applications/Docker.app/Contents/Resources/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    <key>HOME</key><string>$HOME</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ExitTimeOut</key><integer>60</integer>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardOutPath</key><string>$PREFIX/logs/gethost.log</string>
  <key>StandardErrorPath</key><string>$PREFIX/logs/gethost.log</string>
</dict>
</plist>
PL

DOMAIN="gui/$(id -u)"
if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
  say "Stopping the running GET.host (deployments in progress are cancelled)"
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  # bootout returns before the old process is gone (it gets up to 60 seconds); starting the new
  # one too early fails
  for _ in $(seq 1 90); do
    launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1 || break
    sleep 1
  done
fi
if ! launchctl bootstrap "$DOMAIN" "$PLIST"; then
  warn "launchd did not take the agent."
  echo "    GET.host starts in the login session of this user. If nobody is logged in at the Mac's"
  echo "    screen (you are connected over SSH only), log in there and run this script again."
  exit 1
fi

IP="$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || echo localhost)"
# GET.host, Docker and everything deployed start with this user's login session. After a restart of
# the Mac that takes a login: by a person, or by macOS itself where automatic login is set.
AUTO_LOGIN="$(defaults read /Library/Preferences/com.apple.loginwindow autoLoginUser 2>/dev/null || true)"
FILEVAULT="$(fdesetup status 2>/dev/null || true)"
started=""
for _ in $(seq 1 30); do
  if curl -fsS -o /dev/null "http://127.0.0.1:$PORT/healthz" 2>/dev/null; then started=1; break; fi
  sleep 1
done
if [ -n "$started" ]; then
  say "GET.host is running."
else
  warn "GET.host did not answer on port $PORT yet. Look at the log: tail -n 50 $PREFIX/logs/gethost.log"
fi
echo
echo "    Dashboard:   http://localhost:$PORT   (from other devices: http://$IP:$PORT)"
echo "    Logs:        tail -f $PREFIX/logs/gethost.log"
echo "    Data:        $PREFIX"
echo
echo "Recommended for an always-on Mac mini:"
echo "  • Keep it awake:            sudo pmset -a sleep 0 disksleep 0 autorestart 1 womp 1"
if [ "$AUTO_LOGIN" = "$(id -un)" ]; then
  echo "  • Logs in automatically:    yes, as $AUTO_LOGIN: after a restart, GET.host starts by itself"
else
  echo "  • Log in automatically:     System Settings → Users & Groups → Automatically log in as…"
  echo "    Until then, nothing starts after a restart of this Mac before $(id -un) logs in: launchd"
  echo "    agents and OrbStack/Docker Desktop start with the login session."
  case "$FILEVAULT" in
    *"FileVault is On"*)
      echo "    FileVault is on, and macOS offers automatic login only while it is off (System Settings →"
      echo "    Privacy & Security → FileVault). Without FileVault the disk is not encrypted: decide which"
      echo "    matters more here, or keep it and log in once after each restart." ;;
  esac
fi
echo "  • Start Docker at login:    OrbStack/Docker Desktop → Settings → Start at login"
echo "  • Give this Mac a fixed address in your router (DHCP reservation): generated app addresses contain $IP"
echo "  • If the macOS firewall asks whether gethost may accept incoming connections: allow it"
echo "  • If macOS asks whether gethost may find devices on your local network: allow it"
echo "    (needed to reach other machines on your network, for example a server added over SSH)"
echo "  • In GET.host: Servers → this Mac → Start proxy"
