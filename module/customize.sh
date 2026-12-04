#!/system/bin/sh
umask 077
DATA=/data/adb/xpush

# Validate the entire preset before replacing any connection settings.
apply_preset() {
    preset=$1 conf=$2 tmp="$2.tmp.$$"
    server=$(grep '^[[:space:]]*server[[:space:]]*=' "$preset") || return 1
    token=$(grep '^[[:space:]]*token[[:space:]]*=' "$preset") || return 1
    preset_pin=$(grep '^[[:space:]]*server_pin[[:space:]]*=' "$preset") || [ "$?" = 1 ] || return 1
    # Multiple assignments must not allow one valid line to hide an invalid one.
    case "$server$token$preset_pin" in *'
'*) return 1 ;; esac
    printf '%s\n' "$server" | grep -Eq '^server = "wss://[^"[:space:]]+"$' || return 1
    printf '%s\n' "$token" | grep -Eq '^token = "[0-9A-Za-z_-]+"$' || return 1
    if [ -n "$preset_pin" ]; then
        printf '%s\n' "$preset_pin" | LC_ALL=C grep -Eq '^server_pin = "sha256//[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]="$' || return 1
    fi

    # Write the root keys before any TOML tables, preserving unrelated settings.
    {
        printf '%s\n' "$server" "$token" &&
        { [ -z "$preset_pin" ] || printf '%s\n' "$preset_pin"; } &&
        sed -E '/^[[:space:]]*\[/,$! { /^[[:space:]]*(server|token|server_pin)[[:space:]]*=/d; }' "$conf"
    } > "$tmp" && chmod 600 "$tmp" && mv -f "$tmp" "$conf" || { rm -f "$tmp"; return 1; }
}

mkdir -p "$DATA" || abort "无法创建配置目录"
set_perm "$DATA" 0 0 0700
if [ ! -e "$DATA/config.toml" ]; then
    cp "$MODPATH/config.example.toml" "$DATA/config.toml" || abort "无法初始化配置"
fi
if [ -f "$MODPATH/preset.toml" ]; then
    apply_preset "$MODPATH/preset.toml" "$DATA/config.toml" || { rm -f "$MODPATH/preset.toml"; abort "安装包里的预置配置无效"; }
    rm -f "$MODPATH/preset.toml"
    ui_print "- 已写入服务器地址和设备令牌"
    reloaded=
    pids=$(pgrep -f "bin/xpushd run")
    # Older daemons ignore the pin. Keep their current connection until reboot.
    if [ -n "$pids" ] && [ -n "$preset_pin" ] &&
        ! /data/adb/modules/xpush/bin/xpushd status 2>/dev/null | grep -q '"tls"[[:space:]]*:'; then
        ui_print "- 已写入配置，重启手机后生效"
    else
        for pid in $pids; do kill -HUP "$pid" && reloaded=1; done
        if [ -n "$reloaded" ]; then
            ui_print "- 正在运行的 XPush 已改用新令牌"
        else
            ui_print "- 重启手机后开始接收推送"
        fi
    fi
fi
set_perm "$DATA/config.toml" 0 0 0600
set_perm_recursive "$MODPATH" 0 0 0755 0644
for script in "$MODPATH"/*.sh; do set_perm "$script" 0 0 0755; done
set_perm "$MODPATH/bin/xpushd" 0 0 0755
set_perm "$MODPATH/bin/service-wait" 0 0 0755
set_perm "$MODPATH/notifier.dex" 0 0 0444
