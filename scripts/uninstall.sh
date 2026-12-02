#!/bin/sh
# Reverse scripts/install.sh: unload the launchd agent and remove its plist and
# the installed binary. Logs and MailBroker's data (database, Keychain items)
# are kept; the script prints where they are.
#
# Takes the same LABEL, PREFIX, LOG_DIR and AGENTS_DIR settings as install.sh.
set -eu

LABEL=${LABEL:-com.mailbroker}
PREFIX=${PREFIX:-"$HOME/Library/Application Support/MailBroker"}
LOG_DIR=${LOG_DIR:-"$HOME/Library/Logs/MailBroker"}
AGENTS_DIR=${AGENTS_DIR:-"$HOME/Library/LaunchAgents"}

BIN="$PREFIX/bin/mailbroker"
PLIST="$AGENTS_DIR/$LABEL.plist"
DOMAIN="gui/$(id -u)"

if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
	echo "==> Unloading $LABEL"
	launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
fi
if [ -f "$PLIST" ]; then
	echo "==> Removing $PLIST"
	rm -f "$PLIST"
fi
if [ -f "$BIN" ]; then
	echo "==> Removing $BIN"
	rm -f "$BIN"
	rmdir "$PREFIX/bin" 2>/dev/null || true
fi
echo "Uninstalled. Kept logs in $LOG_DIR and data in $PREFIX (delete them by hand if you want them gone)."
