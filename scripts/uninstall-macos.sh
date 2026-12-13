#!/bin/bash
# Stops GET.host and removes the launchd agent. Data in ~/.gethost and your containers are kept.
set -euo pipefail
LABEL="host.get.gethost"
launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
rm -f "$HOME/Library/LaunchAgents/$LABEL.plist"
echo "GET.host stopped and removed from login items."
echo "Data kept in ${GETHOST_HOME:-$HOME/.gethost}. Delete it manually to remove everything."
echo "Proxy and app containers are still running; stop them with: docker rm -f gethost-proxy"
