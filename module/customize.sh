#!/system/bin/sh
umask 077
DATA=/data/adb/xpush

# Merge "server" and "token" from an admin-generated preset into the config,
# keeping every other setting the phone already has.
apply_preset() {
    preset=$1 conf=$2 tmp="$2.tmp.$$"
    grep -Eq '^server = "wss?://[^" ]+"$' "$preset" || return 1
    grep -Eq '^token = "[0-9A-Za-z_-]+"$' "$preset" || return 1
    cp "$conf" "$tmp" || return 1
    for key in server token; do
        line=$(grep -m1 "^$key = " "$preset") || { rm -f "$tmp"; return 1; }
        if grep -q "^[[:space:]]*$key[[:space:]]*=" "$tmp"; then
            esc=$(printf '%s' "$line" | sed 's/[&|\\]/\\&/g')
            sed -i "s|^[[:space:]]*$key[[:space:]]*=.*|$esc|" "$tmp" || { rm -f "$tmp"; return 1; }
        else
            printf '%s\n' "$line" >> "$tmp" || { rm -f "$tmp"; return 1; }
        fi
    done
    chmod 600 "$tmp" && mv -f "$tmp" "$conf"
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
    # A running daemon re-reads its configuration on SIGHUP.
    for pid in $(pgrep -f "bin/xpushd run"); do kill -HUP "$pid" && reloaded=1; done
    if [ -n "$reloaded" ]; then
        ui_print "- 正在运行的 XPush 已改用新令牌"
    else
        ui_print "- 重启手机后开始接收推送"
    fi
fi
set_perm "$DATA/config.toml" 0 0 0600
set_perm_recursive "$MODPATH" 0 0 0755 0644
for script in "$MODPATH"/*.sh; do set_perm "$script" 0 0 0755; done
set_perm "$MODPATH/bin/xpushd" 0 0 0755
set_perm "$MODPATH/bin/service-wait" 0 0 0755
set_perm "$MODPATH/notifier.dex" 0 0 0444
