#!/bin/sh
# Build, code-sign and install MailBroker as a per-user launchd agent.
#
#   scripts/install.sh                 build, sign, install, write and load the agent
#   scripts/install.sh --print-plist   print the agent plist and change nothing
#
# Settings (environment variables, all optional; `make install` passes them through):
#
#   SIGN_IDENTITY   codesign identity: a "Developer ID Application: …" name, the
#                   name of a local self-signed code-signing certificate, or a
#                   SHA-1 hash. Default "-" (ad-hoc), which works but changes on
#                   every rebuild, so the Keychain asks again after each one.
#   SIGN_ID         code-signing identifier (default com.mailbroker). Keep it
#                   stable: it is part of what the Keychain trusts.
#   LABEL           launchd label (default com.mailbroker)
#   PREFIX          install root (default ~/Library/Application Support/MailBroker);
#                   the binary goes to $PREFIX/bin/mailbroker
#   LOG_DIR         log directory (default ~/Library/Logs/MailBroker)
#   AGENTS_DIR      LaunchAgents directory (default ~/Library/LaunchAgents)
#   PORT            agent port (MCP and REST). When set, the plist runs
#                   `serve -port PORT`; otherwise the config file's "port"
#                   (default 8025) applies.
#   ADMIN_PORT      admin port (web admin). When set, the plist runs
#                   `serve -admin-port ADMIN_PORT`; otherwise the config
#                   file's "admin_port" (default 8026) applies. Agent
#                   sandboxes must not allow this port.
#   HEALTH_URL      agent port health check after loading (default
#                   http://localhost:${PORT:-8025}/healthz); "none" skips both checks
#   ADMIN_HEALTH_URL  admin port health check (default
#                   http://localhost:${ADMIN_PORT:-8026}/healthz)
#   SERVICE_ENV     extra environment for the service, as space-separated
#                   NAME=value pairs (values can't contain spaces)
#   NO_BUILD=1      install the binary already at $BIN_SRC instead of building
#   BIN_SRC         build output path (default ./mailbroker)
#   NO_LOAD=1       write the plist but don't load it into launchd
set -eu

LABEL=${LABEL:-com.mailbroker}
SIGN_IDENTITY=${SIGN_IDENTITY:--}
SIGN_ID=${SIGN_ID:-com.mailbroker}
PREFIX=${PREFIX:-"$HOME/Library/Application Support/MailBroker"}
LOG_DIR=${LOG_DIR:-"$HOME/Library/Logs/MailBroker"}
AGENTS_DIR=${AGENTS_DIR:-"$HOME/Library/LaunchAgents"}
PORT=${PORT:-}
ADMIN_PORT=${ADMIN_PORT:-}
HEALTH_URL=${HEALTH_URL:-http://localhost:${PORT:-8025}/healthz}
ADMIN_HEALTH_URL=${ADMIN_HEALTH_URL:-http://localhost:${ADMIN_PORT:-8026}/healthz}
SERVICE_ENV=${SERVICE_ENV:-}
BIN_SRC=${BIN_SRC:-./mailbroker}

for p in "$PORT" "$ADMIN_PORT"; do
	case $p in
	'') ;;
	*[!0-9]*) echo "PORT and ADMIN_PORT must be numbers (got '$p')" >&2; exit 2 ;;
	esac
done
if [ -n "$PORT" ] && [ "$PORT" = "$ADMIN_PORT" ]; then
	echo "PORT and ADMIN_PORT must differ (both $PORT)" >&2
	exit 2
fi

BIN="$PREFIX/bin/mailbroker"
PLIST="$AGENTS_DIR/$LABEL.plist"
LOG="$LOG_DIR/mailbroker.log"
DOMAIN="gui/$(id -u)"

