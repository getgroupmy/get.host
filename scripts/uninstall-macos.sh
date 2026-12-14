#!/bin/bash
# Stops GET.host and removes the launchd agent. Its data and your containers are kept.
set -euo pipefail
LABEL="host.get.gethost"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"

if [ "$(id -u)" = 0 ]; then
  echo "Run this script without sudo, as the user GET.host was installed for."
  exit 1
fi
DOMAIN="gui/$(id -u)"

# where the installed GET.host keeps its data
DATA="${GETHOST_HOME:-}"
if [ -z "$DATA" ] && [ -f "$PLIST" ]; then
  DATA="$(sed -n '/<string>-data<\/string>/{s|.*<string>-data</string><string>\(.*\)</string>.*|\1|p;q;}' "$PLIST")"
fi
DATA="${DATA:-$HOME/.gethost}"

if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  # GET.host gets up to a minute to wind down what it is doing
  for _ in $(seq 1 90); do
    launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1 || break
    sleep 1
  done
fi
if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
  echo "GET.host is still running: launchd did not stop it, so nothing was removed. Try again in a minute."
  exit 1
fi
rm -f "$PLIST"
echo "GET.host stopped and removed from login items."
echo "Data kept in $DATA. Delete that folder to remove everything."
echo "The proxy and your containers keep running. To stop the proxy: docker rm -f gethost-proxy"
