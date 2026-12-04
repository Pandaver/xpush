#!/system/bin/sh
. "${0%/*}/service-lib.sh"
if [ -e "$MODDIR/disable" ] || [ -e "$MODDIR/remove" ]; then
    echo "XPush 已在管理器中停用或卸载，重启手机后生效"
    exit 1
fi
if [ -e "$DATA/disable" ]; then
    echo "XPush 已停用（/data/adb/xpush/disable）"
    exit 1
fi
if pid=$(daemon_pid 2>/dev/null); then
    kill -TERM "$pid" || exit 1
    echo "已请求重启"
elif supervisor_pid >/dev/null 2>&1; then
    echo "服务正在等待解锁或重试"
else
    sh "$MODDIR/service.sh" </dev/null >/dev/null 2>&1 &
    echo "已请求启动"
fi
"$DAEMON" status
