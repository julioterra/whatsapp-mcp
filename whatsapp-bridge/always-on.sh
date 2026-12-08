#!/bin/bash
# Keep the bridges running in the background: one launchd agent per account,
# started at login and restarted after transient failures. A bridge that
# needs a person (not linked, link expired) stops and says so instead.
#
# Logs: store-<name>/logs/bridge-YYYY-MM-DD.log, one per day, deleted after
# WHATSAPP_LOG_DAYS days (default 30; set it when running install to change).
#
#   ./always-on.sh install [name ...]    build, write the agents, start them
#   ./always-on.sh status  [name ...]    is each one loaded and answering?
#   ./always-on.sh restart [name ...]    rebuild and restart (after git pull)
#   ./always-on.sh stop    [name ...]    stop and remove the agents
#
# With no names, every account in instances.conf is used.
#
# Only accounts that are already linked can be installed. Linking needs a
# person to scan a QR code, and a background process has nowhere to show one,
# so a fresh account is linked once in Terminal with `go run main.go <name>`.

set -euo pipefail

BRIDGE_DIR="$(cd "$(dirname "$0")" && pwd -P)"
BIN="${WHATSAPP_BRIDGE_BIN:-$HOME/.local/bin/whatsapp-bridge}"
AGENTS="$HOME/Library/LaunchAgents"
PREFIX="local.whatsapp-bridge"
DOMAIN="gui/$(id -u)"
CONF="$BRIDGE_DIR/${WHATSAPP_INSTANCES_FILE:-instances.conf}"
LOG_DAYS="${WHATSAPP_LOG_DAYS:-30}"   # daily logs older than this are deleted

die() { echo "error: $*" >&2; exit 1; }

