#!/bin/sh
# Run on the reviewer's host with a rooted test device and adb on PATH.
set -eu
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
dex=${1:-"$root/dist/notifier.dex"}
[ -f "$dex" ] || { echo "Missing $dex" >&2; exit 1; }
# Windows adb needs a native path when MSYS path conversion is disabled.
if command -v cygpath >/dev/null 2>&1; then dex=$(cygpath -w "$dex"); fi
# Select a device with ANDROID_SERIAL, or connect only the intended device.
remote=$(adb shell mktemp -d /data/local/tmp/xpush-smoke.XXXXXX | tr -d '\r')
case "$remote" in /data/local/tmp/xpush-smoke.??????) ;; *) exit 1 ;; esac
cleanup() { adb shell rm -rf "$remote" >/dev/null; }
trap cleanup EXIT
adb push "$dex" "$remote/notifier.dex" >/dev/null
adb shell chmod 0444 "$remote/notifier.dex"
adb shell chmod 0755 "$remote"

# KernelSU may launch su without the classpath variables supplied by init.
adb shell "cat > $remote/run.sh" <<'ANDROID'
#!/system/bin/sh
set -eu
for name in BOOTCLASSPATH DEX2OATBOOTCLASSPATH SYSTEMSERVERCLASSPATH; do
    case "$name" in
        BOOTCLASSPATH) value=${BOOTCLASSPATH:-} ;;
        DEX2OATBOOTCLASSPATH) value=${DEX2OATBOOTCLASSPATH:-} ;;
        SYSTEMSERVERCLASSPATH) value=${SYSTEMSERVERCLASSPATH:-} ;;
    esac
    if [ -z "$value" ]; then
        value=$(tr '\000' '\n' < /proc/1/environ | sed -n "s/^${name}=//p")
        [ -z "$value" ] || export "$name=$value"
    fi
done
uid=$(awk '$1 == "tv.danmaku.bili" && $2 ~ /^[0-9]+$/ && $2 >= 10000 && $2 < 100000 {print $2; exit}' /data/system/packages.list)
[ -n "$uid" ] || { echo "Missing test app for user 0" >&2; exit 1; }
exec su "$uid" -c "CLASSPATH=${0%/*}/notifier.dex /system/bin/app_process /system/bin xpush.Notifier tv.danmaku.bili 0"
ANDROID
# Delay adjacent deliveries to avoid the platform enqueue rate limiter.
feed() {
    while IFS= read -r line; do
        printf '%s\n' "$line"
        sleep 1
    done <<'REQUESTS'
{"op":"post","seq":1,"m":{"to":"tv.danmaku.bili","title":"XPush 普通通知","body":"检查通知图标和正文"}}
{"op":"post","seq":2,"m":{"to":"tv.danmaku.bili","title":"XPush 视频链接","link":"bilibili://video/170001"}}
{"op":"post","seq":3,"m":{"to":"tv.danmaku.bili","title":"XPush 首页回退","link":"FiLe:///data/local/tmp/test"}}
{"op":"post","seq":4,"m":{"to":"invalid.xpush.nonexistent","title":"XPush 目标包不匹配"}}
{"op":"post","seq":5,"m":{"to":"tv.danmaku.bili","title":"XPush 替换前","collapse_id":"smoke"}}
{"op":"post","seq":6,"m":{"to":"tv.danmaku.bili","title":"XPush 替换后","collapse_id":"smoke"}}
{"op":"cancel","seq":7,"m":{"to":"tv.danmaku.bili","collapse_id":"smoke","user_id":0}}
{"op":"ping"}
REQUESTS
}
echo '预期 8 行结果；第 4 行因目标包不匹配返回 bad_request，其余 ok=true。' >&2
feed | adb shell -T "su -c 'sh $remote/run.sh'"