# write_plist PATH writes the launchd agent definition. plutil does the XML
# escaping, so paths with spaces or "&" are safe.
write_plist() {
	out=$1
	printf '%s\n' '<?xml version="1.0" encoding="UTF-8"?>' \
		'<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
		'<plist version="1.0"><dict/></plist>' >"$out"
	plutil -insert Label -string "$LABEL" "$out"
	plutil -insert ProgramArguments -array "$out"
	plutil -insert ProgramArguments.0 -string "$BIN" "$out"
	plutil -insert ProgramArguments.1 -string serve "$out"
	n=2
	if [ -n "$PORT" ]; then
		plutil -insert "ProgramArguments.$n" -string -port "$out"
		plutil -insert "ProgramArguments.$((n + 1))" -string "$PORT" "$out"
		n=$((n + 2))
	fi
	if [ -n "$ADMIN_PORT" ]; then
		plutil -insert "ProgramArguments.$n" -string -admin-port "$out"
		plutil -insert "ProgramArguments.$((n + 1))" -string "$ADMIN_PORT" "$out"
	fi
	plutil -insert RunAtLoad -bool true "$out"
	# Restart after a crash or error exit, but not after a clean shutdown.
	plutil -insert KeepAlive -dictionary "$out"
	plutil -insert KeepAlive.SuccessfulExit -bool false "$out"
	plutil -insert ThrottleInterval -integer 30 "$out"
	# Only in the logged-in GUI session, where the login Keychain is unlocked.
	plutil -insert LimitLoadToSessionType -string Aqua "$out"
	plutil -insert WorkingDirectory -string "$PREFIX" "$out"
	plutil -insert StandardOutPath -string "$LOG" "$out"
	plutil -insert StandardErrorPath -string "$LOG" "$out"
	if [ -n "$SERVICE_ENV" ]; then
		plutil -insert EnvironmentVariables -dictionary "$out"
		for kv in $SERVICE_ENV; do
			case $kv in
			*=*) ;;
			*) echo "SERVICE_ENV entry '$kv' is not NAME=value" >&2; exit 2 ;;
			esac
			plutil -insert "EnvironmentVariables.${kv%%=*}" -string "${kv#*=}" "$out"
		done
	fi
	plutil -lint -s "$out"
}

if [ "${1:-}" = "--print-plist" ]; then
	tmp=$(mktemp -t mailbroker-plist)
	trap 'rm -f "$tmp"' EXIT
	write_plist "$tmp"
	cat "$tmp"
	exit 0
elif [ $# -gt 0 ]; then
	echo "usage: $0 [--print-plist]" >&2
	exit 2
fi

if [ "${NO_BUILD:-}" != 1 ]; then
	echo "==> Building $BIN_SRC (cgo is required for SQLCipher and the Keychain)"
	CGO_ENABLED=1 go build -trimpath -o "$BIN_SRC" ./cmd/mailbroker
fi
[ -f "$BIN_SRC" ] || { echo "no binary at $BIN_SRC" >&2; exit 1; }

echo "==> Signing with identity '$SIGN_IDENTITY' as $SIGN_ID"
if [ "$SIGN_IDENTITY" = "-" ]; then
	echo "    (ad-hoc: the Keychain will ask again after every rebuild; see README)"
	codesign --force --sign - --identifier "$SIGN_ID" --options runtime --timestamp=none "$BIN_SRC"
else
	codesign --force --sign "$SIGN_IDENTITY" --identifier "$SIGN_ID" --options runtime "$BIN_SRC"
fi
codesign --verify --strict "$BIN_SRC"
codesign --display --requirements - "$BIN_SRC" 2>&1 | sed -n 's/^\(# \)\{0,1\}designated => /    designated requirement: /p'

# Stop the running agent before replacing its binary.
if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
	echo "==> Stopping $LABEL"
	launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
	# bootout returns before launchd has finished unloading; bootstrapping
	# again too soon fails with "5: Input/output error".
	i=0
	while launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1 && [ $i -lt 20 ]; do
		sleep 0.5
		i=$((i + 1))
	done
fi

echo "==> Installing $BIN"
mkdir -p "$PREFIX/bin" "$LOG_DIR" "$AGENTS_DIR"
# Copy then rename: overwriting a signed binary in place can leave the kernel
# with a stale signature for that file and the next launch is killed.
cp "$BIN_SRC" "$BIN.new"
chmod 755 "$BIN.new"
mv -f "$BIN.new" "$BIN"

echo "==> Writing $PLIST"
write_plist "$PLIST.new"
mv -f "$PLIST.new" "$PLIST"

if [ "${NO_LOAD:-}" = 1 ]; then
	echo "==> Not loading (NO_LOAD=1). Load with: launchctl bootstrap $DOMAIN '$PLIST'"
	exit 0
fi

echo "==> Loading $LABEL"
launchctl bootstrap "$DOMAIN" "$PLIST"

if [ "$HEALTH_URL" != none ]; then
	echo "==> Waiting for $HEALTH_URL and $ADMIN_HEALTH_URL"
	i=0
	while [ $i -lt 20 ]; do
		if curl -fsS --max-time 2 "$HEALTH_URL" >/dev/null 2>&1 &&
			curl -fsS --max-time 2 "$ADMIN_HEALTH_URL" >/dev/null 2>&1; then
			echo "    healthy"
			echo "Installed. Admin: ${ADMIN_HEALTH_URL%/healthz}/admin/  Logs: $LOG"
			exit 0
		fi
		i=$((i + 1))
		sleep 1
	done
	echo "    no answer from $HEALTH_URL and $ADMIN_HEALTH_URL after 20s. Last log lines ($LOG):" >&2
	tail -n 20 "$LOG" >&2 2>/dev/null || true
	exit 1
fi
echo "Installed. Logs: $LOG"
