#!/system/bin/sh
. "${0%/*}/service-lib.sh"
[ -d "$DATA" ] || exit 0
umask 077
touch "$DATA/disable" || exit 1
if pid=$(supervisor_pid 2>/dev/null); then kill -TERM "$pid" 2>/dev/null; fi
if pid=$(daemon_pid 2>/dev/null); then kill -TERM "$pid" 2>/dev/null; fi
# Reap the supervisor before removing its pid files and state.
exec 9>"$DATA/service.lock" || exit 1
flock -x 9 || exit 1
find "$DATA" -mindepth 1 -maxdepth 1 ! -name config.toml ! -name disable -exec rm -rf '{}' ';'
rm -f "$DATA/disable"
if [ -f "$DATA/config.toml" ]; then chmod 0600 "$DATA/config.toml"; fi
