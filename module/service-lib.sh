#!/system/bin/sh
DATA=/data/adb/xpush
MODDIR=${0%/*}
DAEMON=$MODDIR/bin/xpushd
WAITER=$MODDIR/bin/service-wait

daemon_pid() {
    read -r pid < "$DATA/daemon.pid" 2>/dev/null || return 1
    case "$pid" in ''|0|1|*[!0-9]*) return 1 ;; esac
    [ "$(readlink "/proc/$pid/exe")" = "$DAEMON" ] || return 1
    printf '%s\n' "$pid"
}

supervisor_pid() {
    read -r pid < "$DATA/service.pid" 2>/dev/null || return 1
    case "$pid" in ''|0|1|*[!0-9]*) return 1 ;; esac
    tr '\000' '\n' < "/proc/$pid/cmdline" 2>/dev/null | grep -Fxq "$MODDIR/service.sh" || return 1
    printf '%s\n' "$pid"
}
