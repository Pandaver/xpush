#!/system/bin/sh
# KernelSU runs module scripts with its busybox ash. Under mksh (/system/bin/sh) fds opened with
# `exec 9>` are close-on-exec, which breaks flock; re-exec with a busybox shell when started elsewhere.
if [ -z "${XPUSH_ASH:-}" ]; then
    for bb in /data/adb/ksu/bin/busybox /data/adb/ap/bin/busybox /data/adb/magisk/busybox; do
        if [ -x "$bb" ]; then ASH_STANDALONE=1 XPUSH_ASH=1 exec "$bb" sh "$0" "$@"; fi
    done
fi
. "${0%/*}/service-lib.sh"
umask 077
# A module disabled or removed in the root manager stays installed until reboot.
[ -d "$DATA" ] && [ ! -e "$DATA/disable" ] && [ ! -e "$MODDIR/disable" ] && [ ! -e "$MODDIR/remove" ] || exit 0
exec 9>"$DATA/service.lock" || exit 1
flock -n 9 || exit 0
child=
stop() {
    trap '' TERM INT HUP
    if [ -n "$child" ]; then
        kill -TERM "$child" 2>/dev/null
        wait "$child" 2>/dev/null
    fi
    "$DAEMON" gms_clear 9>&- </dev/null >/dev/null 2>&1 || log "gms_clear failed"
    exit 0
}
trap stop TERM INT HUP
trap 'rm -f "$DATA/service.pid" "$DATA/daemon.pid"' EXIT
echo "$$" > "$DATA/service.pid"
[ ! -e "$DATA/disable" ] || exit 0

log() {
    file=$DATA/service.log
    line="$(date '+%Y-%m-%d %H:%M:%S') $*"
    bytes=0
    if [ -f "$file" ]; then bytes=$(wc -c < "$file"); fi
    if [ "$((bytes + ${#line} + 1))" -gt 262144 ]; then
        mv -f "$file" "$file.1" || return 1
    fi
    printf '%s\n' "$line" >> "$file"
}

configured() {
    # Read only the root table. Never evaluate or print the token.
    awk '
        /^[[:space:]]*\[/ {exit}
        /^[[:space:]]*token[[:space:]]*=/ {
            sub(/^[^=]*=[[:space:]]*/, "")
            q=substr($0,1,1)
            if (q!="\"" && q!=sprintf("%c",39)) exit
            end=index(substr($0,2),q)
            if (!end) exit
            token=substr($0,2,end-1)
            ok=(token ~ /[^[:space:]]/ && token!="<device token>")
            exit
        }
        END {exit !ok}
    ' "$DATA/config.toml" 2>/dev/null
}

boot_seconds() {
    read -r elapsed rest < /proc/uptime
    echo "${elapsed%%.*}"
}

"$WAITER" ready 9>&- &
child=$!
wait "$child"
ready=$?
child=
if [ "$ready" -ne 0 ]; then log "boot/unlock wait failed: $ready"; exit 1; fi
delay=5
while [ ! -e "$DATA/disable" ]; do
    if ! configured; then log "device token missing; configure and restart"; break; fi
    start=$(boot_seconds)
    log "starting xpushd"
    (
        echo -1000 > /proc/self/oom_score_adj
        exec "$DAEMON" run --config "$DATA/config.toml"
    ) 9>&- </dev/null >/dev/null 2>&1 &
    child=$!
    echo "$child" > "$DATA/daemon.pid"
    wait "$child"
    code=$?
    child=
    rm -f "$DATA/daemon.pid"
    # However the daemon died, give GMS its own push connection back.
    "$DAEMON" gms_clear 9>&- </dev/null >/dev/null 2>&1 || log "gms_clear failed"
    [ ! -e "$DATA/disable" ] || break
    if [ "$code" -eq 0 ]; then delay=5; continue; fi
    if [ "$(($(boot_seconds) - start))" -gt 600 ]; then delay=5; fi
    log "xpushd exit=$code; retry in ${delay}s"
    "$WAITER" delay "$delay" 9>&- &
    child=$!
    wait "$child" || exit 1
    child=
    case "$delay" in 5) delay=15 ;; 15) delay=60 ;; *) delay=300 ;; esac
done
