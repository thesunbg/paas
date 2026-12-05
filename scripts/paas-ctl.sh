#!/bin/sh
# paas-ctl — control an already-installed paas node (control plane or worker).
#
# The installer drops this at /usr/local/bin/paas-ctl. For a host installed
# before it shipped, copy this file there and `chmod +x` it.
#
# Usage: paas-ctl {status|stop|start|restart|down|up} [--with-db]
#
#   status    Show the state of the paas services on this host.
#   stop      Stop the paas control plane (paasd, and the edge proxy if any).
#             App containers KEEP RUNNING — paasd sets KillMode=process — so
#             this is the safe choice for maintenance or a daemon upgrade.
#   start     Start the control plane again.
#   restart   Restart the control plane.
#   down      Bring the APPS down too: stop paasd, the edge proxy and buildkit,
#             then containerd, which stops every app container on this host.
#             PostgreSQL (the control plane's state) is left running unless
#             --with-db is given.
#   up        Reverse of down: start containerd, buildkit and paasd. paasd
#             reconciles desired state and brings the apps back up.
#
# --with-db   Only with `down`: also stop PostgreSQL (control-plane state).
#             Use for a full shutdown of the control-plane host.
set -eu

SELF=paas-ctl

usage() {
	sed -n '2,/^set -eu/p' "$0" | sed 's/^# \{0,1\}//; /^set -eu/d'
	exit "${1:-0}"
}

# Help (and an empty invocation) must work anywhere, before the install guards.
case "${1:-}" in
-h | --help | help) usage 0 ;;
"") usage 1 ;;
esac

if [ "$(id -u)" != 0 ]; then
	echo "$SELF: must run as root (try: sudo $SELF $*)" >&2
	exit 1
fi

if ! command -v systemctl >/dev/null 2>&1; then
	echo "$SELF: systemctl not found; this host is not a systemd paas install" >&2
	exit 1
fi

if [ ! -e /etc/systemd/system/paasd.service ]; then
	echo "$SELF: /etc/systemd/system/paasd.service not found; paas is not installed here" >&2
	exit 1
fi

# have UNIT — true when a unit file exists (so we never act on absent workers' proxy/buildkit).
have() { [ -e "/etc/systemd/system/$1" ] || systemctl list-unit-files "$1" 2>/dev/null | grep -q "^$1"; }

# act VERB UNIT... — run `systemctl VERB` on each unit that is present, ignoring the rest.
act() {
	verb=$1
	shift
	for u in "$@"; do
		if have "$u"; then
			echo "==> systemctl $verb $u"
			systemctl "$verb" "$u" || echo "$SELF: systemctl $verb $u failed (continuing)" >&2
		fi
	done
}

cmd=${1:-}
[ -n "$cmd" ] || usage 1
shift || true

with_db=0
for a in "$@"; do
	case "$a" in
	--with-db) with_db=1 ;;
	-h | --help) usage 0 ;;
	*)
		echo "$SELF: unknown option $a" >&2
		usage 1
		;;
	esac
done

case "$cmd" in
status)
	for u in paasd.service paasd-proxy.service buildkit.service containerd.service postgresql.service; do
		have "$u" && systemctl --no-pager --lines=0 status "$u" || true
	done
	;;
stop)
	# Control plane only; app containers stay up (KillMode=process).
	act stop paasd-proxy.service paasd.service
	echo "$SELF: control plane stopped; app containers are still running (use '$SELF down' to stop apps)"
	;;
start)
	act start paasd.service paasd-proxy.service
	;;
restart)
	act restart paasd.service paasd-proxy.service
	;;
down)
	# Stop the control plane first, then the runtime, which takes every app container down.
	act stop paasd-proxy.service paasd.service buildkit.service containerd.service
	if [ "$with_db" = 1 ]; then act stop postgresql.service; fi
	echo "$SELF: paas and all app containers on this host are down"
	;;
up)
	act start containerd.service
	act start buildkit.service
	act start paasd.service paasd-proxy.service
	echo "$SELF: paas is up; it reconciles desired state and restarts the apps shortly (watch: journalctl -u paasd -f)"
	;;
-h | --help | help)
	usage 0
	;;
*)
	echo "$SELF: unknown command '$cmd'" >&2
	usage 1
	;;
esac