# Print "name port" for each account line. A settings line (key = value) has
# no comma before its "=", the same rule the bridge's settingLine uses.
accounts() {
	[ -f "$CONF" ] || die "no $CONF; create it from instances.conf.example"
	awk '
		{ sub(/#.*/, "") }
		/^[[:space:]]*$/ { next }
		{
			comma = index($0, ","); eq = index($0, "=")
			if (comma == 0 || (eq > 0 && eq < comma)) next
			n = split($0, f, ",")
			name = f[1]; port = f[2]
			gsub(/^[[:space:]"]+|[[:space:]"]+$/, "", name)
			gsub(/^[[:space:]"]+|[[:space:]"]+$/, "", port)
			print name, port
		}
	' "$CONF"
}

port_of() {
	local port
	port="$(accounts | awk -v n="$1" '$1 == n { print $2 }')"
	[ -n "$port" ] || die "no account named \"$1\" in $CONF (have: $(accounts | awk '{print $1}' | xargs))"
	echo "$port"
}

names() {
	if [ $# -gt 0 ]; then
		for n in "$@"; do port_of "$n" >/dev/null; echo "$n"; done
	else
		accounts | awk '{ print $1 }'
	fi
}

plist() { echo "$AGENTS/$PREFIX.$1.plist"; }
loaded() { launchctl print "$DOMAIN/$PREFIX.$1" >/dev/null 2>&1; }

answering() {
	# 400 means the bridge is up: /api/download rejects an empty request.
	# The timeout matters: while waiting for a QR scan the bridge holds its
	# port but serves nothing, so a request would otherwise hang.
	[ "$(curl -s -m 3 -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$1/api/download" || true)" = 400 ]
}

logs_dir() { echo "$BRIDGE_DIR/store-$1/logs"; }

# The newest daily log the bridge wrote (see logs.go).
latest_log() {
	ls -1 "$(logs_dir "$1")"/bridge-*.log 2>/dev/null | tail -n 1
}

# The bridge's own explanation when it stopped for something only a person
# can fix (not linked, link expired, wrong phone, client outdated). Empty if
# it didn't.
needs_attention() {
	local log
	log="$(latest_log "$1")"
	[ -n "$log" ] || return 0
	tail -n 50 "$log" | grep "^NEEDS ATTENTION:" | tail -n 1
}

build() {
	echo "Building $BIN"
	mkdir -p "$(dirname "$BIN")"
	(cd "$BRIDGE_DIR" && go build -o "$BIN" .)
}

write_plist() {
	local name="$1" logs
	logs="$(logs_dir "$1")"
	mkdir -p "$AGENTS"
	# Logs hold message text, so they live in the store (private, gitignored)
	# in a folder only this user can read.
	(umask 077 && mkdir -p "$logs")
	cat > "$(plist "$name")" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$PREFIX.$name</string>
	<key>ProgramArguments</key>
	<array>
		<string>$BIN</string>
		<string>$name</string>
	</array>
	<!-- The bridge opens store-$name/ by relative path. -->
	<key>WorkingDirectory</key>
	<string>$BRIDGE_DIR</string>
	<!-- Never show a QR code: no one is watching. Stop with a message instead. -->
	<key>EnvironmentVariables</key>
	<dict>
		<key>WHATSAPP_UNATTENDED</key>
		<string>1</string>
		<!-- One file per day, bridge-YYYY-MM-DD.log; older than WHATSAPP_LOG_DAYS are deleted. -->
		<key>WHATSAPP_LOG_DIR</key>
		<string>$logs</string>
		<key>WHATSAPP_LOG_DAYS</key>
		<string>$LOG_DAYS</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<!-- Restart on exit 1 (no network, failed connect). Exit 0 means a person is
	     needed (not linked, logged out, wrong phone, client outdated); retrying
	     cannot fix that. -->
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>60</integer>
	<!-- Only what happens before the bridge opens its daily log, e.g. a crash at startup. -->
	<key>StandardOutPath</key>
	<string>$logs/launchd.log</string>
	<key>StandardErrorPath</key>
	<string>$logs/launchd.log</string>
</dict>
</plist>
EOF
	plutil -lint -s "$(plist "$name")"
}

start() {
	local name="$1" port
	port="$(port_of "$name")"
	launchctl bootstrap "$DOMAIN" "$(plist "$name")"
	printf '%s: starting' "$name"
	for _ in $(seq 30); do
		if answering "$port"; then echo " ... up on 127.0.0.1:$port"; return; fi
		if [ -n "$(needs_attention "$name")" ]; then echo " ... stopped"; needs_attention "$name"; return; fi
		printf '.'; sleep 1
	done
	echo " ... not answering yet; see $(logs_dir "$name")/"
}

stop_one() {
	if loaded "$1"; then
		launchctl bootout "$DOMAIN/$PREFIX.$1"
		# bootout returns before the process has exited and released its port.
		for _ in $(seq 15); do lsof -nP -iTCP:"$(port_of "$1")" -sTCP:LISTEN >/dev/null 2>&1 || break; sleep 1; done
	fi
}

cmd_install() {
	local list name port
	list="$(names "$@")"
	for name in $list; do
		[ -f "$BRIDGE_DIR/store-$name/whatsapp.db" ] ||
			die "$name is not linked (no store-$name/whatsapp.db). Link it in Terminal first: go run main.go $name"
	done
	for name in $list; do
		port="$(port_of "$name")"
		if ! loaded "$name" && lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
			die "port $port is in use, most likely by $name running in a Terminal window. Press Ctrl+C there, then rerun."
		fi
	done
	build
	for name in $list; do
		stop_one "$name"
		write_plist "$name"
		start "$name"
	done
	echo "Installed. macOS may announce a new background item; leave it allowed in System Settings > General > Login Items."
}

cmd_restart() {
	local name
	build
	for name in $(names "$@"); do
		loaded "$name" || { echo "$name: not installed, skipping"; continue; }
		stop_one "$name"
		start "$name"
	done
}

cmd_stop() {
	local name
	for name in $(names "$@"); do
		stop_one "$name"
		rm -f "$(plist "$name")"
		echo "$name: stopped and removed"
		# Pruning is done by the running bridge. Stopped for good, nothing
		# deletes these, and they contain message text.
		if [ -n "$(latest_log "$name")" ]; then
			echo "  Its logs stay in $(logs_dir "$name")/ and are no longer cleaned up."
			echo "  If you won't start it again: rm -r \"$(logs_dir "$name")\""
		fi
	done
}

cmd_status() {
	local name port state
	for name in $(names "$@"); do
		port="$(port_of "$name")"
		if loaded "$name"; then
			state="$(launchctl print "$DOMAIN/$PREFIX.$name" | awk -F' = ' '/^\tstate/ { print $2 } /^\tpid/ { print "pid " $2 } /last exit code/ { print "last exit " $2 }' | xargs | sed 's/ pid/, pid/; s/ last/, last/')"
		else
			state="not installed"
		fi
		if answering "$port"; then
			echo "$name: $state; answering on 127.0.0.1:$port"
		elif [ -n "$(needs_attention "$name")" ]; then
			echo "$name: $state; STOPPED. $(needs_attention "$name")"
			echo "  To re-link: ./always-on.sh stop $name; go run main.go $name; ./always-on.sh install $name"
		else
			echo "$name: $state; NOT answering on 127.0.0.1:$port"
		fi
	done
}

case "${1:-}" in
	install) shift; cmd_install "$@" ;;
	restart) shift; cmd_restart "$@" ;;
	stop)    shift; cmd_stop "$@" ;;
	status)  shift; cmd_status "$@" ;;
	*) sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 1 ;;
esac
