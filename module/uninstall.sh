#!/system/bin/sh
# KernelSU runs module scripts with its busybox ash. Under mksh (/system/bin/sh) fds opened with
# `exec 9>` are close-on-exec, which breaks flock; re-exec with a busybox shell when started elsewhere.
if [ -z "${XPUSH_ASH:-}" ]; then
    for bb in /data/adb/ksu/bin/busybox /data/adb/ap/bin/busybox /data/adb/magisk/busybox; do
        if [ -x "$bb" ]; then ASH_STANDALONE=1 XPUSH_ASH=1 exec "$bb" sh "$0" "$@"; fi
    done
fi
. "${0%/*}/service-lib.sh"
[ -d "$DATA" ] || { rm -rf /data/local/tmp/xpush; exit $?; }
umask 077
touch "$DATA/disable" || exit 1
if pid=$(supervisor_pid 2>/dev/null); then kill -TERM "$pid" 2>/dev/null; fi
if pid=$(daemon_pid 2>/dev/null); then kill -TERM "$pid" 2>/dev/null; fi
# The daemon lifts its GMS block on exit; clear it here too in case it was killed hard.
for t in iptables ip6tables; do
    $t -w 5 -S OUTPUT 2>/dev/null | grep -- '-j XPUSH_GMS$' | sed 's/^-A /-D /' | while read -r rule; do
        # shellcheck disable=SC2086
        $t -w 5 $rule 2>/dev/null
    done
    $t -w 5 -F XPUSH_GMS 2>/dev/null
    $t -w 5 -X XPUSH_GMS 2>/dev/null
done
# Reap the supervisor before removing its pid files and state.
exec 9>"$DATA/service.lock" || exit 1
flock -x 9 || exit 1
find "$DATA" -mindepth 1 -maxdepth 1 ! -name config.toml ! -name disable -exec rm -rf '{}' ';'
rm -f "$DATA/disable"
rm -rf /data/local/tmp/xpush
if [ -f "$DATA/config.toml" ]; then chmod 0600 "$DATA/config.toml"; fi
