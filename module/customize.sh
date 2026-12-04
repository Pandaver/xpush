#!/system/bin/sh
umask 077
DATA=/data/adb/xpush
mkdir -p "$DATA" || abort "无法创建配置目录"
set_perm "$DATA" 0 0 0700
if [ ! -e "$DATA/config.toml" ]; then
    cp "$MODPATH/config.example.toml" "$DATA/config.toml" || abort "无法初始化配置"
fi
set_perm "$DATA/config.toml" 0 0 0600
set_perm_recursive "$MODPATH" 0 0 0755 0644
for script in "$MODPATH"/*.sh; do set_perm "$script" 0 0 0755; done
set_perm "$MODPATH/bin/xpushd" 0 0 0755
set_perm "$MODPATH/bin/service-wait" 0 0 0755
set_perm "$MODPATH/notifier.dex" 0 0 0444
