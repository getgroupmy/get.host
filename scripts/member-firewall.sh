#!/bin/sh
# Keeps members' containers off the local network, the host and cloud metadata (Linux).
#
#   sudo scripts/member-firewall.sh install   # apply now and after every boot and Docker restart
#   sudo scripts/member-firewall.sh apply     # apply now only
#   sudo scripts/member-firewall.sh remove    # take the rules away
#   sudo scripts/member-firewall.sh status    # show them
#
# GET.host gives every member's networks a host interface whose name starts with "ghm" (ghm<id>,
# ghmi<id>). Traffic that comes from such an interface may answer connections and go to the
# internet; it may not open connections to private, local or link-local addresses — your local
# network, VPNs such as Tailscale (100.64.0.0/10), the metadata service of cloud servers
# (169.254.169.254), other Docker networks — nor to the host itself (its own addresses, public ones
# included). Traffic within a member's own networks (the proxy reaching an app) stays allowed; Docker
# keeps networks apart from each other as it always does.
#
# Administrators' containers are not affected. On macOS Docker runs inside a virtual machine that
# these rules cannot reach: run open sign-up on a Linux server.
set -eu

CHAIN=GETHOST-MEMBERS
IFACES="ghm+"
PRIVATE4="0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.168.0.0/16 198.18.0.0/15 224.0.0.0/4 240.0.0.0/4"
PRIVATE6="::1/128 fc00::/7 fe80::/10 ff00::/8"
UNIT=/etc/systemd/system/gethost-member-firewall.service
BIN=/usr/local/sbin/gethost-member-firewall

need_root() {
	if [ "$(id -u)" != 0 ]; then
		echo "run it as root (sudo)" >&2
		exit 1
	fi
}

# rules FAMILY-COMMAND PRIVATE-RANGES
rules() {
	ipt=$1
	ranges=$2
	command -v "$ipt" >/dev/null 2>&1 || return 0
	if ! $ipt -S DOCKER-USER >/dev/null 2>&1; then
		# Docker makes the chain when it starts; IPv6 has none unless Docker uses IPv6
		[ "$ipt" = iptables ] && echo "Docker's DOCKER-USER chain is missing: is Docker running?" >&2 && return 1
		return 0
	fi
	$ipt -N $CHAIN 2>/dev/null || $ipt -F $CHAIN
	$ipt -A $CHAIN -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
	$ipt -A $CHAIN -o $IFACES -j RETURN
	for net in $ranges; do
		$ipt -A $CHAIN -d "$net" -j DROP
	done
	$ipt -A $CHAIN -j RETURN
	$ipt -C DOCKER-USER -i $IFACES -j $CHAIN 2>/dev/null || $ipt -I DOCKER-USER -i $IFACES -j $CHAIN
	# the host itself: what is addressed to it is not forwarded but delivered (INPUT)
	$ipt -C INPUT -i $IFACES -m conntrack ! --ctstate RELATED,ESTABLISHED -j DROP 2>/dev/null ||
		$ipt -I INPUT -i $IFACES -m conntrack ! --ctstate RELATED,ESTABLISHED -j DROP
}

unrules() {
	ipt=$1
	command -v "$ipt" >/dev/null 2>&1 || return 0
	while $ipt -D DOCKER-USER -i $IFACES -j $CHAIN 2>/dev/null; do :; done
	while $ipt -D INPUT -i $IFACES -m conntrack ! --ctstate RELATED,ESTABLISHED -j DROP 2>/dev/null; do :; done
	$ipt -F $CHAIN 2>/dev/null || true
	$ipt -X $CHAIN 2>/dev/null || true
}

case "${1:-}" in
apply)
	need_root
	rules iptables "$PRIVATE4"
	rules ip6tables "$PRIVATE6"
	echo "Members' containers are kept off the local network and the host."
	;;
remove)
	need_root
	unrules iptables
	unrules ip6tables
	echo "The rules for members' containers are gone."
	;;
status)
	need_root
	for ipt in iptables ip6tables; do
		command -v $ipt >/dev/null 2>&1 || continue
		echo "== $ipt"
		$ipt -S $CHAIN 2>/dev/null || echo "(no rules)"
		$ipt -S DOCKER-USER 2>/dev/null | grep -- "$CHAIN" || true
		$ipt -S INPUT | grep -- "-i ghm" || true
	done
	;;
install)
	need_root
	command -v systemctl >/dev/null 2>&1 || { echo "install needs systemd; run 'apply' after every boot instead" >&2; exit 1; }
	install -m 0755 "$0" "$BIN"
	cat > "$UNIT" <<EOF
[Unit]
Description=GET.host: keep members' containers off the local network and the host
After=docker.service
Requires=docker.service
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$BIN apply
ExecStop=$BIN remove

[Install]
WantedBy=docker.service
EOF
	systemctl daemon-reload
	systemctl enable --now gethost-member-firewall.service
	echo "Installed: the rules are applied now, after every boot and whenever Docker starts."
	;;
*)
	sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
	;;
esac
