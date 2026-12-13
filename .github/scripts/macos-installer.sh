#!/bin/bash
# Tries scripts/install-macos.sh for real on a Mac of the CI: install, the dashboard without Docker,
# an update, a crash, the uninstaller. Run from the root of the checkout, as the logged-in user.
set -euo pipefail

LABEL="host.get.gethost"
DOMAIN="gui/$(id -u)"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
DATA="$HOME/GET host data"   # with spaces: a folder on an external disk often has them
PORT=18473
URL="http://127.0.0.1:$PORT"
export GETHOST_EMAIL="ci@example.com" GETHOST_PASSWORD="only-for-this-runner-$RANDOM$RANDOM"

step() { printf '\n== %s\n' "$*"; }
fail() {
  echo "::error::$*"
  echo "--- launchctl print $DOMAIN/$LABEL"
  launchctl print "$DOMAIN/$LABEL" 2>&1 | head -60 || true
  echo "--- $DATA/logs/gethost.log"
  tail -n 80 "$DATA/logs/gethost.log" 2>&1 || true
  exit 1
}
answers() { curl -fsS -m 5 -o /dev/null "$URL/healthz" 2>/dev/null; }
wait_for() { # wait_for SECONDS COMMAND…
  local n=$1; shift
  while [ "$n" -gt 0 ]; do "$@" && return 0; sleep 1; n=$((n - 1)); done
  return 1
}
agent_pid() { launchctl print "$DOMAIN/$LABEL" 2>/dev/null | sed -n 's/^[[:space:]]*pid = \([0-9][0-9]*\).*/\1/p' | head -n 1; }

step "The machine"
sw_vers
uname -m
/bin/bash --version | head -n 1
launchctl print "$DOMAIN" >/dev/null 2>&1 || fail "this runner has no login session ($DOMAIN): a launchd agent cannot be tried here"
[ ! -e "$PLIST" ] || fail "GET.host is installed on this runner already"

step "Install (there is no Docker here: the installer asks whether to go on)"
printf 'y\n' | GETHOST_HOME="$DATA" GETHOST_PORT="$PORT" ./scripts/install-macos.sh > "$RUNNER_TEMP/install.out" 2>&1 || {
  cat "$RUNNER_TEMP/install.out"
  fail "the installer failed"
}
cat "$RUNNER_TEMP/install.out"
answers || fail "the dashboard does not answer after the installer said it was done"
# what the installer says about a restart of the Mac is what this Mac reports
auto="$(defaults read /Library/Preferences/com.apple.loginwindow autoLoginUser 2>/dev/null || true)"
echo "automatic login on this Mac: ${auto:-none}; $(fdesetup status 2>&1 | head -n 1)"
if [ "$auto" = "$(id -un)" ]; then
  grep -q "Logs in automatically:    yes, as $auto" "$RUNNER_TEMP/install.out" || fail "this Mac logs in as $auto by itself, and the installer does not say so"
else
  grep -q "nothing starts after a restart of this Mac before $(id -un) logs in" "$RUNNER_TEMP/install.out" || fail "this Mac does not log in as $(id -un) by itself, and the installer does not say so"
fi
[ "$(stat -f '%Lp' "$DATA")" = 700 ] || fail "the data folder is open to others: mode $(stat -f '%Lp' "$DATA")"
[ -f "$DATA/gethost.db" ] || fail "no database in the data folder"
first_pid="$(agent_pid)"
[ -n "$first_pid" ] || fail "launchd does not show the agent as running"
echo "agent runs as process $first_pid: $("$DATA/bin/gethost" version)"
curl -fsS -m 5 "$URL/" | grep -q "GET.host" || fail "the dashboard page is not served"

step "The dashboard on a Mac without Docker"
python3 scripts/smoke-test.py --url "$URL" --setup --no-docker || fail "the check of the fresh installation failed"

step "A second GET.host on the same data folder is turned away"
"$DATA/bin/gethost" -data "$DATA" -addr 127.0.0.1:18474 > "$RUNNER_TEMP/second.out" 2>&1 &
second=$!
gone() { ! kill -0 "$second" 2>/dev/null; }
if ! wait_for 15 gone; then
  kill "$second" || true
  fail "a second GET.host started on the data folder of the first: $(cat "$RUNNER_TEMP/second.out")"
fi
cat "$RUNNER_TEMP/second.out"
grep -q "already running" "$RUNNER_TEMP/second.out" || fail "the second GET.host stopped without saying why"
answers || fail "the first GET.host stopped answering"

step "Update: the installer finds the folder and the port of the installed GET.host"
printf 'y\n' | ./scripts/install-macos.sh || fail "the installer failed on its second run"
answers || fail "the dashboard does not answer after the update"
grep -q "<string>-data</string><string>$DATA</string>" "$PLIST" || fail "the update moved the data folder: $(grep -- '-data' "$PLIST")"
grep -q "<string>-addr</string><string>:$PORT</string>" "$PLIST" || fail "the update changed the port: $(grep -- '-addr' "$PLIST")"
second_pid="$(agent_pid)"
[ -n "$second_pid" ] && [ "$second_pid" != "$first_pid" ] || fail "the update did not restart GET.host (process $first_pid, now ${second_pid:-none})"
# the administrator made before the update is still there: the data was kept
python3 scripts/smoke-test.py --url "$URL" --no-docker || fail "signing in after the update failed"

step "A crash: launchd starts GET.host again"
kill -9 "$second_pid"
restarted() { local p; p="$(agent_pid)"; [ -n "$p" ] && [ "$p" != "$second_pid" ] && answers; }
wait_for 60 restarted || fail "GET.host was not started again within a minute of being killed"
echo "started again as process $(agent_pid)"
python3 scripts/smoke-test.py --url "$URL" --no-docker || fail "signing in after the crash failed"

step "Uninstall"
./scripts/uninstall-macos.sh | tee "$RUNNER_TEMP/uninstall.out" || fail "the uninstaller failed"
grep -q "Data kept in $DATA\." "$RUNNER_TEMP/uninstall.out" || fail "the uninstaller names another data folder"
! launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1 || fail "the agent is still loaded"
[ ! -e "$PLIST" ] || fail "the launchd file is still there"
! answers || fail "something still answers on port $PORT"
[ -f "$DATA/gethost.db" ] || fail "the uninstaller removed the data"

step "The log of the run"
tail -n 40 "$DATA/logs/gethost.log"
echo
echo "The installer, an update, a restart after a crash and the uninstaller work on this Mac."
